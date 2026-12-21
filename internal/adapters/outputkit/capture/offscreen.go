package capture

import (
	"context"
	"errors"
	"fmt"
	"image"
	"maps"
	"math"
	"os"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/syncfile"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// Offscreen capture: a session of a workspace that is not on screen, or of a
// window (always), is drawn by a dedicated child renderer from
// Scene.CaptureScene, only for requests of that target and never shown. The child is a separate renderer instance: it has
// its own Vulkan device, so its fences are not ordered against the display's.
// It is created on the first request of the workspace and closed when the
// scene stops carrying CaptureScene (once idle), when the workspace or the frame
// size changes, and with the output.

const (
	// MaxOffscreenDim bounds either side of the child image, in pixels.
	MaxOffscreenDim = 16384
	// MaxOffscreenBytes bounds one child image (w*h*4).
	MaxOffscreenBytes = 256 << 20
	// maxChildFences bounds child renders whose GPU reads are not finished.
	// It equals the renderer's frame slots (two): a third Render would make
	// the owner wait for the GPU, so it is refused before it is recorded.
	maxChildFences = 2
)

var (
	// ErrOffscreenUnavailable fails a request whose source is a hidden
	// workspace that this output cannot draw (no child renderer factory).
	ErrOffscreenUnavailable = errors.New("workspace capture source is unavailable")
	// ErrOffscreenGeometry fails a request the child frame cannot serve.
	ErrOffscreenGeometry = errors.New("workspace capture geometry is unsupported")
	// ErrOffscreenBusy fails a request while the child is still busy with
	// another session or size, or has too many renders in flight.
	ErrOffscreenBusy = fmt.Errorf("%w: workspace capture is busy", ports.ErrCaptureTransient)
)

// fenceSlot is one child render whose GPU reads may not be finished: its sync
// file and the read ceiling it implies. ceil holds, for each window the render
// drew, the content Seq the renderer was given. The map is reused for the
// output's lifetime (cleared and refilled), so a steady state allocates
// nothing.
type fenceSlot struct {
	fd   *os.File
	ceil map[domain.WindowID]uint64
}

// release closes the fence and forgets the ceiling, keeping the map.
func (s *fenceSlot) release(log zerowrap.Logger) {
	if s.fd != nil {
		// Release only; completion was polled/waited or the device joined, so a
		// close failure is logged and never changes a verdict.
		logging.CloseFile(log, s.fd, "capture fence")
		s.fd = nil
	}
	clear(s.ceil)
}

// offTarget is what the child draws: a hidden workspace or a window.
type offTarget struct {
	workspace uint64
	window    domain.WindowID
}

// offscreen is owned by the goroutine of its Pipeline.
type offscreen struct {
	log     zerowrap.Logger
	factory func(w, h int) (ports.Renderer, error)
	r       ports.Renderer
	p       *Pipeline // leases of r
	w, h    int
	target  offTarget
	// slots[:nf] are the unfinished child renders, oldest first.
	slots [maxChildFences]fenceSlot
	nf    int
	// capped is the scratch map CapHiddenSeen returns.
	capped map[domain.WindowID]uint64
	// reads is the scratch map of the oldest outstanding child reads.
	reads map[domain.WindowID]uint64
}

// EnableOffscreen lets the pipeline serve requests of a hidden
// workspace with renderers made by factory. Without it they fail closed
// with ErrOffscreenUnavailable.
func (p *Pipeline) EnableOffscreen(factory func(w, h int) (ports.Renderer, error)) {
	p.off = &offscreen{factory: factory, log: p.Log}
}

// HiddenCompleted wakes the owner when a child capture finished; nil (blocks
// forever in a select) while there is no child.
func (p *Pipeline) HiddenCompleted() <-chan *batch {
	if p == nil || p.off == nil || p.off.p == nil {
		return nil
	}
	return p.off.p.completed
}

// RecycleHidden returns a completed child lease.
func (p *Pipeline) RecycleHidden(b *batch) {
	if p != nil && p.off != nil && p.off.p != nil {
		p.off.p.Recycle(b, p.off.r)
	}
}

// HiddenReading reports whether the child may still read client buffers. The
// display's fences do not cover it.
func (p *Pipeline) HiddenReading() bool {
	if p == nil || p.off == nil {
		return false
	}
	p.off.reap()
	return p.off.nf > 0
}

// CapHiddenSeen limits seen, the content Seq per window an output has read,
// to what the unfinished child renders were given: a client buffer newer than
// that may not be released yet on their account. Only windows a render drew
// are capped, each by the lowest ceiling among the unfinished renders that
// drew it (a window the render drew without content is capped at 0); every
// other window is untouched, so the display's own reads are never held back.
// The second result records the oldest outstanding read per window, even
// when Seen needs no cap: those buffers must not be released by a stale-report
// timeout. The last result says whether child reads remain, so the owner keeps
// reporting until they finish. Both maps are pipeline scratch, valid until
// the next call; copy them to keep them.
func (p *Pipeline) CapHiddenSeen(seen map[domain.WindowID]uint64) (map[domain.WindowID]uint64, map[domain.WindowID]uint64, bool) {
	if p == nil || p.off == nil {
		return seen, nil, false
	}
	o := p.off
	o.reap()
	if o.nf == 0 {
		return seen, nil, false
	}
	if o.reads == nil {
		o.reads = make(map[domain.WindowID]uint64)
	}
	clear(o.reads)
	hit := false
	for i := range o.nf {
		for id, c := range o.slots[i].ceil {
			if prev, ok := o.reads[id]; !ok || c < prev {
				o.reads[id] = c
			}
			if seen[id] > c {
				hit = true
			}
		}
	}
	if !hit {
		return seen, o.reads, true
	}
	if o.capped == nil {
		o.capped = make(map[domain.WindowID]uint64, len(seen))
	}
	clear(o.capped)
	maps.Copy(o.capped, seen)
	for i := range o.nf {
		for id, c := range o.slots[i].ceil {
			if v, ok := o.capped[id]; ok && v > c {
				o.capped[id] = c
			}
		}
	}
	return o.capped, o.reads, true
}

// WaitHidden blocks until the child finished reading (headless outputs, which
// have no screen pacing frames anyway). Whatever happens, every fence is
// closed on return: after a failure or a cancelled ctx the rest is not waited
// for (the renderer's Close waits for the device before it frees anything).
func (p *Pipeline) WaitHidden(ctx context.Context) error {
	if p == nil || p.off == nil {
		return nil
	}
	o := p.off
	var first error
	for i := range o.nf {
		if first == nil {
			first = syncfile.Wait(ctx, o.slots[i].fd)
		}
		o.slots[i].release(o.log)
	}
	o.nf = 0
	return first
}

// Retire closes the child once the scene no longer carries CaptureScene and
// nothing of it is in flight. Call it when a frame is prepared, when a child
// lease is recycled and on the idle housekeeping tick.
func (p *Pipeline) Retire(s domain.Scene) {
	if p != nil && p.off != nil && s.CaptureScene == nil && p.off.r != nil && !p.off.busy() {
		p.off.close()
	}
}

// fenceState is what a zero-timeout poll says about a child render fence.
type fenceState int

const (
	fencePending fenceState = iota // GPU work still running (or poll interrupted)
	fenceDone                      // finished: nothing is left to read
	fenceFailed                    // terminal: the GPU failed the work or poll broke
)

// reap forgets the renders whose fence signalled, oldest first kept in order.
// A terminal fence error cannot be waited out, and its hold does not expire:
// the child pipeline is cancelled and joined, then the device is closed (which
// waits for the GPU), and only then are the holds cleared, so every later
// report lifts them. The next request builds a new child.
func (o *offscreen) reap() {
	k := 0
	failed := false
	for i := range o.nf {
		switch pollFence(o.slots[i].fd) {
		case fenceDone:
			o.slots[i].release(o.log)
			continue
		case fenceFailed:
			failed = true
		}
		if k != i {
			o.slots[k], o.slots[i] = o.slots[i], o.slots[k]
		}
		k++
	}
	o.nf = k
	if failed {
		o.close()
	}
}

// pollFence polls a sync file without waiting. It does not allocate.
func pollFence(f *os.File) fenceState {
	fd := int32(f.Fd())
	if fd < 0 {
		return fenceDone // closed: poll would skip it, and nothing is left to wait for
	}
	var pfd [1]unix.PollFd
	pfd[0] = unix.PollFd{Fd: fd, Events: unix.POLLIN}
	n, err := unix.Poll(pfd[:], 0)
	return pollResult(n, err, pfd[0].Revents)
}

// pollResult decides from a zero-timeout poll. A readable fence (or an invalid
// descriptor, which has nothing left to wait for) is done. An interrupted poll
// and a timeout are pending. An error status (POLLERR: the GPU failed the
// work) or any other poll error is terminal: it will never signal.
func pollResult(n int, err error, revents int16) fenceState {
	switch {
	case errors.Is(err, unix.EBADF):
		return fenceDone
	case errors.Is(err, unix.EINTR):
		return fencePending
	case err != nil:
		return fenceFailed
	case n <= 0:
		return fencePending
	case revents&unix.POLLERR != 0:
		return fenceFailed
	case revents&(unix.POLLIN|unix.POLLNVAL) != 0:
		return fenceDone
	}
	return fencePending
}

func (o *offscreen) busy() bool {
	o.reap()
	if o.nf > 0 {
		return true
	}
	if o.p != nil {
		o.p.reclaim(o.r)
		for i := range o.p.batches {
			if o.p.batches[i].frame != nil {
				return true
			}
		}
	}
	return false
}

func (o *offscreen) close() {
	if o.p != nil {
		o.p.Close(o.r)
		o.p = nil
	}
	if o.r != nil {
		o.r.Close()
		o.r = nil
	}
	for i := range o.slots {
		o.slots[i].release(o.log)
	}
	o.nf, o.w, o.h, o.target = 0, 0, 0, offTarget{}
}

// childSize is the physical child image: the workspace frame at the scene
// scale, rounded up.
func childSize(cs *domain.Scene) (w, h int, err error) {
	scale := cs.Scale
	if scale <= 0 {
		scale = 1
	}
	fw, fh := math.Ceil(float64(cs.OutputWidth)*scale), math.Ceil(float64(cs.OutputHeight)*scale)
	if !(fw >= 1 && fh >= 1 && fw <= MaxOffscreenDim && fh <= MaxOffscreenDim) || fw*fh*4 > MaxOffscreenBytes {
		return 0, 0, fmt.Errorf("%w: frame %.0fx%.0f", ErrOffscreenGeometry, fw, fh)
	}
	return int(fw), int(fh), nil
}

// track records the ceiling of a child render on the next free slot: every
// window and layer the render drew, with the content Seq it was given.
func (o *offscreen) track(done *os.File, drawn domain.Scene, surfaces map[domain.WindowID]domain.SurfaceContent) {
	slot := &o.slots[o.nf]
	if slot.ceil == nil {
		slot.ceil = make(map[domain.WindowID]uint64, len(drawn.Windows)+len(drawn.Layers))
	}
	clear(slot.ceil)
	for _, w := range drawn.Windows {
		slot.ceil[w.ID] = surfaces[w.ID].Seq
	}
	for _, l := range drawn.Layers {
		slot.ceil[l.ID] = surfaces[l.ID].Seq
	}
	slot.fd = done
	o.nf++
}

// SubmitHidden serves the workspace requests of s from the child renderer, which
// draws s.CaptureScene without the capture indicator. It consumes
// every request: answered by the worker, or failed here (the display is not
// stopped by a child failure). Request regions are physical output pixels and
// must cover the whole child frame; they are rebased to its origin. Anything smaller needs the viewport
// origin in output coordinates, which the scene does not carry, and fails with
// ErrOffscreenGeometry.
func (p *Pipeline) SubmitHidden(s domain.Scene, surfaces map[domain.WindowID]domain.SurfaceContent, reqs []domain.CaptureRequest) {
	fail := func(err error, qs []domain.CaptureRequest) {
		for _, q := range qs {
			Fail(p.ctx, q, err, p.replies)
		}
	}
	o := p.off
	switch {
	case len(reqs) == 0:
		return
	case !p.captureAllowed(s.Security):
		fail(ErrSecurityState, reqs)
		return
	case s.Off:
		fail(ErrOutputOff, reqs)
		return
	case s.CaptureScene == nil || s.Capture == nil || s.Capture.Workspace == 0 && s.Capture.Window == 0:
		fail(ErrOffscreenUnavailable, reqs)
		return
	case o == nil || o.factory == nil:
		fail(ErrOffscreenUnavailable, reqs)
		return
	case p.ctx.Err() != nil:
		fail(p.ctx.Err(), reqs)
		return
	}
	cs := s.CaptureScene
	w, h, err := childSize(cs)
	if err != nil {
		fail(err, reqs)
		return
	}
	target := offTarget{workspace: s.Capture.Workspace, window: s.Capture.Window}
	if o.r != nil && (o.target != target || o.w != w || o.h != h) {
		if o.busy() {
			fail(ErrOffscreenBusy, reqs)
			return
		}
		o.close()
	}
	o.reap()
	if o.nf == len(o.slots) {
		// Refused before Render: a third frame would make the owner wait.
		fail(ErrOffscreenBusy, reqs)
		return
	}
	if o.r == nil {
		r, err := o.factory(w, h)
		if err != nil {
			fail(fmt.Errorf("%w: %v", ErrOffscreenUnavailable, err), reqs) //nolint:errorlint // callers match only the sentinel
			return
		}
		child := NewPipeline(p.ctx, p.replies)
		child.Log = p.Log
		o.r, o.p, o.w, o.h, o.target = r, child, w, h, target
		o.p.Security, o.p.CPUReadback = p.Security, p.CPUReadback
	}
	// Request regions are physical pixels of the output, and the scene does
	// not carry the workspace viewport's origin in output coordinates, so they
	// cannot place a crop. The child image is the whole frame: a request for
	// all of it has the child's size and starts at the child's origin. A
	// smaller region would need that origin; guessing it would return the
	// wrong crop, so it fails.
	k := 0
	for _, q := range reqs {
		if q.Region.Dx() != w || q.Region.Dy() != h {
			// A resize the request has not caught up with: transient, the
			// next try uses the new size or new buffer constraints.
			Fail(p.ctx, q, fmt.Errorf("%w: %w: region %v is not the whole %dx%d workspace frame", ports.ErrCaptureTransient, ErrOffscreenGeometry, q.Region, w, h), p.replies)
			continue
		}
		q.Region = image.Rect(0, 0, w, h)
		reqs[k] = q
		k++
	}
	clear(reqs[k:])
	reqs = reqs[:k]
	if k == 0 {
		return
	}
	// The child never shows the indicator; it has no layers, so nothing of
	// an exclusion can be in it.
	child := plain(*cs)
	if !p.captureAllowed(s.Security) {
		fail(ErrSecurityState, reqs)
		return
	}
	done, err := o.r.Render(child, surfaces)
	// This device's reads are independent of the display. Even a rejected
	// capture retains its render fence/ceilings until GPU completion.
	if done != nil {
		o.track(done, child, surfaces)
	}
	if err != nil {
		fail(fmt.Errorf("render workspace: %w", err), reqs)
		return
	}
	o.p.gating = p.gating
	// Immutable parent scene epoch, not the excluder's rewritten child scene.
	// SubmitScoped rechecks immediately before native BeginCapture.
	o.p.SubmitScoped(s.Security, o.r, reqs)
}
