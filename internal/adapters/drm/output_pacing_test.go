package drm

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestArmPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var timers [4]*time.Timer
		for i := range timers {
			timers[i] = time.NewTimer(time.Hour)
			timers[i].Stop()
			defer timers[i].Stop()
		}
		now := time.Now()
		o := Output{
			vrrOn: true, composedSince: now.Add(5*time.Millisecond - vrrHold),
			cursorHeld: true, lastFrame: now.Add(10*time.Millisecond - cursorMinInterval),
			stateAt: now.Add(15 * time.Millisecond), flipGapUntil: now.Add(20 * time.Millisecond),
		}
		arm := func(enabled, dirty bool) [4]<-chan time.Time {
			vrr, cursor, state, gap := o.armPacing(enabled, dirty, timers[0], timers[1], timers[2], timers[3])
			return [4]<-chan time.Time{vrr, cursor, state, gap}
		}
		check := func(name string, got [4]<-chan time.Time, want [4]bool) {
			t.Helper()
			for i, armed := range want {
				var ch <-chan time.Time
				if armed {
					ch = timers[i].C
				}
				if got[i] != ch {
					t.Errorf("%s: timer %d channel = %v, want %v", name, i, got[i], ch)
				}
			}
		}
		all := [4]bool{true, true, true, true}
		check("initial", arm(true, true), all)
		check("disabled", arm(false, true), [4]bool{})
		o.frame.pending = true
		check("pending", arm(true, true), [4]bool{})
		o.frame.pending = false
		o.protected = true
		check("protected", arm(true, true), [4]bool{true, false, false, true})
		o.protected = false
		o.off = true
		check("off and clean", arm(true, false), [4]bool{true, true, false, false})
		o.off = false

		// Rearming after time has passed must not slide any deadline.
		time.Sleep(time.Millisecond)
		due := arm(true, true)
		check("rearmed", due, all)
		for i, delay := range [...]time.Duration{5, 10, 15, 20} {
			select {
			case got := <-due[i]:
				if want := now.Add(delay * time.Millisecond); !got.Equal(want) {
					t.Errorf("timer %d fired at %v, want %v", i, got, want)
				}
			case <-time.After(25 * time.Millisecond):
				t.Fatalf("timer %d did not fire", i)
			}
		}
	})
}
