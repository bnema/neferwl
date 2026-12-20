package core_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

func TestCascadeSwipeAxes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) { c.Layout.Overflow = "cascade"; c.Layout.MaxColumns = 3 })
		for i := 1; i <= 7; i++ {
			r.mapWindow(t, domain.WindowID(i))
		}
		r.begin()
		s := r.move(t, 0, -400)
		band, ok := rectOf(s, 7)
		if !ok || band.X != 0 || band.Y <= 0 {
			t.Fatalf("band swipe must move vertically: %v, shown=%v", band, ok)
		}
		r.end(t, false)
		r.settleAll(t, r.outs...)
		r.begin()
		s = r.move(t, 400, 0)
		workspace, ok := rectOf(s, 7)
		if !ok || workspace.X >= 0 || workspace.Y != 0 {
			t.Fatalf("workspace swipe must move horizontally: %v, shown=%v", workspace, ok)
		}
		r.end(t, true)
		r.settleAll(t, r.outs...)

	})
}

// A fullscreen band does not trap band swipes: the swipe steps to the band
// below, as focus-window-down does, holding the window fullscreen off
// screen, and back to it, covering again.
func TestCascadeSwipeLeavesFullscreenBand(t *testing.T) {
	for _, anim := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			r := startSwipe(t, func(c *domain.Config) {
				c.Layout.Overflow = "cascade"
				c.Layout.MaxColumns = 3
				c.Animations.On = anim
			})
			st := watchState(r.multiRig)
			coverOf := func() domain.WindowID {
				t.Helper()
				for _, ws := range st.get().Workspaces {
					if ws.Visible {
						return ws.Cover
					}
				}
				t.Fatal("no visible workspace")
				return 0
			}
			for i := 1; i <= 4; i++ {
				r.mapWindow(t, domain.WindowID(i))
			}
			// Window 4 opened alone in the band below; focus the first band
			// and make its window fullscreen in a band of its own.
			r.key(t, "Up", domain.ModAlt)
			r.settleAll(t, r.outs...)
			r.key(t, "f", domain.ModAlt|domain.ModShift)
			r.settleAll(t, r.outs...)
			cover := r.focused(t)
			if got := coverOf(); got != cover {
				t.Fatalf("anim=%v: setup: cover %d, want %d", anim, got, cover)
			}

			swipe := func(dy float64) domain.Scene {
				r.begin()
				for range 10 {
					r.at += 8 * time.Millisecond
					r.input <- ports.SwipeUpdate{DY: dy, Time: r.at}
				}
				s := r.end(t, false)
				if sc, ok := r.settleAll(t, r.outs...); ok {
					s = sc[0]
				}
				return s
			}
			s := swipe(40)
			if p, ok := rectOf(s, 4); !ok || p.Y != 0 {
				t.Fatalf("anim=%v: swipe stayed on the fullscreen band: window 4 at %v shown=%v", anim, p, ok)
			}
			if w := windowOf(t, s, cover); !w.Fullscreen {
				t.Fatalf("anim=%v: window %d left fullscreen: %+v", anim, cover, w)
			}
			if p, ok := rectOf(s, cover); ok && p.Y == 0 {
				t.Fatalf("anim=%v: fullscreen window %d still covers the band below: %v", anim, cover, p)
			}
			if got := coverOf(); got != 0 {
				t.Fatalf("anim=%v: window %d still covers after the swipe down", anim, got)
			}
			if got := r.focused(t); got != 4 {
				t.Fatalf("anim=%v: focus %d after the swipe down, want 4", anim, got)
			}
			s = swipe(-40)
			if p, ok := rectOf(s, cover); !ok || p.Y != 0 {
				t.Fatalf("anim=%v: swipe back did not show the fullscreen window %d: %v shown=%v", anim, cover, p, ok)
			}
			if got := coverOf(); got != cover {
				t.Fatalf("anim=%v: cover %d after the swipe back, want %d", anim, got, cover)
			}
			if got := r.focused(t); got != cover {
				t.Fatalf("anim=%v: focus %d after the swipe back, want %d", anim, got, cover)
			}
		})
	}
}

func TestCascadeDiscreteSwipeRevealsBand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) {
			c.Layout.Overflow = "cascade"
			c.Layout.MaxColumns = 3
			c.Animations.On = false
		})
		for i := 1; i <= 4; i++ {
			r.mapWindow(t, domain.WindowID(i))
		}
		r.begin()
		for range 10 {
			r.at += 8 * time.Millisecond
			r.input <- ports.SwipeUpdate{DY: -40, Time: r.at}
		}
		s := r.end(t, false)
		p, ok := rectOf(s, 1)
		if !ok || p.Y != 0 {
			t.Fatalf("band not revealed: %v shown=%v", p, ok)
		}

	})
}
