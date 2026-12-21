package wayland

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/zerowrap"
	"github.com/bnema/go-wayland-bindings/server/linuxdrmsyncobj"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/adapters/fdwait"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"
)

// wp_linux_drm_syncobj_v1: explicit sync. A client names, per commit, the
// timeline point its GPU signals when the buffer is drawn (acquire) and
// the point we signal once nothing reads the buffer any more (release).
// A commit waits (like a fifo barrier) until its acquire point has a
// fence; the fence then travels with the content as a sync file the
// renderer and the display wait on, so no CPU waits for the GPU. The
// release point replaces wl_buffer.release.

const syncobjVersion = 1

// timeline is an imported client timeline.
type timeline struct {
	dev    syncobjDevice
	handle uint32
	alive  bool
	// uses counts committed points still to signal or wait on.
	uses int
}

// syncPoint is a point on a timeline.
type syncPoint struct {
	tl    *timeline
	point uint64
}

func (p syncPoint) set() bool { return p.tl != nil }

// syncState is a surface's wp_linux_drm_syncobj_surface_v1 state.
type syncState struct {
	resource         *linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1
	acquire, release syncPoint // pending, for the next commit
}

func registerSyncobj(d *server.Display, s *Server) error {
	if s.syncDev == nil {
		return nil
	}
	return linuxdrmsyncobj.NewWpLinuxDrmSyncobjManagerV1Global(d, syncobjVersion, func(c server.Client, v, id uint32) {
		_, _ = linuxdrmsyncobj.NewWpLinuxDrmSyncobjManagerV1(c, int32(v), id, syncManager{s})
	})
}

type syncManager struct{ server *Server }

func (syncManager) Destroy(*linuxdrmsyncobj.WpLinuxDrmSyncobjManagerV1) {}

func (m syncManager) GetSurface(r *linuxdrmsyncobj.WpLinuxDrmSyncobjManagerV1, id uint32, surf *wayland.Surface) {
	state := m.server.surfaceOf(surf)
	if state == nil {
		return
	}
	if state.sync != nil {
		r.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjManagerV1ErrorSurfaceExists), "surface already has a syncobj surface")
		return
	}
	st := &syncState{}
	res, err := linuxdrmsyncobj.NewWpLinuxDrmSyncobjSurfaceV1(r.Client(), r.Version(), id, syncSurface{state, st})
	if err != nil {
		return
	}
	st.resource = res
	state.sync = st
	state.syncClient = m.server.deferredClientFor(r.Client())
	m.server.log.Debug().Uint32("surface", state.wl.ID()).
		Uint64("window", uint64(state.root().windowID())).Msg("explicit sync surface created")
	res.OnDestroy = func() {
		if state.sync == st {
			state.sync = nil
		}
	}
}

func (m syncManager) ImportTimeline(r *linuxdrmsyncobj.WpLinuxDrmSyncobjManagerV1, id uint32, fd int) {
	defer logging.CloseFD(m.server.log, fd, "timeline fd")
	h, err := m.server.syncDev.fdToHandle(fd)
	if err != nil {
		r.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjManagerV1ErrorInvalidTimeline), "invalid timeline fd")
		return
	}
	tl := &timeline{dev: m.server.syncDev, handle: h, alive: true}
	res, err := linuxdrmsyncobj.NewWpLinuxDrmSyncobjTimelineV1(r.Client(), r.Version(), id, timelineHandler{})
	if err != nil {
		if derr := tl.dev.destroy(h); derr != nil {
			m.server.log.Warn().Err(derr).Uint32("handle", h).Msg("destroy syncobj")
		}
		return
	}
	m.server.timelines[res.Resource] = tl
	res.OnDestroy = func() {
		delete(m.server.timelines, res.Resource)
		// Points already committed keep the syncobj: destroyed once no
		// held buffer or waiting commit uses it (timeline.drop).
		tl.alive = false
		m.server.dropTimeline(tl)
	}
}

type timelineHandler struct{}

func (timelineHandler) Destroy(*linuxdrmsyncobj.WpLinuxDrmSyncobjTimelineV1) {}

type syncSurface struct {
	surf *surface
	st   *syncState
}

func (syncSurface) Destroy(*linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1) {}

