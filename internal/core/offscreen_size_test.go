package core_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// sizeLog is the client size each window was last configured to.
type sizeLog struct {
	r     *swipeRig
	sizes map[domain.WindowID][2]int
	// left counts the configures that suspended a window: it went out of view.
	left int
}

// drain records the sizes sent so far; with fixed set, one that differs
// from the recorded size fails the test.
func (l *sizeLog) drain(t *testing.T, step string, fixed bool) {
	t.Helper()
	synctest.Wait()
	for len(l.r.commands) > 0 {
		v, ok := (<-l.r.commands).(ports.ConfigureWindow)
		if !ok || v.Width == 0 || v.Height == 0 {
			continue
		}
		if fixed && v.Demand.Suspended() {
			l.left++
		}
		size := [2]int{v.Width, v.Height}
		if old, known := l.sizes[v.ID]; fixed && known && old != size {
			t.Errorf("%s: window %d resized %v -> %v", step, v.ID, old, size)
		}
		l.sizes[v.ID] = size
	}
}

// act presses a bind and drains the configures of each animation frame.
func (l *sizeLog) act(t *testing.T, step, sym string, mods domain.Mods) {
	t.Helper()
	l.r.key(t, sym, mods)
	l.drain(t, step, true)
	for range 4 {
		l.r.clk.flip(t, l.r.frames, l.r.scenes, 30*time.Millisecond, wide.Name)
		l.drain(t, step+" mid animation", true)
	}
	l.r.settleAll(t, wide.Name)
	l.drain(t, step+" settled", true)
}

// scroll walks the focus to the first window and back: scroll overflow moves
// sideways, cascade between bands.
func (l *sizeLog) scroll(t *testing.T, overflow string) {
	t.Helper()
	there, back := "Left", "Right"
	if overflow == "cascade" {
		there, back = "Up", "Down"
	}
	before := l.left
	for _, sym := range []string{there, there, there, there, back, back, back, back} {
		l.act(t, "focus "+sym, sym, domain.ModAlt)
	}
	if l.left == before {
		t.Error("no window left the view: the case checks nothing")
	}
}

// startSizes maps n windows with gaps and a border and records their sizes.
func startSizes(t *testing.T, overflow string, n int) *sizeLog {
	t.Helper()
	r := startSwipe(t, func(c *domain.Config) {
		c.Layout.Gaps, c.Border.Width = 14, 2
		c.Layout.Overflow, c.Layout.MaxColumns = overflow, 2
	})
	for id := range n {
		r.mapWindow(t, domain.WindowID(id+1))
	}
	l := &sizeLog{r: r, sizes: map[domain.WindowID][2]int{}}
	l.drain(t, "map", false)
	return l
}

// With gaps every tile keeps a full border, in view or not: scrolling,
// panels, other workspaces, the overview and capture send no other size.
func TestGappedTileSizeDoesNotFollowVisibility(t *testing.T) {
	for _, overflow := range []string{"scroll", "cascade"} {
		t.Run(overflow+"/scroll out and back", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := startSizes(t, overflow, 5)
				l.scroll(t, overflow)
			})
		})
		t.Run(overflow+"/workspaces and overview", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := startSizes(t, overflow, 5)
				l.act(t, "workspace below", "Next", domain.ModAlt)
				l.act(t, "workspace above", "Prior", domain.ModAlt)
				l.act(t, "overview", "o", domain.ModAlt)
				l.act(t, "overview closed", "o", domain.ModAlt)
			})
		})
		t.Run(overflow+"/capture", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Four windows: the fourth is in view and shares its column.
				l := startSizes(t, overflow, 4)
				// Window 1 is scrolled off, then on a hidden workspace.
				l.r.client <- ports.CaptureSessionOpen{ID: 1, Window: 1}
				l.drain(t, "capture off view", true)
				// Windows 1 and 4 are alike: both take half the width.
				if l.sizes[1] != l.sizes[4] {
					t.Errorf("captured off view %v, a tile in view %v", l.sizes[1], l.sizes[4])
				}
				l.act(t, "workspace below", "Next", domain.ModAlt)
				l.act(t, "workspace above", "Prior", domain.ModAlt)
			})
		})
		t.Run(overflow+"/panel", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := startSizes(t, overflow, 5)
				l.r.client <- ports.LayerChanged{Layers: []domain.LayerSurface{{ID: 100, Layer: domain.LayerTop, Anchor: ports.AnchorBottom | ports.AnchorLeft | ports.AnchorRight, Height: 40, ExclusiveZone: 40}}}
				synctest.Wait()
				l.r.settleAll(t, wide.Name)
				l.drain(t, "panel mapped", false)
				l.scroll(t, overflow)
			})
		})
		t.Run(overflow+"/stack and tabs", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := startSizes(t, overflow, 5)
				// Window 5 joins 4's column: the rows resize once.
				l.r.key(t, "bracketleft", domain.ModAlt)
				l.r.settleAll(t, wide.Name)
				l.drain(t, "stacked", false)
				l.scroll(t, overflow)
				l.r.key(t, "t", domain.ModAlt)
				l.r.settleAll(t, wide.Name)
				// A hidden tab takes the tabbed size when first shown.
				for _, sym := range []string{"Up", "Down"} {
					l.r.key(t, sym, domain.ModAlt)
					l.r.settleAll(t, wide.Name)
				}
				l.drain(t, "tabbed", false)
				l.scroll(t, overflow)
			})
		})
		t.Run(overflow+"/stash", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := startSizes(t, overflow, 5)
				l.r.key(t, "s", domain.ModAlt|domain.ModShift)
				l.r.settleAll(t, wide.Name)
				l.drain(t, "stashed", false)
				l.act(t, "stash toggle", "s", domain.ModAlt)
				l.act(t, "stash toggle back", "s", domain.ModAlt)
				// Hidden again, so the focus keys walk the tiles under it.
				l.act(t, "stash hidden", "s", domain.ModAlt)
				l.scroll(t, overflow)
			})
		})
	}
}
