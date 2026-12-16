package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/bnema/neferwl/internal/adapters/statewire"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// maxSubscribers is how many state subscriptions a server serves at once.
const maxSubscribers = 8

// errSubscribersBusy refuses a subscription beyond maxSubscribers.
var errSubscribersBusy = errors.New("too many subscribers")

// capsSource is what a subscriber's writer asks before each line: the caps
// the peer holds now. *connPeer implements it.
type capsSource interface{ caps() domain.Caps }

var _ capsSource = (*connPeer)(nil)

// deadlineWriter is a connection the writer can bound in time.
type deadlineWriter interface {
	io.Writer
	SetWriteDeadline(time.Time) error
}

// hub fans the core's state events out to subscribers. It never blocks on
// one: each subscriber keeps only the latest event for its own writer.
type hub struct {
	ids     *workspaceid.IDs
	timeout time.Duration
	// security is sampled by writers of a desktop hub, to stop streaming
	// before core's next publish reports the lock; nil on a headless one.
	security ports.SessionSecurity

	mu   sync.Mutex
	last domain.StateEvent
	has  bool
	subs map[*subscriber]struct{}
}

// newHub makes a hub. A desktop hub (security non-nil) suspends its streams
// while the session is protected.
func newHub(ids *workspaceid.IDs, security ports.SessionSecurity, timeout time.Duration) *hub {
	return &hub{ids: ids, security: security, timeout: timeout, subs: map[*subscriber]struct{}{}}
}

// run feeds the hub from the core's events until ctx ends.
func (h *hub) run(ctx context.Context, events <-chan domain.StateEvent) {
	for {
		select {
		case ev := <-events:
			h.publish(ev)
		case <-ctx.Done():
			return
		}
	}
}

// publish records ev as the latest and offers it to every subscriber.
func (h *hub) publish(ev domain.StateEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last, h.has = ev, true
	for s := range h.subs {
		s.offer(ev)
	}
}

func (h *hub) protected() bool {
	return h.security != nil && h.security.Snapshot().Protected
}

// subscribe starts a subscriber writing to w. done runs once its writer has
// stopped (write error or timeout, lost caps, ctx): the caller closes the
// connection there. ack, when non-nil, is the first line, written by the
// subscriber's own writer so no event line can precede it. A late joiner starts from the latest event.
func (h *hub) subscribe(ctx context.Context, w deadlineWriter, peer capsSource, ack any, done func()) error {
	h.mu.Lock()
	if len(h.subs) >= maxSubscribers {
		h.mu.Unlock()
		return errSubscribersBusy
	}
	s := &subscriber{h: h, w: w, peer: peer, ack: ack, done: done, wake: make(chan struct{}, 1), needReset: true}
	h.subs[s] = struct{}{}
	if h.has {
		s.offer(h.last)
	}
	h.mu.Unlock()
	go s.run(ctx)
	return nil
}

func (h *hub) remove(s *subscriber) {
	h.mu.Lock()
	delete(h.subs, s)
	h.mu.Unlock()
}

// subscriber is one stream. offer is the hub's side; everything below the
// writer state comment belongs to its writer goroutine.
type subscriber struct {
	h    *hub
	w    deadlineWriter
	peer capsSource
	ack  any
	done func()
	wake chan struct{}

	mu   sync.Mutex
	slot domain.StateEvent
	has  bool
	// sawLock remembers a locked event the latest-wins slot has since
	// replaced, so the stream still says locked before resetting.
	sawLock bool

	// Writer state.
	lastRev    uint64
	lastState  domain.State
	needReset  bool // the next state line is a reset
	lockedSent bool
}

func (s *subscriber) offer(ev domain.StateEvent) {
	s.mu.Lock()
	s.slot, s.has = ev, true
	if ev.Locked {
		s.sawLock = true
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *subscriber) run(ctx context.Context) {
	defer func() {
		s.h.remove(s)
		s.done()
	}()
	if s.ack != nil && s.write(s.ack) != nil {
		return
	}
	for {
		select {
		case <-s.wake:
		case <-ctx.Done():
			return
		}
		s.mu.Lock()
		ev, has, sawLock := s.slot, s.has, s.sawLock
		s.has, s.sawLock = false, false
		s.mu.Unlock()
		if has && !s.send(ev, sawLock) {
			return
		}
	}
}

type stateLine struct {
	Event   string          `json:"event"`
	Rev     uint64          `json:"rev"`
	Prev    uint64          `json:"prev"`
	Changed []string        `json:"changed"`
	State   statewire.State `json:"state"`
}

type resetLine struct {
	Event string          `json:"event"`
	Rev   uint64          `json:"rev"`
	Reset bool            `json:"reset"`
	State statewire.State `json:"state"`
}

type eventLine struct {
	Event string `json:"event"`
	Error string `json:"error,omitempty"`
}

// send writes what ev calls for; false ends the stream.
func (s *subscriber) send(ev domain.StateEvent, sawLock bool) bool {
	if s.peer.caps()&domain.CapRead == 0 {
		_ = s.write(eventLine{Event: "end", Error: ports.ControlErrForbidden})
		return false
	}
	// No state byte leaves while locked, even before core reports the lock.
	guard := s.h.protected()
	if sawLock || ev.Locked || guard {
		if !s.lockedSent {
			if s.write(eventLine{Event: "locked"}) != nil {
				return false
			}
			s.lockedSent = true
		}
		s.needReset = true
		if ev.Locked || guard {
			return true
		}
	}
	if !s.needReset && ev.Rev <= s.lastRev {
		return true
	}
	var line any
	if s.needReset {
		line = resetLine{Event: "state", Rev: ev.Rev, Reset: true, State: statewire.FromDomain(ev.State, s.h.ids)}
	} else {
		line = stateLine{Event: "state", Rev: ev.Rev, Prev: s.lastRev, Changed: domain.StateChanges(s.lastState, ev.State).Names(), State: statewire.FromDomain(ev.State, s.h.ids)}
	}
	if s.write(line) != nil {
		return false
	}
	s.lastRev, s.lastState, s.needReset, s.lockedSent = ev.Rev, ev.State, false, false
	return true
}

// write sends one line within the write timeout.
func (s *subscriber) write(v any) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		return err
	}
	if err := s.w.SetWriteDeadline(time.Now().Add(s.h.timeout)); err != nil {
		return err
	}
	_, err := s.w.Write(buf.Bytes())
	return err
}
