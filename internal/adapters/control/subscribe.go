package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/bnema/neferwl/internal/adapters/statewire"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// maxSubscribers is how many state subscriptions a server serves at once.
const maxSubscribers = 8

// streamEventKinds lists base kinds followed by optional input and its tagging capability.
var streamEventKinds = [...]string{"state", "locked", "end", "input", "input-virtual"}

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

// published is one event as the hub shares it with every subscriber. It is
// immutable but for its lazy encodings, so each state is turned into JSON
// once, whatever the number of subscribers.
type published struct {
	ev  domain.StateEvent
	ids *workspaceid.IDs

	once  sync.Once
	state []byte // the state object, encoded on first use

	mu      sync.Mutex
	changed [4]changedSlot
	nchange int
}

// changedSlot caches the categories between the state of revision prev and
// this one: subscribers that follow each other share their prev.
type changedSlot struct {
	prev uint64
	c    domain.StateChange
}

// stateJSON is the encoded state, made on first call.
func (p *published) stateJSON() []byte {
	p.once.Do(func() {
		// A State holds nothing json cannot encode.
		p.state, _ = json.Marshal(statewire.FromDomain(p.ev.State, p.ids))
	})
	return p.state
}

// changedSince is the categories in which this state differs from the state
// of revision prev, which a subscriber holds as before.
func (p *published) changedSince(prev uint64, before domain.State) domain.StateChange {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, slot := range p.changed[:p.nchange] {
		if slot.prev == prev {
			return slot.c
		}
	}
	c := domain.StateChanges(before, p.ev.State)
	if p.nchange < len(p.changed) {
		p.changed[p.nchange] = changedSlot{prev, c}
		p.nchange++
	}
	return c
}

// changedJSON is the `changed` array of each set of categories.
var changedJSON = func() (table [1 << 5][]byte) {
	for c := range table {
		names, _ := json.Marshal(domain.StateChange(c).Names())
		table[c] = names
	}
	return table
}()

// hub fans the core's state and input events out to subscribers without
// waiting for their writers. Each keeps only the latest state and one
// pending input flag per source.
type hub struct {
	ids     *workspaceid.IDs
	timeout time.Duration
	// security is sampled by writers of a desktop hub, to stop streaming
	// before core's next publish reports the lock; nil on a headless one.
	security ports.SessionSecurity

	mu sync.Mutex
	// lastEv is the latest event; lastRec is its shared record, made when
	// there is someone to share it with.
	lastEv  domain.StateEvent
	lastRec *published
	has     bool
	subs    map[*subscriber]struct{}
}

// newHub makes a hub. A desktop hub (security non-nil) suspends its streams
// while the session is protected.
func newHub(ids *workspaceid.IDs, security ports.SessionSecurity, timeout time.Duration) *hub {
	return &hub{ids: ids, security: security, timeout: timeout, subs: map[*subscriber]struct{}{}}
}

// run feeds the hub from the core's events until ctx ends.
func (h *hub) run(ctx context.Context, events <-chan domain.StateEvent, input *ports.UserInputMailbox) {
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			h.publish(ev)
		case <-input.Wake():
			if pending := input.Take(); pending != 0 {
				h.input(pending)
			}
		case <-ctx.Done():
			return
		}
	}
}

// publish records ev as the latest and offers it to every subscriber.
func (h *hub) publish(ev domain.StateEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastEv, h.has = ev, true
	if len(h.subs) == 0 {
		h.lastRec = nil
		return
	}
	h.lastRec = &published{ev: ev, ids: h.ids}
	for s := range h.subs {
		s.offer(h.lastRec)
	}
}

// input schedules at most one pending input line per source per subscriber.
func (h *hub) input(ev domain.UserInput) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 || h.lastEv.Locked || h.protected() {
		return
	}
	for s := range h.subs {
		s.mu.Lock()
		s.pendingInput = s.pendingInput || ev&domain.PhysicalInput != 0
		s.pendingVirtual = s.pendingVirtual || ev&domain.VirtualInput != 0
		s.mu.Unlock()
		s.notify()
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
		if h.lastRec == nil {
			h.lastRec = &published{ev: h.lastEv, ids: h.ids}
		}
		s.offer(h.lastRec)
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
	slot *published
	// sawLock remembers a locked event the latest-wins slot has since
	// replaced, so the stream still says locked before resetting.
	sawLock        bool
	pendingInput   bool
	pendingVirtual bool

	// Writer state.
	last       *published // the state line sent last
	buf        []byte     // the header of the last state line, reused
	parts      [3][]byte  // header, shared state, closing of a state line
	iov        net.Buffers
	needReset  bool // the next state line is a reset
	lockedSent bool
}

