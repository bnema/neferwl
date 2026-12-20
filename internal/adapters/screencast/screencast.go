// Package screencast serves the GNOME screen cast and screenshot D-Bus

// interfaces (org.gnome.Mutter.ScreenCast, org.gnome.Mutter.DisplayConfig,
// org.gnome.Shell.Introspect, org.gnome.Shell.Screenshot) so that
// xdg-desktop-portal-gnome can offer monitor and window sharing and
// screenshots. A cast is a PipeWire Video/Source node whose frames the
// wayland server renders into the node's buffers (domain.CastCommand), and a
// screenshot is taken by running nefercap.
//
// One owner goroutine, locked to its OS thread, owns all state: the D-Bus
// connection, the PipeWire loop, the sessions and the streams. It waits for
// the bus, the PipeWire loop and wake-ups from other goroutines (the wayland
// sink and screenshot jobs) in a single poll. Callers are checked against
// the capture permission through a pidfd before anything is dispatched.
package screencast

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerobus"
	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/busretry"
	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/fdwait"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// The bus names served, and the bounds of the fixed tables.
const (
	nameScreenCast    = "org.gnome.Mutter.ScreenCast"
	nameDisplayConfig = "org.gnome.Mutter.DisplayConfig"
	nameIntrospect    = "org.gnome.Shell.Introspect"
	nameScreenshot    = "org.gnome.Shell.Screenshot"
	busDaemon         = "org.freedesktop.DBus"
	busDaemonPath     = "/org/freedesktop/DBus"

	maxSessions = 8  // live sessions
	maxStreams  = 4  // streams per session
	maxPending  = 16 // requests waiting for a caller check
	maxCallers  = 32 // checked D-Bus peers
	maxArg      = 128

	// sinkCap bounds the wayland events waiting for the owner. Damage past
	// it is merged into a flag; nothing else is dropped.
	sinkCap = 256

	// shotTimeout bounds a nefercap run.
	shotTimeout = 60 * time.Second

	// shutdownWait bounds the wait for frames still in flight at shutdown,
	// once the service itself is stopping.
	shutdownWait = 2 * time.Second

	// shutdownPoll is how often shutdown looks again for the events that
	// settle a frame in flight.
	shutdownPoll = 5 * time.Millisecond
)

var _ ports.CastSink = (*Service)(nil)

// Service is the screencast adapter. Create it with New and run it once
// with Run; Push and Inventory are the only methods other goroutines call.
type Service struct {
	policy func() *permissions.Policy
	cmds   chan<- domain.CastCommand
	log    zerowrap.Logger

	poller  *fdwait.Poller
	initErr error

	// Seams; tests replace them before Run.
	clock   ports.Clock
	dial    dialer
	pw      pipewireOpener
	peers   peerResolver
	runner  runner
	address string // session bus when empty
	env     []string

	// Transport: filled by other goroutines, drained by the owner.
	mu               sync.Mutex
	queue            []domain.CastEvent
	spare            []domain.CastEvent
	lost             bool // damage was merged away
	woken            bool
	invNew           *domain.CastInventory
	shotRes          shotResult
	permissionsDirty bool

	// Owner state.
	ctx       context.Context // the attempt's: it ends with the attempt
	conn      bus
	connClose sync.Once
	pwc       videoCore
	gpu       ports.CastBufferAllocator // exports the cast buffers; nil: no cast
	owns      [4]bool                   // nameScreenCast, nameDisplayConfig, nameIntrospect, nameScreenshot
	inv       domain.CastInventory
	haveInv   bool
	callers   [maxCallers]caller
	pending   [maxPending]pending
	// sessions is a pointer so that a shutdown at process exit that had to
	// leave a PipeWire source behind can abandon the table: the source's
	// handler still points into it, so it is never reset or reused.
	sessions *[maxSessions]session
	nextSess uint32
	nextStrm uint32
	nextCast uint64
	waitFor  time.Duration // time to the next paced frame, 0 when none
	shot     shotState
	shotSeq  uint64 // ID of the last screenshot job; never reset
	fatal    error
	jobs     sync.WaitGroup
	drain    time.Duration // how long shutdown waits for frames once the service stops

	// Test seams, nil in production: each gets a non-blocking signal on the
	// owner goroutine, so a test waits on the event instead of polling.
	inventoryApplied chan<- struct{} // after applyInventory
	sessionsReaped   chan<- struct{} // after reap freed at least one session
}

