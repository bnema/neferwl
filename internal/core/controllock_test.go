package core_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

// lockRig is a core with one output and one window, behind a mocked gate that
// the test can lock.
type lockRig struct {
	epoch   *atomic.Value
	control chan ports.ControlRequest
	output  chan ports.OutputEvent
	client  chan ports.ClientEvent
	spawn   chan domain.SpawnRequest
	reply   chan ports.ControlReply
	runtime chan ports.OutputRuntimeRequest
	// events and state are set by newLockRigOpts.
	events chan domain.StateEvent
	state  chan domain.State
}

// lockRigOpts selects the state channels a lockRig sets and whether it maps
// the output and window itself.
type lockRigOpts struct {
	events, state, bare bool
}

func (r *lockRig) lock() { r.epoch.Store(domain.SecurityState{Generation: 1, Protected: true}) }

// nudge makes the owner loop pass once more, as any event of a real lock does.
func (r *lockRig) nudge() {
	r.output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "nudge", Width: 10, Height: 10}}
	synctest.Wait()
}

func newLockRig(t *testing.T, kind domain.SessionKind) *lockRig {
	t.Helper()
	return newLockRigOpts(t, kind, lockRigOpts{})
}

func newLockRigOpts(t *testing.T, kind domain.SessionKind, o lockRigOpts) *lockRig {
	t.Helper()
	r := &lockRig{
		epoch:   new(atomic.Value),
		control: make(chan ports.ControlRequest),
		output:  make(chan ports.OutputEvent),
		client:  make(chan ports.ClientEvent),
		spawn:   make(chan domain.SpawnRequest, 4),
		reply:   make(chan ports.ControlReply, 1),
		runtime: make(chan ports.OutputRuntimeRequest, 1),
	}
	r.epoch.Store(domain.SecurityState{})
	if o.events {
		r.events = make(chan domain.StateEvent, 1)
	}
	if o.state {
		r.state = make(chan domain.State, 1)
	}
	gate := portsmocks.NewMockSessionSecurity(t)
	gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState { return r.epoch.Load().(domain.SecurityState) })
	c, err := core.New(scrollDefaults(), core.Channels{
		Control: r.control, Output: r.output, Client: r.client, Spawn: r.spawn, RuntimeOutputs: r.runtime,
		Commands: make(chan ports.ClientCommand, 128), Scenes: make(chan []domain.Scene, 1),
		Events: r.events, State: r.state,
	}, testOptions(t, core.Options{Security: gate, SessionKind: kind}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, core.ErrQuit) {
			t.Error(err)
		}
	})
	if o.bare {
		return r
	}
	r.output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "A", Width: 100, Height: 80}}
	r.client <- ports.WindowMapped{ID: 1, Title: "private-title"}
	synctest.Wait()
	return r
}

func (r *lockRig) ask(req ports.ControlRequest) ports.ControlReply {
	r.control <- req
	synctest.Wait()
	select {
	case got := <-r.reply:
		return got
	default:
		return ports.ControlReply{Err: "no reply"}
	}
}

func TestControlQueryLockedByKind(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind domain.SessionKind
		lock bool
		want string
	}{
		{"desktop unlocked", domain.KindDesktop, false, ""},
		{"desktop locked", domain.KindDesktop, true, ports.ControlErrLocked},
		{"ephemeral locked", domain.KindEphemeral, true, ""},
		{"persistent locked", domain.KindPersistent, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newLockRig(t, tc.kind)
				if tc.lock {
					r.lock()
				}
				got := r.ask(ports.ControlQuery{What: "state", Caps: domain.CapRead, Reply: r.reply})
				if got.Err != tc.want {
					t.Fatalf("err = %q, want %q", got.Err, tc.want)
				}
				if tc.want == "" && len(got.State.Windows) != 1 {
					t.Fatalf("state = %+v", got.State)
				}
				if tc.want != "" && len(got.State.Windows) != 0 {
					t.Fatalf("a refused query leaks state: %+v", got.State)
				}
				// A locked desktop still checks the cap first.
				if tc.lock && r.ask(ports.ControlQuery{What: "state", Reply: r.reply}).Err != ports.ControlErrForbidden {
					t.Fatal("caps are checked before the lock")
				}
				if tc.lock {
					r.epoch.Store(domain.SecurityState{Generation: 2}) // unlocked again
					if got := r.ask(ports.ControlQuery{What: "state", Caps: domain.CapRead, Reply: r.reply}); got.Err != "" {
						t.Fatalf("after unlock: %q", got.Err)
					}
				}
			})
		})
	}
}

