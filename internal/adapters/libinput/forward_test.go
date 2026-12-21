package libinput

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/adapters/xkb"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"bnema.dev/zerowrap"
	"github.com/rs/zerolog"
)

// A slow consumer must not block push, and stale motion must collapse into
// the latest position while keys and buttons keep their order.
// In the bubble, a push that blocked would deadlock and fail the test.
func TestForwarderCoalescesMotionWithoutBlocking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newForwarder(zerowrap.Default())
		input := make(chan ports.InputEvent) // unbuffered: core is busy
		for i := range 1000 {
			f.push(ports.PointerMotion{X: float64(i)})
		}
		f.push(ports.PointerButton{Button: 272, Pressed: true})
		f.push(ports.PointerMotion{X: 2000})
		f.push(ports.PointerMotion{X: 2001})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go f.run(ctx, input)
		want := []ports.InputEvent{
			ports.PointerMotion{X: 999},
			ports.PointerButton{Button: 272, Pressed: true},
			ports.PointerMotion{X: 2001},
		}
		for i, w := range want {
			select {
			case got := <-input:
				if got != w {
					t.Fatalf("event %d: got %#v, want %#v", i, got, w)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("event %d not delivered", i)
			}
		}
		synctest.Wait()
		select {
		case got := <-input:
			t.Fatalf("unexpected extra event %#v", got)
		default:
		}
		s := f.take()
		if s.Motions != 1002 || s.Coalesced != 1000 || s.Sent != 3 {
			t.Fatalf("stats %+v", s)
		}
		if s := f.take(); s != (forwardStats{}) {
			t.Fatalf("take did not reset: %+v", s)
		}
	})
}

func TestForwarderStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newForwarder(zerowrap.Default())
		f.push(ports.PointerMotion{X: 1})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { f.run(ctx, make(chan ports.InputEvent)); close(done) }()
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("run did not stop while blocked on send")
		}
	})
}

// Coalesced motions keep the sum of their relative deltas.
func TestForwarderSumsDeltas(t *testing.T) {
	f := newForwarder(zerowrap.Default())
	f.push(ports.PointerMotion{X: 1, DX: 1, DY: 2, UnaccelDX: 3, UnaccelDY: 4})
	f.push(ports.PointerMotion{X: 2, DX: 10, DY: 20, UnaccelDX: 30, UnaccelDY: 40})
	ev, _ := f.pop()
	if want := (ports.PointerMotion{X: 2, DX: 11, DY: 22, UnaccelDX: 33, UnaccelDY: 44}); ev != want {
		t.Fatalf("got %+v, want %+v", ev, want)
	}
}

// 10 000 motions with core stalled are one event with exact delta sums.
func TestForwarderManyMotionsOneEvent(t *testing.T) {
	f := newForwarder(zerowrap.Default())
	for i := range 10000 {
		f.push(ports.PointerMotion{X: float64(i), DX: 0.5, UnaccelDY: 1})
	}
	if len(f.queue) != 1 {
		t.Fatalf("%d queued", len(f.queue))
	}
	ev, _ := f.pop()
	if m := ev.(ports.PointerMotion); m.X != 9999 || m.DX != 5000 || m.UnaccelDY != 10000 {
		t.Fatalf("%+v", m)
	}
}

// Past forwardWarn queued events the forwarder warns once, and once more
// when the queue drains below it; nothing is dropped.
func TestForwarderWarnsOnceEachWay(t *testing.T) {
	var buf lockedBuffer
	f := newForwarder(zerowrap.Logger{Logger: zerolog.New(&buf)})
	for range forwardWarn + 100 {
		f.push(ports.PointerButton{Button: 272})
	}
	if n := strings.Count(buf.String(), "events queue up"); n != 1 {
		t.Fatalf("%d warnings", n)
	}
	for range 200 {
		f.pop()
	}
	if n := strings.Count(buf.String(), "input queue drained"); n != 1 {
		t.Fatalf("%d drained logs", n)
	}
	if left := len(f.queue) - f.head; left != forwardWarn-100 {
		t.Fatalf("dropped: %d left", left)
	}
}

