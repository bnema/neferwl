package libinput

import (
	"context"
	"sync"
	"time"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// forwarder decouples reading libinput from core. libinput keeps reading
// devices at their full rate and never blocks on core; consecutive pointer
// motions still waiting to be sent collapse into the latest one, while keys
// and buttons keep their order relative to motion.
type forwarder struct {
	mu    sync.Mutex
	queue []ports.InputEvent
	head  int
	wake  chan struct{}
	stats forwardStats
	// The queue is unbounded (no event is ever dropped); long is set
	// while it is past forwardWarn entries, warned once each way.
	log  zerowrap.Logger
	long bool
}

// forwardWarn is the queue length that means core has stalled.
const forwardWarn = 4096

// forwardStats is reset by take.
type forwardStats struct {
	Motions   int           // pointer motions read
	Coalesced int           // motions merged into a later one
	Sent      int           // events delivered to core
	MaxBlock  time.Duration // longest wait for core to accept one event
}

func newForwarder(log zerowrap.Logger) *forwarder {
	return &forwarder{wake: make(chan struct{}, 1), log: log}
}

// push queues ev without blocking.
func (f *forwarder) push(ev ports.InputEvent) {
	f.mu.Lock()
	if m, state, wrapped, ok := queuedMotion(ev); ok {
		f.stats.Motions++
		if n := len(f.queue); n > f.head {
			if prev, prevState, prevWrapped, tail := queuedMotion(f.queue[n-1]); tail && m.Device == prev.Device && wrapped == prevWrapped && state == prevState {
				if m.Time == 0 {
					m.Time = prev.Time
				}
				// Relative deltas add up: games read them, not the position.
				m.DX += prev.DX
				m.DY += prev.DY
				m.UnaccelDX += prev.UnaccelDX
				m.UnaccelDY += prev.UnaccelDY
				if wrapped {
					f.queue[n-1] = ports.SecurityInput{State: state, Event: m}
				} else {
					f.queue[n-1] = m
				}
				f.stats.Coalesced++
				f.mu.Unlock()
				return
			}
		}
	}
	f.queue = append(f.queue, ev)
	if queued := len(f.queue) - f.head; queued > forwardWarn && !f.long {
		f.long = true
		f.log.Warn().Int("queued", queued).Msg("core is not reading input; events queue up")
	}
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// queuedMotion exposes only motion, retaining its exact production epoch.
// Raw and stamped events never coalesce with each other or across transitions.
func queuedMotion(ev ports.InputEvent) (ports.PointerMotion, domain.SecurityState, bool, bool) {
	var state domain.SecurityState
	wrapped := false
	if secure, ok := ev.(ports.SecurityInput); ok {
		state, ev, wrapped = secure.State, secure.Event, true
	}
	m, ok := ev.(ports.PointerMotion)
	return m, state, wrapped, ok
}

func (f *forwarder) pop() (ports.InputEvent, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.head == len(f.queue) {
		return nil, false
	}
	ev := f.queue[f.head]
	f.queue[f.head] = nil
	f.head++
	if f.head == len(f.queue) {
		if cap(f.queue) > forwardWarn {
			f.queue = nil // a burst must not pin its array for the session
		} else {
			f.queue = f.queue[:0]
		}
		f.head = 0
	} else if f.head > 64 && f.head*2 >= len(f.queue) {
		n := copy(f.queue, f.queue[f.head:])
		clear(f.queue[n:])
		f.queue = f.queue[:n]
		f.head = 0
	}
	if queued := len(f.queue) - f.head; f.long && queued < forwardWarn {
		f.long = false
		f.log.Warn().Int("queued", queued).Msg("input queue drained")
	}
	return ev, true
}

// take returns and resets the counters.
func (f *forwarder) take() forwardStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.stats
	f.stats = forwardStats{}
	return s
}

// run delivers queued events to input until ctx ends.
func (f *forwarder) run(ctx context.Context, input chan<- ports.InputEvent) {
	for {
		ev, ok := f.pop()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-f.wake:
				continue
			}
		}
		start := time.Now()
		select {
		case input <- ev:
		case <-ctx.Done():
			return
		}
		d := time.Since(start)
		f.mu.Lock()
		f.stats.Sent++
		f.stats.MaxBlock = max(f.stats.MaxBlock, d)
		f.mu.Unlock()
	}
}
