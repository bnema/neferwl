package core_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// next takes the pending event, if any.
func (r *lockRig) next() (domain.StateEvent, bool) {
	select {
	case ev := <-r.events:
		return ev, true
	default:
		return domain.StateEvent{}, false
	}
}

func (r *lockRig) mustNext(t *testing.T) domain.StateEvent {
	t.Helper()
	ev, ok := r.next()
	if !ok {
		t.Fatal("no event")
	}
	return ev
}

func hasWindow(st domain.State, id domain.WindowID) bool {
	for _, w := range st.Windows {
		if w.ID == id {
			return true
		}
	}
	return false
}

func TestStateEventsRevisions(t *testing.T) {
	for _, kind := range []domain.SessionKind{domain.KindDesktop, domain.KindEphemeral} {
		t.Run(kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newLockRigOpts(t, kind, lockRigOpts{events: true, bare: true})
				synctest.Wait()
				ev := r.mustNext(t)
				if ev.Rev != 1 || !ev.Reset || ev.Locked {
					t.Fatalf("first event %+v", ev)
				}
				first := ev.Rev
				r.output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "A", Width: 100, Height: 80}}
				synctest.Wait()
				ev = r.mustNext(t)
				if ev.Rev <= first || ev.Reset || ev.State.Output != "A" {
					t.Fatalf("output event %+v after rev %d", ev, first)
				}
				first = ev.Rev
				r.client <- ports.WindowMapped{ID: 1}
				synctest.Wait()
				ev = r.mustNext(t)
				if ev.Rev <= first || ev.Reset || !hasWindow(ev.State, 1) {
					t.Fatalf("map event %+v after rev %d", ev, first)
				}
				// Unchanged: no event.
				r.client <- ports.WindowMapped{ID: 1}
				synctest.Wait()
				if ev, ok := r.next(); ok {
					t.Fatalf("unchanged state sent: %+v", ev)
				}
			})
		})
	}
}

func TestStateEventsDesktopLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLockRigOpts(t, domain.KindDesktop, lockRigOpts{events: true, state: true})
		pre := r.mustNext(t)
		<-r.state
		r.lock()
		r.nudge()
		ev := r.mustNext(t)
		if !ev.Locked || ev.Rev != 0 || ev.Reset || ev.State.Outputs != nil || ev.State.Windows != nil {
			t.Fatalf("lock event %+v", ev)
		}
		// The nudge output changed the state under lock: the state file
		// follows (GO-013), the events do not.
		if len(r.state) != 1 {
			t.Fatal("state file not updated under lock")
		}
		<-r.state
		r.client <- ports.WindowMapped{ID: 2}
		synctest.Wait()
		if ev, ok := r.next(); ok {
			t.Fatalf("event under lock: %+v", ev)
		}
		if len(r.state) != 1 {
			t.Fatal("state file not updated under lock")
		}
		r.epoch.Store(domain.SecurityState{Generation: 2})
		r.nudge()
		ev = r.mustNext(t)
		if !ev.Reset || ev.Locked || ev.Rev != pre.Rev+1 || !hasWindow(ev.State, 2) {
			t.Fatalf("unlock event %+v, pre-lock rev %d", ev, pre.Rev)
		}
	})
}

func TestStateEventsHeadlessLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLockRigOpts(t, domain.KindEphemeral, lockRigOpts{events: true})
		pre := r.mustNext(t)
		r.lock()
		r.nudge()
		ev := r.mustNext(t)
		if ev.Locked || ev.Rev != pre.Rev+1 || ev.Reset {
			t.Fatalf("event under headless lock %+v", ev)
		}
		r.client <- ports.WindowMapped{ID: 2}
		synctest.Wait()
		ev = r.mustNext(t)
		if ev.Locked || ev.Rev != pre.Rev+2 || !hasWindow(ev.State, 2) {
			t.Fatalf("event under headless lock %+v", ev)
		}
	})
}

// A reply's Rev is the Rev of the event carrying the same state.
func TestControlRepliesCarryRev(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLockRigOpts(t, domain.KindEphemeral, lockRigOpts{events: true})
		ev := r.mustNext(t)
		check := func(name string, got ports.ControlReply) {
			t.Helper()
			if got.Rev == 0 || got.Rev != ev.Rev || !hasWindow(got.State, 1) || len(got.State.Windows) != len(ev.State.Windows) || got.State.Output != ev.State.Output {
				t.Fatalf("%s: reply rev %d, event rev %d", name, got.Rev, ev.Rev)
			}
		}
		check("query", r.ask(ports.ControlQuery{What: "state", Caps: domain.CapRead, Reply: r.reply}))
		check("committed", r.ask(ports.ControlDo{Action: "none", Caps: domain.CapAct, Wait: domain.WaitCommitted, Reply: r.reply}))
		// A wait that ends on its timeout carries the state through waitPass.
		r.control <- ports.ControlDo{Action: "none", Caps: domain.CapAct, Wait: domain.WaitSettled, Timeout: time.Second, Reply: r.reply}
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		got := <-r.reply
		check("wait", got)
		if extra, ok := r.next(); ok {
			t.Fatalf("replies published %+v", extra)
		}
		// A refusal carries no state and no Rev.
		if got := r.ask(ports.ControlQuery{What: "state", Reply: r.reply}); got.Err != ports.ControlErrForbidden || got.Rev != 0 {
			t.Fatalf("forbidden reply %+v", got)
		}
	})
}