// NotifyInventoryApplied makes the owner send on ch, without blocking, after
// each inventory it applied. A test seam: call it before Run; nil in
// production.
func (s *Service) NotifyInventoryApplied(ch chan<- struct{}) { s.inventoryApplied = ch }

// signal sends on ch without blocking; a nil ch is a no-op.
func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// New creates the service. policy returns the permissions in force; only
// callers holding the capture cap are served (a nil policy serves nobody);
// cmds carries the commands for the wayland server.
func New(policy func() *permissions.Policy, cmds chan<- domain.CastCommand, log zerowrap.Logger) *Service {
	s := &Service{
		policy: policy,
		cmds:   cmds,
		log:    log,
		clock:  clock.System{},
		dial:   zerobusDialer{},
		pw:     realPipeWire{},
		peers:  pidfdPeers{},
		queue:  make([]domain.CastEvent, 0, sinkCap),
		spare:  make([]domain.CastEvent, 0, sinkCap),

		sessions: new([maxSessions]session),
		drain:    shutdownWait,
	}
	s.poller, s.initErr = fdwait.New()
	return s
}

// Close releases the poller when the service is abandoned before Run.
// Call it only before Run and before sharing the service with other goroutines.
// Repeated calls are harmless.
func (s *Service) Close() error {
	if s.poller == nil {
		return nil
	}
	poller := s.poller
	s.poller = nil
	return poller.Close()
}

// SetCastBuffers sets the GPU that exports the casts' DMA-BUF buffers.
// Without one no cast starts. Call it before Run.
func (s *Service) SetCastBuffers(gpu ports.CastBufferAllocator) { s.gpu = gpu }

// SetEnv sets the environment nefercap runs in (WAYLAND_DISPLAY names this
// compositor). Call it before Run.
func (s *Service) SetEnv(env []string) { s.env = env }

// Push queues an event of the wayland server for the owner. It never blocks.
func (s *Service) Push(ev domain.CastEvent) {
	s.mu.Lock()
	if ev.Kind == domain.CastDamage && len(s.queue) >= sinkCap {
		s.lost = true
	} else {
		s.queue = append(s.queue, ev)
	}
	s.unlockAndWake()
}

// Inventory takes the new outputs and windows; the owner publishes them.
func (s *Service) Inventory(inv domain.CastInventory) {
	s.mu.Lock()
	s.invNew = &inv
	s.unlockAndWake()
}

// PermissionsChanged wakes the owner to revalidate its sessions. It can be
// called from any goroutine, including when no service was configured.
func (s *Service) PermissionsChanged() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.permissionsDirty = true
	s.unlockAndWake()
}

// unlockAndWake releases s.mu, which the caller holds, and wakes the owner
// unless a wake is already pending.
func (s *Service) unlockAndWake() {
	wake := !s.woken
	s.woken = true
	s.mu.Unlock()
	if wake {
		s.wake()
	}
}

func (s *Service) wake() {
	if s.poller != nil {
		s.poller.Wake()
	}
}

// take swaps out what other goroutines queued. The events stay valid until
// the next take.
func (s *Service) take() (evs []domain.CastEvent, lost bool, inv *domain.CastInventory, shot *shotResult, permissionsDirty bool) {
	s.mu.Lock()
	s.spare, s.queue = s.queue, s.spare[:0]
	evs, lost, inv = s.spare, s.lost, s.invNew
	s.lost, s.invNew, s.woken = false, nil, false
	if s.shotRes.ready {
		r := s.shotRes
		s.shotRes = shotResult{}
		shot = &r
	}
	permissionsDirty, s.permissionsDirty = s.permissionsDirty, false
	s.mu.Unlock()
	return evs, lost, inv, shot, permissionsDirty
}

// Run serves until ctx ends. A lost bus or a name that others own is tried
// again after retry, growing to a minute. It returns once every job and
// stream is released.
func (s *Service) Run(ctx context.Context, retry time.Duration) {
	if s.initErr != nil {
		s.log.Warn().Err(s.initErr).Msg("screencast disabled")
		return
	}
	if s.poller == nil {
		return
	}
	defer func() {
		if err := s.poller.Close(); err != nil {
			s.log.Warn().Err(err).Msg("close screencast poller")
		}
	}()
	s.poller.StopOn(ctx)
	if s.runner == nil {
		s.runner = execRunner{env: s.env}
	}
	busretry.Run(ctx, retry, "D-Bus screencast", s.log, s.attempt)
	s.jobs.Wait()
}