// lockedBuffer is an io.Writer for a logger.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestForwarderSecurityMotionEpochs(t *testing.T) {
	states := []domain.SecurityState{
		{Generation: 1}, {Generation: 2, Protected: true}, {Generation: 3},
		{Generation: 3, Protected: true}, // exact state, not just generation
	}
	f := newForwarder(zerowrap.Default())
	for _, state := range states {
		for i := range 1000 {
			f.push(ports.SecurityInput{State: state, Event: ports.PointerMotion{X: float64(i), DX: 0.5, DY: 2, UnaccelDX: 3, UnaccelDY: 4}})
		}
	}
	// An unwrapped motion must not absorb or be absorbed by wrapped motion.
	f.push(ports.PointerMotion{X: 5})
	f.push(ports.SecurityInput{State: states[len(states)-1], Event: ports.PointerMotion{X: 6}})
	if len(f.queue) != len(states)+2 {
		t.Fatalf("wrong epoch coalescing: %d entries", len(f.queue))
	}
	for _, state := range states {
		ev, ok := f.pop()
		want := ports.SecurityInput{State: state, Event: ports.PointerMotion{X: 999, DX: 500, DY: 2000, UnaccelDX: 3000, UnaccelDY: 4000}}
		if !ok || ev != want {
			t.Fatalf("lost epoch/deltas: got %#v, want %#v", ev, want)
		}
	}
	if ev, _ := f.pop(); ev != (ports.PointerMotion{X: 5}) {
		t.Fatalf("raw motion changed: %#v", ev)
	}
	if ev, _ := f.pop(); ev != (ports.SecurityInput{State: states[len(states)-1], Event: ports.PointerMotion{X: 6}}) {
		t.Fatalf("wrapped tail changed: %#v", ev)
	}
	s := f.take()
	if s.Motions != 4002 || s.Coalesced != 3996 {
		t.Fatalf("stats %+v", s)
	}
}

// A seat change drops the keys and the gesture in progress and reaches core
// in order, after the events already queued and before the next ones.
func TestApplySeatPushesSeatChangedInOrder(t *testing.T) {
	km, err := xkb.New(xkb.RMLVO{Layout: "us"})
	if err != nil {
		t.Skip(err)
	}
	opts := &Options{Keymap: km, Log: zerowrap.Default()}
	defer opts.Keymap.Close()
	in := &inputState{}
	in.gestures.begin(7, domain.GestureSwipe, 4, 0)
	fwd := newForwarder(zerowrap.Default())
	fwd.push(ports.PointerButton{Button: 272, Pressed: true})

	sc := newMockseatControl(t)
	var order []string
	sc.EXPECT().Suspend(uintptr(5)).Run(func(uintptr) { order = append(order, "suspend") }).Once()
	sc.EXPECT().Resume(uintptr(5)).Run(func(uintptr) { order = append(order, "resume") }).Once()
	applySeat(false, sc, 5, opts, in, fwd)
	applySeat(true, sc, 5, opts, in, fwd)
	fwd.push(ports.PointerButton{Button: 272})

	want := []ports.InputEvent{
		ports.PointerButton{Button: 272, Pressed: true},
		ports.SwipeEnd{Cancelled: true},
		ports.SeatChanged{Active: false},
		ports.SeatChanged{Active: true},
		ports.PointerButton{Button: 272},
	}
	for i, w := range want {
		got, ok := fwd.pop()
		if !ok || got != w {
			t.Fatalf("event %d: got %#v, want %#v", i, got, w)
		}
	}
	if _, ok := fwd.pop(); ok {
		t.Fatal("extra event queued")
	}
	if in.gestures.owner != 0 {
		t.Fatal("gesture still owned after the seat went inactive")
	}
	if len(order) != 2 || order[0] != "suspend" || order[1] != "resume" {
		t.Fatalf("seat control order %v", order)
	}
}

func TestForwarderSteadyStateAllocations(t *testing.T) {
	f := newForwarder(zerowrap.Default())
	var ev ports.InputEvent = ports.PointerMotion{DX: 1, DY: 2}
	// Warm the backing array once.
	f.push(ev)
	_, _ = f.pop()
	allocs := testing.AllocsPerRun(200, func() {
		f.push(ev)
		if _, ok := f.pop(); !ok {
			t.Fatal("missing event")
		}
	})
	if allocs != 0 {
		t.Fatalf("steady-state push/pop allocated %.2f times/op, want 0", allocs)
	}
}
