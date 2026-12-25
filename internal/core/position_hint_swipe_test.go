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
		if !h.Shown() || h.Active != 1 || h.PourDir != 0 || h.PourFrom != 0 {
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
		if !last.Shown() || last.Active != 1 || last.PourDir != 0 || last.PourFrom != 0 {
			t.Fatalf("the white did not land on the second dot: %+v", last)
		}
	})
}

// cascadeBands maps two windows in two bands of one cascade workspace;
// the second band, below, is focused.
func cascadeBands(t *testing.T, animations bool) *swipeRig {
	t.Helper()
	r := startSwipe(t, func(c *domain.Config) {
		c.Focus.PositionHint = true
		c.Layout.Overflow, c.Layout.MaxColumns = "cascade", 1
		c.Animations.On = animations
	})
	r.mapWindow(t, 1)
	r.mapWindow(t, 2)
	return r
}

// A band change in cascade pours the white between the bands' dots of the
// workspace's column, up then down, over several frames: a visible drop,
// not a jump.
func TestPositionHintBandChangePours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := cascadeBands(t, true)
		for _, step := range []struct {
			sym        string
			from, to   uint8
			dir        int8
			wantResult uint8
		}{{"Up", 1, 0, -1, 0}, {"Down", 0, 1, 1, 1}} {
			r.key(t, step.sym, domain.ModAlt)
			pouring, frames := 0, 0
			var last domain.PositionHint
			prev := float32(-1)
			for ; frames < 120; frames++ {
				set, ok := r.clk.flip(t, r.frames, r.scenes, 8*time.Millisecond, wide.Name)
				if !ok {
					break
				}
				last = set[0].PositionHint
				if h := last; h.PourDir != 0 {
					if !h.Across || h.Vertical || h.PourFrom != 0 || h.PourDir != step.dir || h.PourDots != [2]uint8{step.from, step.to} {
						t.Fatalf("%s: the drop does not pour from band %d into band %d: %+v", step.sym, step.from, step.to, h)
					}
					if h.Opacity != 1 {
						t.Fatalf("%s: the white faded while pouring: %+v", step.sym, h)
					}
					if h.Pour < prev {
						t.Fatalf("%s: the pour went back: %v after %v", step.sym, h.Pour, prev)
					}
					prev = h.Pour
					pouring++
				}
			}
			if frames == 120 {
				t.Fatalf("%s: the white never settled", step.sym)
			}
			if pouring < 10 {
				t.Fatalf("%s: the drop shows for %d frames of 8ms", step.sym, pouring)
			}
			if !last.Shown() || last.Across || last.PourDir != 0 || last.ActiveDot != step.wantResult {
				t.Fatalf("%s: the white did not land on band %d: %+v", step.sym, step.wantResult, last)
			}
		}
	})
}

// A band swipe in cascade pours the white under the fingers: it shows as
// soon as they move the bands, and lands on the band they reach.
func TestPositionHintFollowsBandSwipe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := cascadeBands(t, true)
		r.begin()
		h := r.move(t, 0, -30).PositionHint
		if !h.Shown() || !h.Across || h.PourDots != [2]uint8{1, 0} || h.PourDir != -1 || h.Pour <= 0 {
			t.Fatalf("the white does not pour up with the fingers: %+v", h)
		}
		prev := h.Pour
		for range 8 {
			h = r.move(t, 0, -30).PositionHint
			if h.Opacity != 1 {
				t.Fatalf("the white faded while pouring: %+v", h)
			}
			if h.PourDir != 0 && h.Pour < prev {
				t.Fatalf("the pour went back while the fingers went on: %v after %v", h.Pour, prev)
			}
			prev = h.Pour
		}
		r.end(t, false)
		var last domain.PositionHint
		frames := 0
		for ; frames < 120; frames++ {
			set, ok := r.clk.flip(t, r.frames, r.scenes, 8*time.Millisecond, wide.Name)
			if !ok {
				break
			}
			last = set[0].PositionHint
		}
		if frames == 120 {
			t.Fatal("the white never settled")
		}
		if !last.Shown() || last.Across || last.PourDir != 0 || last.ActiveDot != 0 {
			t.Fatalf("the white did not land on the first band: %+v", last)
		}
	})
}

// In scroll the white pours into the next viewport's dot once the view is
// nearer to it, over several frames, back and forth.
func TestPositionHintViewportChangePours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) {
			c.Focus.PositionHint = true
			c.Layout.Overflow, c.Layout.MaxColumns = "scroll", 1
		})
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.advance(time.Second)
		for _, step := range []struct {
			sym  string
			dots [2]uint8
			dir  int8
		}{{"Left", [2]uint8{1, 0}, -1}, {"Right", [2]uint8{0, 1}, 1}} {
			last := r.key(t, step.sym, domain.ModAlt)[0].PositionHint
			pouring, frames := 0, 0
			for ; frames < 120; frames++ {
				set, ok := r.clk.flip(t, r.frames, r.scenes, 8*time.Millisecond, wide.Name)
				if !ok {
					break
				}
				last = set[0].PositionHint
				if h := last; h.PourDir != 0 {
					if !h.Vertical || !h.Across || h.PourFrom != 0 || h.PourDir != step.dir || h.PourDots != step.dots {
						t.Fatalf("%s: the drop does not pour between viewports %v: %+v", step.sym, step.dots, h)
					}
					pouring++
				}
			}
			if frames == 120 {
				t.Fatalf("%s: the white never settled", step.sym)
			}
			if pouring < 25 {
				t.Fatalf("%s: the drop shows for %d frames of 8ms", step.sym, pouring)
			}
			if !last.Shown() || last.Across || last.PourDir != 0 || last.ActiveDot != step.dots[1] {
				t.Fatalf("%s: the white did not land on viewport %d: %+v", step.sym, step.dots[1], last)
			}
		}
	})
}

// A column swipe in scroll shows the hint once the fingers bring the view
// nearer to another viewport.
func TestPositionHintFollowsColumnSwipe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) {
			c.Focus.PositionHint = true
			c.Layout.Overflow, c.Layout.MaxColumns = "scroll", 1
		})
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.begin()
		r.advance(time.Second)
		var h domain.PositionHint
		for range 40 {
			if h = r.move(t, -30, 0).PositionHint; h.Shown() && h.ActiveDot == 0 {
				break
			}
		}
		if !h.Shown() || h.ActiveDot != 0 || h.Counts[0] != 2 {
			t.Fatalf("the hint does not follow the fingers to the first viewport: %+v", h)
		}
	})
}

// With animations off a band change moves the white at once.
func TestPositionHintBandNoPourWithoutAnimations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := cascadeBands(t, false)
		h := r.key(t, "Up", domain.ModAlt)[0].PositionHint
		if !h.Shown() || h.Across || h.PourDir != 0 || h.ActiveDot != 0 {
			t.Fatalf("the white is not on the first band's dot: %+v", h)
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
		if !h.Shown() || h.Active != 1 || h.PourDir != 0 || h.PourFrom != 0 {
			t.Fatalf("the white is not on the second workspace's dot: %+v", h)
		}
	})
}