func (h syncSurface) point(r *linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1, tl *linuxdrmsyncobj.WpLinuxDrmSyncobjTimelineV1, hi, lo uint32) (syncPoint, bool) {
	if h.surf.destroyed {
		r.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorNoSurface), "surface destroyed")
		return syncPoint{}, false
	}
	t := h.surf.server.timelines[tl.Resource]
	if t == nil {
		return syncPoint{}, false
	}
	return syncPoint{tl: t, point: uint64(hi)<<32 | uint64(lo)}, true
}

func (h syncSurface) SetAcquirePoint(r *linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1, tl *linuxdrmsyncobj.WpLinuxDrmSyncobjTimelineV1, hi, lo uint32) {
	if p, ok := h.point(r, tl, hi, lo); ok {
		h.st.acquire = p
	}
}

func (h syncSurface) SetReleasePoint(r *linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1, tl *linuxdrmsyncobj.WpLinuxDrmSyncobjTimelineV1, hi, lo uint32) {
	if p, ok := h.point(r, tl, hi, lo); ok {
		h.st.release = p
	}
}

// checkSyncCommit applies the protocol rules to a commit with sync
// points; false means a protocol error was posted.
func (s *surface) checkSyncCommit() bool {
	st := s.sync
	if st == nil {
		return true
	}
	a, r := st.acquire, st.release
	// Points belong only to a commit that attaches a non-null buffer.
	hasBuffer := s.next.attached && s.next.buffer != nil
	res := st.resource
	switch {
	case !a.set() && !r.set():
		if hasBuffer {
			res.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorNoAcquirePoint), "buffer without acquire point")
			return false
		}
		return true
	case !hasBuffer:
		res.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorNoBuffer), "points without a buffer")
	case !a.set():
		res.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorNoAcquirePoint), "no acquire point")
	case !r.set():
		res.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorNoReleasePoint), "no release point")
	case a.tl == r.tl && a.point >= r.point:
		res.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorConflictingPoints), "release point not after acquire point")
	case s.pendingNotDMABuf():
		res.PostError(uint32(linuxdrmsyncobj.WpLinuxDrmSyncobjSurfaceV1ErrorUnsupportedBuffer), "explicit sync on a non-dmabuf buffer")
	default:
		return true
	}
	return false
}

// pendingNotDMABuf reports whether the buffer of the next commit is not a
// dmabuf: wl_shm and single-pixel buffers have no syncobj support.
func (s *surface) pendingNotDMABuf() bool {
	b := s.next.buffer
	if !s.next.attached {
		b = s.current
	}
	if b == nil {
		return false
	}
	_, dma := s.server.buffers[b.Resource].(*dmabufBuffer)
	return !dma
}

type acquirePoller interface {
	poll([]unix.PollFd, int) (int, error)
}

type unixAcquirePoller struct{ waiter *fdwait.Poller }

func (p unixAcquirePoller) poll(fds []unix.PollFd, timeout int) (int, error) {
	return p.waiter.Poll(fds, timeout)
}

// acquireSource registers an acquire eventfd with the display loop: onReadable
// runs on the display goroutine while fd is readable. Display goroutine only.
type acquireSource interface {
	add(fd int, onReadable func()) (acquireRemover, error)
}

// acquireRemover unregisters a source added by acquireSource.
type acquireRemover interface {
	Remove()
}

type displayAcquireSource struct{ d *server.Display }

func (s displayAcquireSource) add(fd int, onReadable func()) (acquireRemover, error) {
	src, err := s.d.AddFD(fd, onReadable)
	if err != nil {
		return nil, err
	}
	return src, nil
}

// syncWaiter watches acquire points: each gets an eventfd the kernel
// writes once the point is signalled, and the pacer is woken to apply the
// commits that waited for it. Explicit waits are display-loop sources; the
// goroutine (run) with its pipe polls implicit dma-buf fences only.
type syncWaiter struct {
	// start, when set, launches run before the first implicit wait is added;
	// display goroutine only.
	start func()
	// src and pace serve explicit waits, which run on the display loop:
	// src registers the eventfd there, pace applies what the fired wait
	// unblocked (display goroutine only).
	src       acquireSource
	slots     []*acquireSlot // fired and drained explicit waits; display goroutine only
	pace      func()
	pending   map[*syncWait]struct{} // explicit waits still registered (display goroutine, then Run's exit)
	poller    acquirePoller
	waiter    *fdwait.Poller
	terminal  bool // polling ended in failure; protected by mu
	mu        sync.Mutex
	ready     map[*syncWait]bool
	wake      func()
	pipeR     *os.File
	pipeW     *os.File
	added     []*syncWait // new waits for run (under mu)
	log       zerowrap.Logger
	pollError sync.Once
}