func TestControlWaitEndsLockedOnDesktop(t *testing.T) {
	for _, tc := range []struct {
		kind domain.SessionKind
		want string
	}{
		{domain.KindDesktop, ports.ControlErrLocked},
		{domain.KindEphemeral, ""}, // unchanged: the wait ends as it always did
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newLockRig(t, tc.kind)
				// The mapped window has an unanswered configure: settled is not reached.
				if got := r.ask(ports.ControlDo{Action: "none", Wait: domain.WaitSettled, Timeout: time.Hour, Caps: domain.CapAct, Reply: r.reply}); got.Err != "no reply" {
					t.Fatalf("early reply: %+v", got)
				}
				r.lock()
				r.nudge()
				select {
				case got := <-r.reply:
					if tc.want == "" {
						if got.Err == ports.ControlErrLocked {
							t.Fatalf("headless wait ended locked: %+v", got)
						}
						return
					}
					if got.Err != tc.want || len(got.State.Windows) != 0 || len(got.Shots) != 0 {
						t.Fatalf("reply = %+v", got)
					}
				default:
					if tc.want != "" {
						t.Fatal("pending wait survived the lock")
					}
				}
			})
		})
	}
}

func TestControlDoAdminActions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLockRig(t, domain.KindDesktop)
		do := func(action string, caps domain.Caps) ports.ControlReply {
			return r.ask(ports.ControlDo{Action: action, Caps: caps, Wait: domain.WaitCommitted, Reply: r.reply})
		}
		spawned := func() bool {
			select {
			case <-r.spawn:
				return true
			default:
				return false
			}
		}
		for _, action := range []string{"spawn x", "stash x", "spawn-terminal", "focus-mark a x", "toggle-floating; spawn x", "quit"} {
			if got := do(action, domain.CapAct); got.Err != ports.ControlErrForbidden {
				t.Errorf("%q with act = %q, want forbidden", action, got.Err)
			}
			if spawned() {
				t.Errorf("%q ran without admin", action)
			}
		}
		// Admin alone is not enough: the chain also needs act.
		if got := do("toggle-floating; spawn x", domain.CapAdmin); got.Err != ports.ControlErrForbidden {
			t.Errorf("chain with admin only = %q", got.Err)
		}
		if got := do("spawn x", domain.CapAct|domain.CapAdmin); got.Err != "" || !spawned() {
			t.Errorf("spawn with admin: %+v", got)
		}
		if got := do("toggle-floating; spawn y", domain.CapAct|domain.CapAdmin); got.Err != "" || !spawned() {
			t.Errorf("chain with both: %+v", got)
		}
		// No admin needed for the non-running form or a plain action.
		for _, action := range []string{"focus-mark a", "toggle-floating"} {
			if got := do(action, domain.CapAct); got.Err == ports.ControlErrForbidden {
				t.Errorf("%q with act = forbidden", action)
			}
		}
	})
}

func TestControlQuitAndOutputWaitLockedByKind(t *testing.T) {
	for _, tc := range []struct {
		kind domain.SessionKind
		want string
	}{
		{domain.KindDesktop, ports.ControlErrLocked},
		{domain.KindEphemeral, ""},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newLockRig(t, tc.kind)
				// An output wait pending when the lock lands.
				if got := r.ask(ports.ControlOutput{Name: "X", Caps: domain.CapAdmin, Reply: r.reply}); got.Err != "no reply" {
					t.Fatalf("early reply: %+v", got)
				}
				r.lock()
				r.nudge()
				select {
				case got := <-r.reply:
					if got.Err != tc.want || tc.want != "" && len(got.State.Outputs) != 0 {
						t.Fatalf("output wait = %+v, want %q", got, tc.want)
					}
				default:
					if tc.want != "" {
						t.Fatal("output wait survived the lock")
					}
				}
				got := r.ask(ports.ControlDo{Action: "quit", Caps: domain.CapAct | domain.CapAdmin, Reply: r.reply})
				if got.Err != tc.want {
					t.Fatalf("quit = %+v, want %q", got, tc.want)
				}
				if tc.want != "" && (len(got.State.Windows) != 0 || len(got.State.Outputs) != 0) {
					t.Fatalf("locked quit carries state: %+v", got)
				}
			})
		})
	}
}
