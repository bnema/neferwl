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
	for _, name := range []string{"native", "burst", "virtual pointer", "control inject", "locked"} {
		t.Run(name, func(t *testing.T) {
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
			ev := ports.PointerAxis{Source: domain.AxisFinger}
			native := func() {
				t.Helper()
				if err := c.inputEvent(t.Context(), ev, true); err != nil {
					t.Fatal(err)
				}
			}
			count := func(want int) {
				t.Helper()
				if got := len(signals); got != want {
					t.Fatalf("got %d signals, want %d", got, want)
				}
			}
			switch name {
			case "native":
				native()
				count(1)
			case "burst":
				native()
				now = now.Add(ports.ActivityInterval - time.Millisecond)
				native()
				count(1)
				now = now.Add(time.Millisecond)
				native()
				count(2)
			case "virtual pointer":
				if err := c.virtualPointer(t.Context(), ports.VirtualPointerInput{Event: ev}); err != nil {
					t.Fatal(err)
				}
				count(1)
			case "control inject":
				reply := make(chan ports.ControlReply, 1)
				if err := c.controlInject(t.Context(), ports.ControlInject{Caps: domain.CapInput, Events: []ports.InputEvent{ev}, Reply: reply}); err != nil {
					t.Fatal(err)
				}
				select {
				case r := <-reply:
					if r.Err != "" {
						t.Fatalf("injection refused: %s", r.Err)
					}
				default:
					t.Fatal("injection did not reply")
				}
				count(0)
			case "locked":
				c.security.Protected = true
				native()
				count(0)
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