// attempt is one connection of the service to the buses.
func (s *Service) attempt(parent context.Context) (err error) {
	// The PipeWire loop belongs to this OS thread for its whole life.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	conn, err := s.dial.Dial(parent, s.address)
	if err != nil {
		return err
	}

	// The screenshot job of this attempt ends with it.
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s.reset(ctx, conn)
	defer s.closeBus()
	if s.pwc, err = s.pw.Open(); err != nil {
		s.pwc = nil
		s.log.Warn().Err(err).Msg("PipeWire unavailable: screen casting is not offered")
	}
	defer s.shutdown(parent)
	if err = s.acquire(); err != nil {
		return err
	}
	return s.loop(ctx)
}

// reset clears the owner state of a previous attempt.
func (s *Service) reset(ctx context.Context, conn bus) {
	s.ctx, s.conn, s.fatal = ctx, conn, nil
	s.connClose = sync.Once{}
	s.owns = [4]bool{}
	s.haveInv = false
	s.callers = [maxCallers]caller{}
	s.pending = [maxPending]pending{}
	*s.sessions = [maxSessions]session{}
	s.shot = shotState{}
}

// closeBus shares cancellation and owner cleanup without closing twice.
func (s *Service) closeBus() {
	s.connClose.Do(func() {
		if err := s.conn.Close(); err != nil {
			s.log.Warn().Err(err).Msg("close session bus")
		}
	})
}

// acquire watches departures and takes the names.
func (s *Service) acquire() (err error) {
	// zerobus permits Close concurrently with a blocked read. Join a callback
	// that has started before handing the connection back to the owner.
	done := make(chan struct{})
	stop := context.AfterFunc(s.ctx, func() {
		defer close(done)
		s.closeBus()
	})
	defer func() {
		if !stop() {
			<-done
		}
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("acquire D-Bus names: %w", ctxErr)
		}
	}()
	if err := s.ctx.Err(); err != nil {
		return err
	}

	rule := "type='signal',sender='" + busDaemon + "',interface='" + busDaemon + "',member='NameOwnerChanged',arg2=''"
	if err := s.conn.AddMatch(rule); err != nil {
		return err
	}
	names := [4]string{nameScreenCast, nameDisplayConfig, nameIntrospect, nameScreenshot}
	got := 0
	for i, name := range names {
		if i == 0 && s.pwc == nil {
			continue
		}
		code, err := s.requestName(name)
		if err != nil {
			return err
		}
		if code != zerobus.NamePrimaryOwner && code != zerobus.NameAlreadyOwner {
			s.log.Warn().Str("name", name).Msg("name owned by another program; not served")
			continue
		}
		s.owns[i] = true
		got++
		s.log.Info().Str("name", name).Msg("serving")
	}
	if got == 0 {
		return errors.New("no D-Bus name acquired")
	}
	return nil
}

// requestName waits for a name reply while dispatching all other messages.
// Unlike Conn.RequestName (which uses Call with a nil Handle), this shares
// the normal owner dispatch path. Handlers only Send, never make nested Calls,
// and decode requests before the next read reuses the receive buffer.
func (s *Service) requestName(name string) (uint32, error) {
	e, serial := s.conn.NewMethodCall(busDaemon, busDaemonPath, busDaemon, "RequestName", "su")
	e.Str(name)
	e.Uint32(zerobus.NameFlagDoNotQueue)
	if _, err := s.conn.Send(); err != nil {
		return 0, err
	}
	for {
		m, err := s.conn.ReadMessage()
		if err != nil {
			return 0, err
		}
		if m.ReplySerial == serial && (m.Type == zerobus.TypeMethodReturn || m.Type == zerobus.TypeError) {
			if m.Type == zerobus.TypeError {
				replyErr := &zerobus.Error{Name: strings.Clone(m.ErrorName)}
				if strings.HasPrefix(m.Signature, "s") {
					replyErr.Message = strings.Clone(m.Body().Str())
				}
				return 0, replyErr
			}
			r := m.Body()
			code := r.Uint32()
			return code, r.Err()
		}
		s.onMessage(m)
		if s.fatal != nil {
			return 0, s.fatal
		}
	}
}

