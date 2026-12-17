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
	// userInputRig is one Core under a test clock; advance moves that clock.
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
		want int
	}{
		{"native", func(t *testing.T, r userInputRig) { input(t, r, ev) }, 1},
		{"burst", func(t *testing.T, r userInputRig) {
			input(t, r, ev)
			r.advance(ports.ActivityInterval - time.Millisecond)
			input(t, r, ev) // Within the interval: coalesced.
			r.advance(time.Millisecond)
			input(t, r, ev)
		}, 2},
		{"virtual pointer", func(t *testing.T, r userInputRig) {
			if err := r.c.virtualPointer(t.Context(), ports.VirtualPointerInput{Event: ev}); err != nil {
				t.Fatal(err)
			}
		}, 1},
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
		}, 0},
		{"locked", func(t *testing.T, r userInputRig) {
			r.c.security.Protected = true
			input(t, r, ev)
		}, 0},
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
		}, 0},
		{"stale security epoch", func(t *testing.T, r userInputRig) {
			input(t, r, ports.SecurityInput{State: domain.SecurityState{Generation: 1}, Event: ev})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1, 0)
			clock := portsmocks.NewMockClock(t)
			clock.EXPECT().Now().RunAndReturn(func() time.Time { return now })
			signals := make(chan struct{}, 4)
			var cfg domain.Config
			cfg.Layout.MaxColumns = 2
			cfg.Keyboard.CmdKey = "super"
			c, err := New(cfg, Channels{UserInput: signals, Scenes: make(chan []domain.Scene, 1)}, testOptions(t, Options{Clock: clock}))
			if err != nil {
				t.Fatal(err)
			}
			tc.run(t, userInputRig{c: c, advance: func(d time.Duration) { now = now.Add(d) }})
			if got := len(signals); got != tc.want {
				t.Fatalf("got %d signals, want %d", got, tc.want)
			}
		})
	}
}

func TestUserInputSignalAllocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		ch   chan struct{}
	}{
		{"without channel", nil},
		{"with channel", make(chan struct{}, 1)},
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

func TestVirtualKeyInputSignal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		locked bool
		want   int
	}{
		{"unlocked", false, 1},
		{"locked", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				security := portsmocks.NewMockSessionSecurity(t)
				security.EXPECT().Snapshot().Return(domain.SecurityState{Protected: tc.locked})
				client := make(chan ports.ClientEvent, 1)
				signals := make(chan struct{}, 1)
				var cfg domain.Config
				cfg.Layout.MaxColumns = 2
				cfg.Keyboard.CmdKey = "super"
				c, err := New(cfg, Channels{Client: client, UserInput: signals, Scenes: make(chan []domain.Scene, 1)}, testOptions(t, Options{Security: security}))
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- c.Run(t.Context()) }()
				client <- ports.VirtualKeyInput{}
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("Core stopped before test completed: %v", err)
				default:
				}
				if got := len(signals); got != tc.want {
					t.Fatalf("got %d signals, want %d", got, tc.want)
				}
				if !c.activity.IsZero() {
					t.Fatal("virtual key input changed idle activity")
				}
			})
		})
	}
}
