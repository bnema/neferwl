package core_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
)

// The white pours with a workspace swipe: the fingers move the drop from
// the first dot into the second, and the landing fills the second dot.
// It never fades while it moves.
func TestPositionHintFollowsWorkspaceSwipe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) { c.Focus.PositionHint = true })
		r.workspaces(t)
		r.begin()
		h := r.move(t, 0, 30).PositionHint
		if !h.Shown() || h.PourFrom != 0 || h.PourDir != 1 || h.Pour <= 0 {
			t.Fatalf("the white does not pour with the fingers: %+v", h)
		}
		prev := h.Pour
		for range 8 {
			h = r.move(t, 0, 30).PositionHint
			if h.Opacity != 1 {
				t.Fatalf("the white faded while pouring: %+v", h)
			}
			if h.PourDir != 0 && h.Pour < prev {
				t.Fatalf("the pour went back while the fingers went on: %v after %v", h.Pour, prev)
			}
			prev = h.Pour
		}
		r.end(t, false)
		var s domain.Scene
		frames := 0
		for ; frames < 60; frames++ {
			set, ok := r.clk.flip(t, r.frames, r.scenes, 8*time.Millisecond, wide.Name)
			if !ok {
				break
			}
			s = set[0]
			if s.PositionHint.Opacity != 1 {
				t.Fatalf("the white faded while landing: %+v", s.PositionHint)
			}
		}
		if frames == 60 {
			t.Fatal("the white never settled")
		}
		h = s.PositionHint
		if !h.Shown() || h.ActiveRow != 1 || h.PourDir != 0 || h.PourFrom != 0 {
			t.Fatalf("the white did not land on the second dot: %+v", h)
		}
	})
}

// A keyboard switch pours the white over several frames: a visible drop,
// not a jump.
func TestPositionHintKeySwitchPours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) { c.Focus.PositionHint = true })
		r.workspaces(t)
		r.key(t, "Next", domain.ModAlt)
		pouring, frames := 0, 0
		var last domain.PositionHint
		for ; frames < 120; frames++ {
			set, ok := r.clk.flip(t, r.frames, r.scenes, 8*time.Millisecond, wide.Name)
			if !ok {
				break
			}
			last = set[0].PositionHint
			if h := last; h.PourDir != 0 {
				if h.Opacity != 1 {
					t.Fatalf("the white faded while pouring: %+v", h)
				}
				pouring++
			}
		}
		if frames == 120 {
			t.Fatal("the white never settled")
		}
		// At least 200ms of drop at the default speed.
		if pouring < 25 {
			t.Fatalf("the drop shows for %d frames of 8ms", pouring)
		}
		if !last.Shown() || last.ActiveRow != 1 || last.PourDir != 0 || last.PourFrom != 0 {
			t.Fatalf("the white did not land on the second dot: %+v", last)
		}
	})
}

// With animations off a workspace switch moves the white at once.
func TestPositionHintNoPourWithoutAnimations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) {
			c.Focus.PositionHint = true
			c.Animations.On = false
		})
		r.workspaces(t)
		s := r.key(t, "Next", domain.ModAlt)[0]
		h := s.PositionHint
		if !h.Shown() || h.ActiveRow != 1 || h.PourDir != 0 || h.PourFrom != 0 {
			t.Fatalf("the white is not on the second workspace's dot: %+v", h)
		}
	})
}