// loop waits for the bus, PipeWire and other goroutines and serves them.
func (s *Service) loop(ctx context.Context) error {
	rc, err := s.conn.SyscallConn()
	if err != nil {
		return err
	}
	busFD := int32(-1)
	if err := rc.Control(func(fd uintptr) { busFD = int32(fd) }); err != nil {
		return err
	}
	var fds [2]unix.PollFd
	for ctx.Err() == nil {
		for s.fatal == nil && s.conn.Buffered() {
			s.readOne()
		}
		if s.pwc != nil {
			s.pwc.Iterate()
		}
		s.service()
		if s.fatal != nil {
			return s.fatal
		}
		fds[0] = unix.PollFd{Fd: busFD, Events: unix.POLLIN}
		n := 1
		if s.pwc != nil {
			fds[1] = unix.PollFd{Fd: int32(s.pwc.Fd()), Events: unix.POLLIN}
			n = 2
		}
		if _, err := s.poller.Poll(fds[:n], s.timeout()); err != nil {
			return err
		}
		if fds[0].Revents != 0 {
			s.readOne()
		}
	}
	return nil
}

// readOne reads and handles one message; the read may wait for the rest of
// a message that arrived in part.
func (s *Service) readOne() {
	m, err := s.conn.ReadMessage()
	if err != nil {
		s.fatal = err
		return
	}
	s.onMessage(m)
}

// service applies everything the other goroutines queued, then produces the
// frames that are due.
func (s *Service) service() {
	evs, lost, inv, shot, permissionsDirty := s.take()
	if permissionsDirty {
		s.forEachSession(func(sess *session) {
			sess.checkedPolicy = nil
			s.checkSessionPermission(sess)
		})
	}
	if inv != nil {
		s.applyInventory(*inv)
	}
	if lost {
		s.forEachStream(func(st *stream) { st.dirty = true })
	}
	for i := range evs {
		s.onCastEvent(&evs[i])
	}
	if shot != nil {
		s.onShotDone(shot)
	}
	s.pumpAll(s.clock.Now())
	s.reap()
}

// shutdown ends the attempt: the screenshot job is stopped and joined, every
// session is closed, and every stream is pumped until it released its
// resources: CastClose goes to the wayland server, a frame still in flight
// is waited for (its buffer is lent to the wayland server), then the source
// is destroyed and its buffers released. Only then is PipeWire closed.
// The pidfds of the cached callers are closed first. parent is the context
// the service runs under; the attempt's own context
// may have ended for another reason.
//
// While parent is alive the attempt ended by itself (the bus was lost) and a
// new one follows. The wayland server is alive and answers every CastFrame
// with a CastFrameDone, so the wait for the frames in flight has no
// deadline: a source left behind would keep its slot in the process-wide
// table of PipeWire video sources for good, and repeated reconnects would
// exhaust it. If parent ends meanwhile, the wait is bounded as below.
//
// Once parent has ended, the process is going away and the wait for the
// frames in flight is bounded by s.drain. When a frame does not come back in
// time, the source cannot be destroyed safely. It is left as it is, with its
// loop, to the process exit. The sessions table that its handler points into
// is abandoned (never reset or reused) and a new one takes its place.
func (s *Service) shutdown(parent context.Context) {
	s.stopShot()
	// The cached pidfds belong to this attempt's bus connection.
	for i := range s.callers {
		s.callers[i].release()
	}
	s.forEachSession(func(sess *session) { s.closeSession(sess, true) })
	var deadline time.Time // set once parent ended
	for {
		evs, _, _, _, _ := s.take()
		for i := range evs {
			s.onCastEvent(&evs[i])
		}
		s.pumpAll(s.clock.Now())
		s.reap()
		if !s.streamsLive() {
			break
		}
		if deadline.IsZero() && parent.Err() != nil {
			deadline = time.Now().Add(s.drain)
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			s.log.Warn().Int("streams", s.streamCount()).Msg("frames still in flight at shutdown; PipeWire resources are left to the process exit")
			s.sessions = new([maxSessions]session)
			s.pwc = nil
			return
		}
		time.Sleep(shutdownPoll)
	}
	if s.pwc != nil {
		s.pwc.Close()
		s.pwc = nil
	}
}

// timeout is the poll timeout in milliseconds: the time to the next frame
// that only waits for its interval, or -1.
func (s *Service) timeout() int {
	wait := s.waitFor
	s.waitFor = 0
	if wait <= 0 {
		return -1
	}
	return int((wait + time.Millisecond - 1) / time.Millisecond)
}