func (s *subscriber) offer(p *published) {
	s.mu.Lock()
	s.slot = p
	if p.ev.Locked {
		s.sawLock = true
		s.pendingInput, s.pendingVirtual = false, false
	}
	s.mu.Unlock()
	s.notify()
}

func (s *subscriber) notify() {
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
		p, sawLock, input, virtual := s.slot, s.sawLock, s.pendingInput, s.pendingVirtual
		s.slot, s.sawLock, s.pendingInput, s.pendingVirtual = nil, false, false, false
		s.mu.Unlock()
		if (p != nil || input || virtual) && !s.send(p, sawLock, input, virtual) {
			return
		}
	}
}

type eventLine struct {
	Event string `json:"event"`
	Error string `json:"error,omitempty"`
}

// send writes pending input before state, but only after the initial reset.
// False ends the stream.
func (s *subscriber) send(p *published, sawLock, input, virtual bool) bool {
	if s.peer.caps()&domain.CapRead == 0 {
		_ = s.write(eventLine{Event: "end", Error: ports.ControlErrForbidden})
		return false
	}
	// Check the live guard even before core reports the lock.
	guard := s.h.protected()
	if (input || virtual) && !s.needReset && !sawLock && !guard && (p == nil || !p.ev.Locked) {
		line := virtualInputLine
		if input {
			line = inputLine
		}
		if s.writeLine(line) != nil {
			return false
		}
		// The input write may have blocked. Recheck caps and protection
		// before writing another input or state line.
		if p != nil || (input && virtual) {
			return s.send(p, false, false, input && virtual)
		}
	}
	if p == nil {
		return true
	}
	ev := p.ev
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
	if !s.needReset && ev.Rev <= s.last.ev.Rev {
		return true
	}
	// The lines are the JSON the encoder gives for the same fields, in the
	// same order, with the shared encoding of the state in place.
	b := append(s.buf[:0], `{"event":"state","rev":`...)
	b = strconv.AppendUint(b, ev.Rev, 10)
	if s.needReset {
		b = append(b, `,"reset":true`...)
	} else {
		b = append(b, `,"prev":`...)
		b = strconv.AppendUint(b, s.last.ev.Rev, 10)
		b = append(b, `,"changed":`...)
		b = append(b, changedJSON[p.changedSince(s.last.ev.Rev, s.last.ev.State)]...)
	}
	b = append(b, `,"state":`...)
	s.buf = b
	// The encoded state is shared by every subscriber: it is written as it
	// is, not copied into this subscriber's line. WriteTo consumes the
	// slice, so it is cut from the array again each time.
	s.parts = [3][]byte{b, p.stateJSON(), stateLineEnd}
	s.iov = s.parts[:]
	if s.writeBuffers(&s.iov) != nil {
		return false
	}
	s.last, s.needReset, s.lockedSent = p, false, false
	return true
}

// write sends one small line, encoded from v, within the write timeout.
func (s *subscriber) write(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.writeLine(append(line, '\n'))
}

var (
	inputLine        = []byte("{\"event\":\"input\"}\n")
	virtualInputLine = []byte("{\"event\":\"input\",\"virtual\":true}\n")
)

// stateLineEnd closes a state line.
var stateLineEnd = []byte("}\n")

// writeBuffers sends one line made of several parts within the write
// timeout: one writev on a socket.
func (s *subscriber) writeBuffers(v *net.Buffers) error {
	if err := s.w.SetWriteDeadline(time.Now().Add(s.h.timeout)); err != nil {
		return err
	}
	_, err := v.WriteTo(s.w)
	return err
}

// writeLine sends one finished line within the write timeout.
func (s *subscriber) writeLine(line []byte) error {
	if err := s.w.SetWriteDeadline(time.Now().Add(s.h.timeout)); err != nil {
		return err
	}
	_, err := s.w.Write(line)
	return err
}