// acquireSlot retains a display registration only after its eventfd fired and
// was drained. Cancelled kernel notifications must never target a reused slot.
type acquireSlot struct {
	efd int
	src acquireRemover
	w   *syncWait
}

// syncWait is one acquire point a queued commit waits for. An explicit wait
// lives on the display loop only; an implicit one is polled by run.
type syncWait struct {
	efd       int
	slot      *acquireSlot // explicit: registration retained until recycled or destroyed
	explicit  bool
	done      bool        // the eventfd fired or the wait was cancelled (display goroutine)
	failed    bool        // observation failed; done must not authorize publication
	cancelled atomic.Bool // run stops polling it and closes efd
}

func newSyncWaiter(wake func()) (*syncWaiter, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p, err := fdwait.New()
	if err != nil {
		return nil, errors.Join(err, r.Close(), w.Close())
	}
	return &syncWaiter{poller: unixAcquirePoller{p}, waiter: p, ready: map[*syncWait]bool{}, wake: wake, pipeR: r, pipeW: w, log: zerowrap.Default()}, nil
}

// watch registers an eventfd for p on the display loop; the wait is ready once
// it fires. Display goroutine only.
func (sw *syncWaiter) watch(p syncPoint) (*syncWait, error) {
	ready, err := p.tl.dev.signalled(p.tl.handle, p.point)
	if err != nil || ready {
		return &syncWait{efd: -1, explicit: true, done: true, failed: err != nil}, err
	}
	w := &syncWait{efd: -1, explicit: true}
	var slot *acquireSlot
	if n := len(sw.slots); n > 0 {
		slot = sw.slots[n-1]
		sw.slots[n-1] = nil
		sw.slots = sw.slots[:n-1]
	} else {
		efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
		if err != nil {
			w.done, w.failed = true, true
			return w, err
		}
		slot = &acquireSlot{efd: efd}
		src, err := sw.src.add(efd, func() {
			if slot.w != nil {
				sw.onAcquire(slot.w)
			}
		})
		if err != nil {
			w.done, w.failed = true, true
			return w, errors.Join(err, unix.Close(efd))
		}
		slot.src = src
	}
	slot.w, w.slot, w.efd = w, slot, slot.efd
	if err := p.tl.dev.eventfd(p.tl.handle, p.point, w.efd); err != nil {
		w.failed = true
		sw.finish(w)
		return w, err
	}
	if sw.pending == nil {
		sw.pending = map[*syncWait]struct{}{}
	}
	sw.pending[w] = struct{}{}
	return w, nil
}

// onAcquire is the eventfd's callback, on the display goroutine.
func (sw *syncWaiter) onAcquire(w *syncWait) {
	if w.done {
		return
	}
	var b [8]byte
	if _, err := unix.Read(w.efd, b[:]); err != nil {
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			return // not signalled yet: keep waiting
		}
		w.failed = true
		sw.finish(w)
		sw.pace()
		return
	}
	sw.recycle(w)
	sw.pace()
}

// destroySlot unregisters before closing; an outstanding kernel write may still
// reference this eventfd, so cancellation must never recycle it.
func (sw *syncWaiter) destroySlot(slot *acquireSlot) {
	slot.w = nil
	slot.src.Remove()
	logging.CloseFD(sw.log, slot.efd, "acquire eventfd")
}

// recycle retains only eventfds whose notification was successfully drained.
func (sw *syncWaiter) recycle(w *syncWait) {
	delete(sw.pending, w)
	slot := w.slot
	slot.w = nil
	if len(sw.slots) < 8 {
		sw.slots = append(sw.slots, slot)
	} else {
		sw.destroySlot(slot)
	}
	w.slot, w.efd, w.done = nil, -1, true
}

