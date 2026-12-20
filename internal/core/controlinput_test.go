package core

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

func TestUserInputSignal(t *testing.T) {
	ev := ports.PointerAxis{Source: domain.AxisFinger}
	// userInputRig holds one Core in the synctest bubble.
	type userInputRig struct {
		c       *Core
		advance func(time.Duration)
	}
	input := func(t *testing.T, r userInputRig, ev ports.InputEvent) {
		t.Helper()
		if err := r.c.inputEvent(t.Context(), ev, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, r userInputRig)
		want []bool
	}{
		{"native", func(t *testing.T, r userInputRig) { input(t, r, ev) }, []bool{false}},
		{"burst", func(t *testing.T, r userInputRig) {
			input(t, r, ev)
			r.advance(ports.ActivityInterval - time.Millisecond)
			input(t, r, ev) // Within the interval: coalesced.
			r.advance(time.Millisecond)
			input(t, r, ev)
		}, []bool{false, false}},
		{"virtual pointer burst and native", func(t *testing.T, r userInputRig) {
			for range 3 {
				if err := r.c.virtualPointer(t.Context(), ports.VirtualPointerInput{Event: ev}); err != nil {
					t.Fatal(err)
				}
			}
			r.advance(time.Millisecond)
			input(t, r, ev)
			r.advance(ports.ActivityInterval - time.Millisecond)
			if err := r.c.virtualPointer(t.Context(), ports.VirtualPointerInput{Event: ev}); err != nil {
				t.Fatal(err)
			}
			input(t, r, ev) // The physical source is still within its own interval.
		}, []bool{true, false, true}},
		{"control inject", func(t *testing.T, r userInputRig) {
			reply := make(chan ports.ControlReply, 1)
			if err := r.c.controlInject(t.Context(), ports.ControlInject{Caps: domain.CapInput, Events: []ports.InputEvent{ev}, Reply: reply}); err != nil {
				t.Fatal(err)
			}
			select {
			case rep := <-reply:
				if rep.Err != "" {
					t.Fatalf("injection refused: %s", rep.Err)
				}
			default:
				t.Fatal("injection did not reply")
			}
		}, nil},
		{"locked", func(t *testing.T, r userInputRig) {
			r.c.security.Protected = true
			input(t, r, ev)
		}, nil},
		{"device hotplug and seat change", func(t *testing.T, r userInputRig) {
			for _, lifecycle := range []ports.InputEvent{
				ports.InputDeviceAdded{ID: 7, Name: "mouse"},
				ports.InputDeviceRemoved{ID: 7},
				ports.SeatChanged{Active: true},
				ports.SecurityInput{Event: ports.InputDeviceAdded{ID: 8, Name: "keyboard"}},
			} {
				input(t, r, lifecycle)
				r.advance(ports.ActivityInterval) // Never rate limited out.
			}
		}, nil},
		{"stale security epoch", func(t *testing.T, r userInputRig) {
			input(t, r, ports.SecurityInput{State: domain.SecurityState{Generation: 1}, Event: ev})
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				signals := make(chan domain.UserInput, 4)
				var cfg domain.Config
				cfg.Layout.MaxColumns = 2
				cfg.Keyboard.CmdKey = "super"
				c, err := New(cfg, Channels{UserInput: signals, Scenes: make(chan []domain.Scene, 1)}, testOptions(t, Options{}))
				if err != nil {
					t.Fatal(err)
				}
				tc.run(t, userInputRig{c: c, advance: func(d time.Duration) { time.Sleep(d) }})
				if got := len(signals); got != len(tc.want) {
					t.Fatalf("got %d signals, want %d", got, len(tc.want))
				}
				for _, want := range tc.want {
					if got := <-signals; got.Virtual != want {
						t.Fatalf("virtual = %t, want %t", got.Virtual, want)
					}
				}
			})
		})
	}
}

func TestUserInputSignalAllocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		ch   chan domain.UserInput
	}{
		{"without channel", nil},
		{"with channel", make(chan domain.UserInput, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Core{ch: Channels{UserInput: tc.ch}, opts: Options{Clock: testSystemClock()}}
			var ev ports.InputEvent = ports.PointerAxis{Source: domain.AxisFinger}
			ctx := t.Context()
			allocs := testing.AllocsPerRun(1000, func() {
				// Exercise the actual send, not just the rate limiter.
				c.lastUserInput = time.Time{}
				if err := c.inputEvent(ctx, ev, true); err != nil {
					t.Fatal(err)
				}
				if tc.ch != nil {
					select {
					case <-tc.ch:
					default:
						t.Fatal("missing signal")
					}
				}
			})
			if allocs != 0 {
				t.Fatalf("got %g allocations per input event, want 0", allocs)
			}
		})
	}
}

func TestWaylandKeyAndTextInputSignals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		locked bool
		event  ports.ClientEvent
		want   *domain.UserInput
	}{
		{"virtual key", false, ports.VirtualKeyInput{}, &domain.UserInput{Virtual: true}},
		{"input method commit", false, ports.InputMethodCommit{}, &domain.UserInput{}},
		{"locked virtual key", true, ports.VirtualKeyInput{}, nil},
		{"locked input method commit", true, ports.InputMethodCommit{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				security := portsmocks.NewMockSessionSecurity(t)
				security.EXPECT().Snapshot().Return(domain.SecurityState{Protected: tc.locked})
				client := make(chan ports.ClientEvent, 1)
				signals := make(chan domain.UserInput, 1)
				var cfg domain.Config
				cfg.Layout.MaxColumns = 2
				cfg.Keyboard.CmdKey = "super"
				c, err := New(cfg, Channels{Client: client, UserInput: signals, Scenes: make(chan []domain.Scene, 1)}, testOptions(t, Options{Security: security}))
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- c.Run(t.Context()) }()
				client <- tc.event
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("Core stopped before test completed: %v", err)
				default:
				}
				select {
				case got := <-signals:
					if tc.want == nil || got != *tc.want {
						t.Fatalf("signal = %+v, want %+v", got, tc.want)
					}
				default:
					if tc.want != nil {
						t.Fatalf("missing signal %+v", tc.want)
					}
				}
				if !c.activity.IsZero() {
					t.Fatal("Wayland key or committed text changed idle activity")
				}
			})
		})
	}
}