// finish destroys an explicit wait's slot and marks it done. It is also safe
// after recycling: dropping an applied commit must not destroy a reused slot.
func (sw *syncWaiter) finish(w *syncWait) {
	delete(sw.pending, w)
	if w.slot != nil {
		sw.destroySlot(w.slot)
		w.slot = nil
	}
	w.efd, w.done = -1, true
}

// watchImplicit waits for a dma-buf's exclusive fences without blocking dispatch.
func (sw *syncWaiter) watchImplicit(b *domain.DMABuf, waits *[4]*syncWait) error {
	if sw.stopped() {
		return unix.EIO
	}
	var fds [4]unix.PollFd
	for i, p := range b.Planes {
		if i >= len(fds) {
			break
		}
		fds[i] = unix.PollFd{Fd: int32(p.File.Fd()), Events: unix.POLLIN}
	}
	planes := fds[:min(len(b.Planes), len(fds))]
	_, err := unix.Poll(planes, 0)
	for errors.Is(err, unix.EINTR) { // a signal, not a fence error
		_, err = unix.Poll(planes, 0)
	}
	if err != nil {
		return err
	}
	for i, fd := range planes {
		if fd.Revents&unix.POLLIN != 0 {
			continue
		}
		if fd.Revents&(unix.POLLERR|unix.POLLNVAL|unix.POLLHUP) != 0 {
			sw.warnPollError()
			return unix.EIO
		}
		dup, err := unix.FcntlInt(uintptr(fd.Fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			for j, w := range waits {
				sw.cancel(w)
				waits[j] = nil
			}
			return err
		}
		waits[i] = sw.add(dup)
		if waits[i].failed {
			for j, w := range waits {
				if w != nil {
					sw.cancel(w)
					waits[j] = nil
				}
			}
			return unix.EIO
		}
	}
	return nil
}

func (sw *syncWaiter) warnPollError() {
	sw.pollError.Do(func() {
		sw.log.Warn().Msg("implicit fence poll error")
	})
}

func (sw *syncWaiter) add(fd int) *syncWait {
	w := &syncWait{efd: fd}
	sw.mu.Lock()
	if sw.terminal {
		sw.mu.Unlock()
		logging.CloseFD(sw.log, fd, "acquire fence")
		return &syncWait{efd: -1, done: true, failed: true}
	}
	sw.added = append(sw.added, w)
	sw.mu.Unlock()
	if sw.start != nil {
		sw.start()
		sw.start = nil
	}
	_, _ = sw.pipeW.Write([]byte{0})
	return w
}

// fired reports whether w's point is signalled, and forgets w once it has.
func (sw *syncWaiter) fired(w *syncWait) bool {
	if w.explicit {
		return w.done // display goroutine only
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if ready, ok := sw.ready[w]; ok {
		delete(sw.ready, w)
		w.done, w.failed = true, !ready
	}
	return w.done
}

// cancel stops watching w (the commit was dropped).
func (sw *syncWaiter) cancel(w *syncWait) {
	if w == nil {
		return
	}
	if w.explicit {
		sw.finish(w)
		return
	}
	if w.efd < 0 {
		return
	}
	w.cancelled.Store(true)
	sw.mu.Lock()
	delete(sw.ready, w)
	sw.mu.Unlock()
	w.done = true
	_, _ = sw.pipeW.Write([]byte{0}) // run closes its fence fd
}

func (sw *syncWaiter) stopped() bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.terminal
}

// fail publishes terminal observations before run closes its descriptors.
// add checks the same mutex, so no new wait can miss this failure handoff.
func (sw *syncWaiter) fail(waits []*syncWait) {
	sw.mu.Lock()
	sw.terminal = true
	for _, group := range [][]*syncWait{waits, sw.added} {
		for _, w := range group {
			if !w.cancelled.Load() {
				sw.ready[w] = false
			}
		}
	}
	sw.mu.Unlock()
	sw.wake()
}

// run polls the implicit dma-buf fence descriptors; it owns and closes them.
func (sw *syncWaiter) run(ctx context.Context) {
	defer logging.CloseFile(sw.log, sw.pipeR, "sync waiter pipe")
	defer func() {
		if err := sw.waiter.Close(); err != nil {
			sw.log.Warn().Err(err).Msg("close sync waiter poller")
		}
	}()
	pipeFD := int(sw.pipeR.Fd())
	// The pipe lives as long as the poller; the fence fds come and go. The
	// poll sleeps until a fence, a new or cancelled wait (the pipe), or the
	// end of ctx.
	var waits []*syncWait
	defer func() {
		sw.mu.Lock()
		waits = append(waits, sw.added...)
		sw.added = nil
		sw.mu.Unlock()
		for _, w := range waits {
			logging.CloseFD(sw.log, w.efd, "acquire fence")
		}
	}()
	sw.waiter.StopOn(ctx)
	if err := sw.waiter.Pin(int32(pipeFD)); err != nil {
		sw.log.Warn().Err(err).Msg("sync waiter")
		sw.fail(nil)
		return
	}
	for ctx.Err() == nil {
		live := waits[:0]
		for _, w := range waits {
			if w.cancelled.Load() {
				logging.CloseFD(sw.log, w.efd, "acquire fence")
				continue
			}
			live = append(live, w)
		}
		waits = live
		fds := []unix.PollFd{{Fd: int32(pipeFD), Events: unix.POLLIN}}
		for _, w := range waits {
			fds = append(fds, unix.PollFd{Fd: int32(w.efd), Events: unix.POLLIN})
		}
		n, err := sw.poller.poll(fds, -1)
		if err != nil && !errors.Is(err, unix.EINTR) {
			sw.fail(waits)
			return
		}
		if n <= 0 {
			continue
		}
		fired := false
		kept := waits[:0]
		for i, w := range waits {
			if w.cancelled.Load() {
				logging.CloseFD(sw.log, w.efd, "acquire fence")
				continue
			}
			revents := fds[i+1].Revents
			if revents&unix.POLLIN == 0 && revents&(unix.POLLERR|unix.POLLNVAL|unix.POLLHUP) == 0 {
				kept = append(kept, w)
				continue
			}
			if revents&unix.POLLIN == 0 {
				sw.warnPollError()
			}
			logging.CloseFD(sw.log, w.efd, "acquire fence")
			sw.mu.Lock()
			if !w.cancelled.Load() {
				sw.ready[w] = revents&unix.POLLIN != 0
				fired = true
			}
			sw.mu.Unlock()
		}
		waits = kept
		// New waits join the next poll.
		if fds[0].Revents != 0 {
			var b [64]byte
			_, _ = sw.pipeR.Read(b[:])
			sw.mu.Lock()
			waits = append(waits, sw.added...)
			sw.added = nil
			sw.mu.Unlock()
		}
		if fired {
			sw.wake()
		}
	}
}

// close stops the waiter's input side.
func (sw *syncWaiter) close() { logging.CloseFile(sw.log, sw.pipeW, "sync waiter pipe") }

// discard releases what run would have closed, for a waiter whose run
// never starts.
func (sw *syncWaiter) discard() {
	logging.CloseFile(sw.log, sw.pipeR, "sync waiter pipe")
	if err := sw.waiter.Close(); err != nil {
		sw.log.Warn().Err(err).Msg("close sync waiter poller")
	}
}

// syncHold is a buffer's explicit-sync state while it is on screen: the
// acquire fence handed to readers and the release point to signal.
type syncHold struct {
	owner   *surface
	acquire *os.File
	release syncPoint
}

// releaseSync signals the release point once nothing reads the buffer,
// and closes the acquire fence.
func (s *Server) releaseSync(h syncHold) {
	if h.acquire != nil {
		logging.CloseFile(s.log, h.acquire, "acquire fence")
	}
	if h.release.set() {
		if err := h.release.tl.dev.signal(h.release.tl.handle, h.release.point); err != nil {
			s.log.Warn().Err(err).Msg("release point")
		} else if h.owner != nil {
			h.owner.releasePointsSignalled++
		}
		h.release.tl.uses--
		s.dropTimeline(h.release.tl)
	}
}

// dropTimeline destroys a timeline the client destroyed once no held
// buffer still needs to signal it.
func (s *Server) dropTimeline(tl *timeline) {
	if !tl.alive && tl.uses <= 0 && tl.handle != 0 {
		if err := tl.dev.destroy(tl.handle); err != nil {
			s.log.Warn().Err(err).Uint32("handle", tl.handle).Msg("destroy syncobj")
		}
		tl.handle = 0
	}
}

// takeSyncPoints moves the surface's requested points to the commit and
// starts waiting for the acquire point's fence.
func (s *surface) takeSyncPoints() {
	st := s.sync
	if st == nil || !st.acquire.set() {
		return
	}
	// The commit's points wait in the surface until queueUpdate moves them
	// into the update: no allocation per commit.
	cs := &s.syncScratch
	*cs = commitSync{acquire: st.acquire, release: st.release}
	st.acquire, st.release = syncPoint{}, syncPoint{}
	cs.acquire.tl.uses++
	cs.release.tl.uses++
	w, err := s.server.syncWait.watch(cs.acquire)
	if err != nil {
		// Keep points owned by the captured commit for safe discard. An
		// unobservable acquire must never reach native rendering.
		s.server.log.Warn().Err(err).Msg("acquire point")
	}
	cs.wait = w
	s.next.sync = cs
}

// syncReady reports whether a commit's acquire point has its fence.
func (s *surface) syncReady(cs *commitSync) bool {
	return cs == nil || cs.wait == nil || s.server.syncWait.fired(cs.wait)
}

// Bound retained waits for each client without advancing unsubmitted work.
const maxDeferredReleasesPerClient = 64

type deferredClient struct {
	client server.Client
	count  int
	gone   bool
}

func (s *Server) deferredClientFor(c server.Client) *deferredClient {
	if s.deferredClients == nil {
		s.deferredClients = make(map[server.Client]*deferredClient)
	}
	if state := s.deferredClients[c]; state != nil {
		return state
	}
	state := &deferredClient{client: c}
	s.deferredClients[c] = state
	c.OnDestroy(func() {
		state.gone = true
		s.abandonDeferredClient(state)
		delete(s.deferredClients, c)
	})
	return state
}

func (s *Server) abandonDeferredClient(client *deferredClient) {
	kept := s.deferredReleases[:0]
	for _, d := range s.deferredReleases {
		if d.client == client {
			d.owner.finishDroppedSync(&d.sync, false)
			client.count--
		} else {
			kept = append(kept, d)
		}
	}
	clear(s.deferredReleases[len(kept):])
	s.deferredReleases = kept
}

// deferredRelease owns points and a wait independently of the retired update.
// Only the display goroutine creates and drains these records.
type deferredRelease struct {
	client *deferredClient
	owner  *surface
	sync   commitSync
}

// dropSync retires an unused attachment. An unready acquire must retain its
// release point until the acquire has a fence; advancing a shared timeline
// sooner could pass work the client has not submitted yet.
func (s *surface) dropSync(cs *commitSync) {
	if cs == nil {
		return
	}
	if cs.fence != nil {
		logging.CloseFile(s.server.log, cs.fence, "acquire fence")
		cs.fence = nil
	}
	if s.syncClient == nil {
		c := server.Client{}
		if s.wl != nil {
			c = s.wl.Client()
		}
		s.syncClient = s.server.deferredClientFor(c)
	}
	if cs.wait != nil && !s.syncClient.gone &&
		!s.server.syncWait.fired(cs.wait) && !cs.wait.failed {
		if s.syncClient.count >= maxDeferredReleasesPerClient {
			s.syncClient.client.PostImplementationError("too many deferred explicit-sync releases")
			s.syncClient.gone = true
			s.server.abandonDeferredClient(s.syncClient)
			s.finishDroppedSync(cs, false)
			return
		}
		s.syncClient.count++
		s.server.deferredReleases = append(s.server.deferredReleases, deferredRelease{client: s.syncClient, owner: s, sync: *cs})
		s.releasePointsDeferred++
		s.server.log.Debug().Uint64("window", uint64(s.root().windowID())).
			Bool("sub", s.sub.parent != nil).
			Uint32("surface", s.surfaceID()).
			Uint64("release_point", cs.release.point).Uint32("release_timeline", cs.release.tl.handle).
			Msg("surface release point deferred")
		return
	}
	s.finishDroppedSync(cs, false)
}

// finishDroppedSync consumes both references exactly once. Protocol object
// destruction does not unset committed points or invalidate retained handles.
func (s *surface) finishDroppedSync(cs *commitSync, shutdown bool) {
	reason := ""
	switch {
	case shutdown:
		reason = "shutdown"
	case s.syncClient != nil && s.syncClient.gone:
		reason = "client_gone"
	case cs.wait == nil:
		reason = "no_wait"
	case cs.wait.failed:
		reason = "wait_failed"
	}
	acquireHandle := cs.acquire.tl.handle
	ready := !shutdown && (s.syncClient == nil || !s.syncClient.gone) &&
		cs.wait != nil && s.server.syncWait.fired(cs.wait) && !cs.wait.failed
	if cs.wait != nil {
		s.server.syncWait.cancel(cs.wait)
	}
	cs.acquire.tl.uses--
	s.server.dropTimeline(cs.acquire.tl)
	if ready {
		s.server.releaseSync(syncHold{owner: s, release: cs.release})
		return
	}
	s.releasePointsDropped++
	// A gone client or a shutdown no longer waits on its release points:
	// dropping them is expected. Other reasons mean a wait went wrong.
	level := zerolog.WarnLevel
	if reason == "client_gone" || reason == "shutdown" {
		level = zerolog.DebugLevel
	}
	s.server.log.WithLevel(level).Uint64("window", uint64(s.root().windowID())).
		Bool("sub", s.sub.parent != nil).
		Uint32("surface", s.surfaceID()).
		Str("reason", reason).
		Uint64("release_point", cs.release.point).
		Uint32("release_timeline", cs.release.tl.handle).
		Uint64("acquire_point", cs.acquire.point).
		Uint32("acquire_timeline", acquireHandle).
		Uint64("release_points_dropped", s.releasePointsDropped).
		Msg("surface release point dropped without signal")
	cs.release.tl.uses--
	s.server.dropTimeline(cs.release.tl)
}

// drainDeferredReleases runs on acquire notification.
// Shutdown abandons remaining waits before the waiter's registrations close.
func (s *Server) drainDeferredReleases(shutdown bool) {
	kept := s.deferredReleases[:0]
	for _, d := range s.deferredReleases {
		cs := &d.sync
		dead := shutdown || d.client.gone
		if dead || cs.wait.failed || s.syncWait.fired(cs.wait) {
			d.owner.finishDroppedSync(cs, shutdown)
			d.client.count--
		} else {
			kept = append(kept, d)
		}
	}
	clear(s.deferredReleases[len(kept):])
	s.deferredReleases = kept
}

// prepareSync exports only after observed readiness, before any current state
// changes. Export failure must not fall back to native implicit synchronization.
func (s *surface) prepareSync(cs *commitSync) bool {
	if cs == nil || cs.fence != nil {
		return true
	}
	f, err := cs.acquire.tl.dev.exportSyncFile(cs.acquire.tl.handle, cs.acquire.point)
	if err != nil || f == nil {
		if f != nil {
			logging.CloseFile(s.server.log, f, "acquire fence")
		}
		s.server.log.Warn().Err(err).Msg("acquire fence export rejected")
		return false
	}
	cs.fence = f
	return true
}

// applySync makes a commit's points the current buffer's: its acquire
// fence goes with the content, its release point waits for release.
func (s *surface) applySync(cs *commitSync) {
	if cs == nil {
		return
	}
	if cs.wait != nil {
		s.server.syncWait.cancel(cs.wait)
	}
	f := cs.fence
	cs.fence = nil
	cs.acquire.tl.uses--
	s.server.dropTimeline(cs.acquire.tl)
	s.hold = syncHold{owner: s, acquire: f, release: cs.release}
}

// acquireSignalled applies what a fired acquire point unblocked: like a
// commit, it ticks inline instead of posting a tick to the display loop.
func (s *Server) acquireSignalled() {
	s.drainDeferredReleases(false)
	s.paceDepth++
	s.wakePacer()
	s.paceDepth--
	if s.paceDepth == 0 && s.paceDirty {
		s.paceDirty = false
		s.paceNow()
	}
}

// releasePending unregisters and closes the explicit waits still pending at
// shutdown. Called once the display loop has stopped.
func (sw *syncWaiter) releasePending() {
	for w := range sw.pending {
		sw.finish(w)
	}
	for _, slot := range sw.slots {
		sw.destroySlot(slot)
	}
	sw.slots = nil
}
