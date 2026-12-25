package core

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"

	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPositionHintChangesAndTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, clock := indicatorCore(t)
		c.cfg.Focus.PositionHint, c.cfg.Animations.On = true, true
		a := c.cur()
		a.mon.Current().Overflow = OverflowCascade
		a.mon.Current().MaxColumns = 1
		a.mon.AddWindow(1)
		a.mon.AddWindow(2)
		c.addScreen(domain.OutputInfo{Name: "B", Width: 300, Height: 200})
		b := c.screens[1]
		a.mon.Current().Overflow, a.mon.Current().MaxColumns = OverflowCascade, 1
		a.mon.Current().Focus = 1
		c.updatePositionHints(nil)
		require.False(t, a.positionHint.live)
		a.mon.Current().Focus = 0
		c.updatePositionHints(nil)
		require.True(t, a.positionHint.sample.Shown())
		require.False(t, b.positionHint.live)
		start := a.positionHint.start
		clock.now = clock.now.Add(100 * time.Millisecond)
		c.updatePositionHints(nil)
		require.Equal(t, start, a.positionHint.start, "no-op restarted timer")
		a.mon.Current().Focus = 1
		c.updatePositionHints(nil)
		require.Equal(t, clock.now, a.positionHint.start)
		clock.now = clock.now.Add(positionHintHold)
		c.updatePositionHints(nil)
		require.True(t, c.positionHintAnimating(a), "hold boundary must start frame scheduling")
		clock.now = clock.now.Add(positionHintFade / 2)
		c.updatePositionHints(nil)
		require.Equal(t, float32(0.5), a.positionHint.sample.Opacity)
		saved := a.positionHint.sample
		c.focusScreen = 1
		c.updatePositionHints(b)
		require.Equal(t, saved, a.positionHint.sample)
		require.True(t, b.positionHint.live)
		clock.now = clock.now.Add(positionHintFade / 2)
		c.updatePositionHints(a)
		require.False(t, a.positionHint.live)
		require.True(t, b.positionHint.live)

	})
}

// The white pours from the dot it left: on a dot it rests, in a gap its
// source stays the dot it left even when it turns back, and a jump past
// the source takes the gap's near end.
func TestPositionHintPour(t *testing.T) {
	var h positionHintState
	for _, step := range []struct {
		pos       float64
		from, dir int
	}{
		{0, 0, 0},
		{0.3, 0, 1},
		{0.9, 0, 1},
		{0.6, 0, 1},  // turns back: still pouring from 0
		{1, 1, 0},    // landed
		{0.7, 1, -1}, // pours back
		{2.4, 2, 1},  // jumped past: from the gap's near end
		{0.5, 1, -1}, // jumped back
	} {
		h.pour(step.pos)
		require.Equal(t, step.from, h.pourFrom, "from at %v", step.pos)
		require.Equal(t, step.dir, h.pourDir, "dir at %v", step.pos)
	}
}

// The white follows a landing slide through list changes: a spare dot added
// after the current one keeps the slide, a workspace dropped before it
// (indices renumbered) puts the white on its dot at once.
func TestPositionHintSlideListChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(m *Monitor)
		// from is the workspace the slide leaves; to the one it lands on.
		from, to int
		// during runs while the slide lands.
		during   func(m *Monitor)
		wantDots int
		follows  bool
	}{
		// [w1, spare] -> focus the spare, which gets a window mid-slide: a
		// new spare dot appears after it.
		{"spare added", func(m *Monitor) { m.AddWindow(1) }, 0, 1, func(m *Monitor) {
			m.AddWindow(2)
			m.normalize()
		}, 3, true},
		// [empty (current), w2, spare] -> focus w2: the empty one is dropped.
		{"empty dropped", func(m *Monitor) {
			m.Workspaces = append(m.Workspaces, m.newWorkspace())
			m.Workspaces[1].Columns = []Column{{Windows: []WindowID{2}}}
		}, 0, 1, func(*Monitor) {}, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, clock := indicatorCore(t)
				c.cfg.Focus.PositionHint, c.cfg.Animations.On = true, true
				sc := c.cur()
				m := sc.mon
				tc.setup(m)
				m.Active = tc.from
				c.updatePositionHints(nil)
				// A key switch as transition.go starts it: the slide measures in
				// the list before the switch, from the workspace it left.
				list := slices.Clone(m.Workspaces)
				m.Focus(tc.to)
				m.switchList = list
				m.switchView.Off = float64(tc.from - indexOf(list, m.Current()))
				c.updatePositionHints(nil)
				h := sc.positionHint.sample
				// The white rests on a dot: the one it left, or the new one.
				require.Zero(t, h.PourDir)
				if tc.follows {
					require.Equal(t, int8(tc.from-tc.to), h.PourFrom, "the white starts on the dot it left")
				} else {
					require.Zero(t, h.PourFrom, "the white is on the new dot")
				}
				clock.now = clock.now.Add(16 * time.Millisecond)
				m.switchView.Off /= 2
				tc.during(m)
				// The first frame toward the new place starts the spring, the
				// next one moves the white.
				c.updatePositionHints(nil)
				clock.now = clock.now.Add(16 * time.Millisecond)
				c.updatePositionHints(nil)
				h = sc.positionHint.sample
				require.Equal(t, tc.wantDots, int(h.Workspaces))
				if tc.follows {
					// Pouring from -1 (the dot left) into 0.
					require.Equal(t, int8(tc.from-tc.to), h.PourFrom)
					require.Equal(t, int8(1), h.PourDir)
					require.Greater(t, h.Pour, float32(0))
					require.Less(t, h.Pour, float32(1))
				} else {
					require.Zero(t, h.PourDir)
					require.Zero(t, h.PourFrom)
				}
			})
		})
	}
}

// With the workspaces as columns, the drop pours from the band focused in
// the workspace it left into the one focused in the new workspace.
func TestPositionHintPourDots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, clock := indicatorCore(t)
		c.cfg.Focus.PositionHint, c.cfg.Animations.On = true, true
		sc := c.cur()
		m := sc.mon
		m.Current().Overflow, m.Current().MaxColumns = OverflowCascade, 1
		m.AddWindow(1)
		m.AddWindow(2)
		next := m.Workspaces[1]
		next.Overflow, next.MaxColumns = OverflowCascade, 1
		next.Columns = []Column{{Windows: []WindowID{3}}}
		c.updatePositionHints(nil)
		h, _, _, _ := positionHintLayout(m)
		require.Equal(t, uint8(1), h.ActiveDot, "the second band is focused")
		list := slices.Clone(m.Workspaces)
		m.Focus(1)
		m.switchList = list
		m.switchView.Off = -1
		c.updatePositionHints(nil)
		clock.now = clock.now.Add(16 * time.Millisecond)
		m.switchView.Off = -0.5
		c.updatePositionHints(nil)
		clock.now = clock.now.Add(16 * time.Millisecond)
		c.updatePositionHints(nil)
		h = sc.positionHint.sample
		require.False(t, h.Vertical)
		require.Equal(t, int8(-1), h.PourFrom)
		require.Equal(t, int8(1), h.PourDir)
		require.Equal(t, [2]uint8{1, 0}, h.PourDots, "from band 1 of the first workspace into band 0 of the second")
	})
}

func TestPositionHintWorkspaceAndSuppression(t *testing.T) {
	for _, mode := range []string{"overview", "off", "no-animation"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, clock := indicatorCore(t)
				c.cfg.Focus.PositionHint = true
				sc := c.cur()
				sc.mon.AddWindow(1)
				c.updatePositionHints(nil)
				sc.mon.show(sc.mon.Workspaces[1])
				c.updatePositionHints(nil)
				require.True(t, sc.positionHint.live)
				switch mode {
				case "overview":
					sc.mon.ov.open = true
				case "off":
					c.cfg.Focus.PositionHint = false
				default:
					clock.now = clock.now.Add(positionHintHold)
				}
				c.updatePositionHints(nil)
				require.False(t, sc.positionHint.sample.Shown())
				require.Nil(t, c.positionHintTimer.timerC)

			})
		})
	}
}

// hintGrid is the hint's grid for m, without the layout's indices.
func hintGrid(m *Monitor) domain.PositionHint {
	h, _, _, _ := positionHintLayout(m)
	return h
}

func TestPositionHintGrid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		m := c.cur().mon
		w := m.Current()
		w.Overflow, w.MaxColumns = OverflowCascade, 1
		m.AddWindow(1)
		m.AddWindow(2)
		h := hintGrid(m)
		require.False(t, h.Vertical)
		require.Equal(t, uint8(2), h.Counts[0])
		require.Equal(t, uint8(1), h.Counts[1], "empty noncascade workspace")
		require.Equal(t, uint8(1), h.ActiveDot)
		m.show(m.Workspaces[1])
		h = hintGrid(m)
		require.True(t, h.Vertical, "current workspace decides axis")
		require.Equal(t, uint8(2), h.Workspaces)
		require.Equal(t, uint8(1), h.Counts[0], "bands stack along another axis: one dot")
		require.Equal(t, uint8(1), h.Active)

	})
}

// A scrolling workspace has a dot per viewport of its row, the one nearest
// to the view lit: the focus moves inside a viewport without moving it.
func TestPositionHintViewports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		sc := c.cur()
		w := sc.mon.Current()
		w.Overflow, w.MaxColumns = OverflowScroll, 3
		c.updatePositionHints(nil)
		h := &sc.positionHint
		for i, wantDots := range []int{1, 1, 1, 2, 2, 2, 3} {
			before := h.dots
			h.hide()
			sc.mon.AddWindow(WindowID(i + 1))
			c.updatePositionHints(nil)
			require.Equal(t, wantDots > before, h.live, "column %d", i+1)
			s := hintGrid(sc.mon)
			require.True(t, s.Vertical)
			require.Equal(t, uint8(wantDots), s.Counts[0], "column %d", i+1)
			require.Equal(t, uint8(wantDots-1), s.ActiveDot, "a new column is on the last viewport")
			require.Equal(t, uint8(1), s.Counts[1], "the empty spare")
		}
		// Seven columns: the view goes left a column at a time from the
		// third focus step on. Only the row's end lights the last dot.
		for _, step := range []struct {
			dot   uint8
			shown bool
		}{{2, false}, {2, false}, {1, true}, {1, false}, {0, true}, {0, false}} {
			h.hide()
			require.True(t, w.FocusColumn(-1))
			c.updatePositionHints(nil)
			require.Equal(t, step.shown, h.live, "focus %d", w.Focus)
			require.Equal(t, step.dot, hintGrid(sc.mon).ActiveDot, "focus %d", w.Focus)
		}
	})
}

// Past the dot cap the last dot is still the end of the row only.
func TestPositionHintViewportsCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		m := c.cur().mon
		w := m.Current()
		w.Overflow, w.MaxColumns = OverflowScroll, 1
		for i := range 20 {
			c.cur().positionHint.hide()
			m.AddWindow(WindowID(i + 1))
			c.updatePositionHints(nil)
			require.Equal(t, i > 0, c.cur().positionHint.live, "column %d", i+1)
		}
		h := hintGrid(m)
		require.Equal(t, uint8(16), h.Counts[0])
		require.Equal(t, uint8(15), h.ActiveDot)
		require.True(t, w.FocusColumn(-1))
		require.Equal(t, uint8(14), hintGrid(m).ActiveDot)
	})
}

// A band added without moving the focus does not show the cascade hint.
func TestPositionHintQuietBand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		sc := c.cur()
		w := sc.mon.Current()
		w.Overflow, w.MaxColumns = OverflowCascade, 1
		sc.mon.AddWindow(1)
		c.updatePositionHints(nil)
		w.Columns = append(w.Columns, Column{Windows: []WindowID{2}})
		c.updatePositionHints(nil)
		require.Equal(t, 2, sc.positionHint.dots)
		require.False(t, sc.positionHint.live)
	})
}

// A viewport pour cut short by its dot going away, or by a workspace
// switch, leaves the white on dots the hint has and comes to rest.
func TestPositionHintViewportPourInterrupted(t *testing.T) {
	for name, cut := range map[string]func(m *Monitor){
		"columns closed": func(m *Monitor) {
			w := m.Current()
			w.Columns, w.Focus = w.Columns[:1], 0
			w.ResetView()
		},
		"workspace switch": func(m *Monitor) { m.show(m.Workspaces[1]) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, clock := indicatorCore(t)
				c.cfg.Focus.PositionHint, c.cfg.Animations.On = true, true
				sc := c.cur()
				m := sc.mon
				w := m.Current()
				w.Overflow, w.MaxColumns = OverflowScroll, 1
				for id := WindowID(1); id <= 3; id++ {
					m.AddWindow(id)
				}
				w.StopColumns()
				c.updatePositionHints(nil)
				step := func() domain.PositionHint {
					clock.now = clock.now.Add(16 * time.Millisecond)
					c.updatePositionHints(nil)
					return sc.positionHint.sample
				}
				require.True(t, w.FocusColumn(-1))
				w.StopColumns()
				step()
				require.True(t, step().Across, "pouring")
				cut(m)
				var h domain.PositionHint
				for range 120 {
					h = step()
					if !h.Shown() {
						break
					}
					ws := int(h.Active) + int(h.PourFrom)
					require.Less(t, h.PourDots[0], h.Counts[ws], "source: %+v", h)
					if !h.Across {
						ws += int(h.PourDir)
					}
					require.Less(t, h.PourDots[1], h.Counts[ws], "target: %+v", h)
				}
				require.False(t, h.Shown(), "never settled: %+v", h)
			})
		})
	}
}

// A fullscreen window scrolled out of view does not silence the moves of
// the other columns.
func TestPositionHintMoveBesideFullscreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		sc := c.cur()
		w := sc.mon.Current()
		w.Overflow, w.MaxColumns = OverflowScroll, 1
		for id := WindowID(1); id <= 4; id++ {
			sc.mon.AddWindow(id)
		}
		w.ToggleFullscreen()
		require.True(t, w.FocusColumn(-1))
		require.True(t, w.FocusColumn(-1))
		require.NotZero(t, w.Fullscreen)
		require.Zero(t, w.Cover())
		c.updatePositionHints(nil)
		sc.positionHint.hide()
		w.MoveColumn(-1)
		c.updatePositionHints(nil)
		focused, _ := w.Focused()
		require.Equal(t, WindowID(2), focused)
		require.True(t, sc.positionHint.live)
	})
}

// The hint shows over a fullscreen window, in every layout, but toggling
// the fullscreen is not a move.
func TestPositionHintOverFullscreen(t *testing.T) {
	for _, overflow := range []Overflow{OverflowScroll, OverflowCascade, OverflowFixed} {
		t.Run(string(overflow), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := indicatorCore(t)
				c.cfg.Focus.PositionHint = true
				sc := c.cur()
				m := sc.mon
				w := m.Current()
				w.Overflow, w.MaxColumns = overflow, 2
				m.AddWindow(1)
				m.AddWindow(2)
				c.updatePositionHints(nil)
				w.ToggleFullscreen()
				require.NotZero(t, w.Cover())
				c.updatePositionHints(nil)
				require.False(t, sc.positionHint.live, "entering fullscreen")
				for id := WindowID(3); id <= 5; id++ {
					m.AddWindow(id)
					c.updatePositionHints(nil)
					focused, _ := w.Focused()
					require.Equal(t, WindowID(2), focused)
					require.False(t, sc.positionHint.live, "window %d opened behind the fullscreen one", id)
				}
				m.show(m.Workspaces[1])
				c.updatePositionHints(nil)
				sc.positionHint.hide()
				m.show(w)
				c.updatePositionHints(nil)
				require.NotZero(t, w.Cover())
				require.True(t, sc.positionHint.sample.Shown(), "back on the fullscreen window")
				sc.positionHint.hide()
				w.ToggleFullscreen()
				require.Zero(t, w.Cover())
				c.updatePositionHints(nil)
				require.False(t, sc.positionHint.live, "leaving fullscreen")
			})
		})
	}
}

func TestPositionHintAllocations(t *testing.T) {
	// Real clock avoids measuring generated mock bookkeeping, as publishRig does.
	c := publishRig(t, 1)
	c.cfg.Focus.PositionHint = true
	sc := c.cur()
	w := sc.mon.Current()
	w.Overflow, w.MaxColumns = OverflowCascade, 1
	c.updatePositionHints(nil)

	for name, run := range map[string]func(){
		"viewports": func() { w.Viewports(); positionHintLayout(sc.mon) },
		"trigger":   func() { w.Focus = (w.Focus + 1) % 2; c.updatePositionHints(nil) },
		"fade": func() {
			sc.positionHint.live = true
			sc.positionHint.start = c.now().Add(-positionHintHold - 50*time.Millisecond)
			c.updatePositionHints(nil)
		},
		"inactive": func() { sc.positionHint.live = false; c.updatePositionHints(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer c.stopPositionHintTimer()
				run()
				require.Zero(t, testing.AllocsPerRun(100, run))
			})
		})
	}
}

func TestPositionHintMoveWorkspaceDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		c.cur().mon.AddWindow(1)
		c.addScreen(domain.OutputInfo{Name: "B", Width: 300, Height: 200})
		c.updatePositionHints(nil)
		source := c.cur()
		moved := source.mon.Current()
		c.moveWorkspace(dirRight)
		c.updatePositionHints(nil)
		require.Same(t, moved, c.cur().mon.Current())
		require.False(t, source.positionHint.live)
		require.True(t, c.cur().positionHint.sample.Shown())

	})
}

func TestPositionHintCapsAndProtection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		m := c.cur().mon
		for range 20 {
			m.Workspaces = append(m.Workspaces, m.newWorkspace())
		}
		m.Active = 20
		h := hintGrid(m)
		require.Equal(t, uint8(16), h.Workspaces)
		require.Equal(t, uint8(15), h.Active)
		m.Current().Overflow = OverflowCascade
		h = hintGrid(m)
		require.Equal(t, uint8(16), h.Workspaces)
		require.Equal(t, uint8(15), h.Active)
		c.updatePositionHints(nil)
		c.cur().positionHint.live = true
		c.security.Protected = true
		c.updatePositionHints(nil)
		require.False(t, c.cur().positionHint.live)

	})
}

func TestPositionHintSkipsEmptyHiddenNamedAndMixesOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		m := c.cur().mon
		w := m.Current()
		w.Overflow, w.MaxColumns = OverflowCascade, 1
		m.AddWindow(1)
		m.AddWindow(2)
		before := m.newWorkspace()
		before.Name = "before"
		m.hidden = append(m.hidden, before)
		named := m.newWorkspace()
		named.Name, named.Overflow = "hidden", OverflowScroll
		named.Columns = []Column{{Windows: []WindowID{3}}, {Windows: []WindowID{4}}}
		named.SetBandStart(1, true)
		m.hidden = append(m.hidden, named)
		empty := m.newWorkspace()
		empty.Name, empty.Overflow = "empty", OverflowCascade
		m.hidden = append(m.hidden, empty)
		// Empty hidden named workspaces have no dot, as in the overview.
		h := hintGrid(m)
		require.Equal(t, uint8(3), h.Workspaces)
		require.Equal(t, [16]uint8{2, 1, 1}, h.Counts)
		require.Equal(t, uint8(0), h.Active)
		// A skipped entry before the active one shifts no index (vertical
		// axis: the shown workspace scrolls).
		m.show(named)
		h = hintGrid(m)
		require.True(t, h.Vertical)
		require.Equal(t, uint8(3), h.Workspaces)
		require.Equal(t, uint8(2), h.Active)
		// Shown, an empty one gets its dot back and is the active one.
		m.show(empty)
		h = hintGrid(m)
		require.Equal(t, uint8(4), h.Workspaces)
		require.Equal(t, uint8(3), h.Active)
		// Left, it loses it again.
		m.Focus(0)
		require.Equal(t, uint8(3), hintGrid(m).Workspaces)

	})
}

func TestPositionHintOverviewCommittedBaseline(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "accept", true: "cancel"}[cancel], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := indicatorCore(t)
				c.cfg.Focus.PositionHint = true
				m := c.cur().mon
				m.AddWindow(1)
				origin := m.Current()
				other := m.Workspaces[1]
				other.AddWindow(2)
				require.False(t, indicatorScene(t, c).PositionHint.Shown())
				m.ToggleOverview()
				require.False(t, indicatorScene(t, c).PositionHint.Shown())
				m.showOverview(other)
				require.False(t, indicatorScene(t, c).PositionHint.Shown())
				require.Same(t, origin, c.cur().positionHint.workspace)
				m.showOverview(origin)
				require.False(t, indicatorScene(t, c).PositionHint.Shown())
				m.showOverview(other)
				require.False(t, indicatorScene(t, c).PositionHint.Shown())
				if cancel {
					m.CancelOverview()
				} else {
					m.ToggleOverview()
				}
				require.Equal(t, !cancel, indicatorScene(t, c).PositionHint.Shown())

			})
		})
	}
}

func TestPositionHintScrolledAwayFullscreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		c.addScreen(domain.OutputInfo{Name: "B", Width: 300, Height: 200})
		a := c.screens[0]
		w := a.mon.Current()
		w.Overflow = OverflowScroll
		a.mon.AddWindow(1)
		a.mon.AddWindow(2)
		w.Fullscreen = 1
		w.View = modelColumnX(w, 1)
		require.NotZero(t, w.Fullscreen)
		require.Zero(t, w.Cover())
		c.focusScreen = 1
		c.updatePositionHints(nil)
		c.focusScreen = 0
		c.updatePositionHints(nil)
		require.True(t, a.positionHint.sample.Shown())

	})
}

func TestPositionHintStartupHotplugReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCore(t)
		c.cfg.Focus.PositionHint = true
		require.False(t, indicatorScene(t, c).PositionHint.Shown())
		c.addScreen(domain.OutputInfo{Name: "B", Width: 300, Height: 200})
		for _, s := range stepScenes(t, c, nil) {
			require.False(t, s.PositionHint.Shown())
		}
		require.NoError(t, c.apply(c.cfg))
		for _, s := range stepScenes(t, c, nil) {
			require.False(t, s.PositionHint.Shown())
		}
		c.focusScreen = 1
		require.True(t, stepScenes(t, c, nil)["B"].PositionHint.Shown())

	})
}

func TestPositionHintMaxGridTransitionAllocations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 1)
		c.cfg.Focus.PositionHint = true
		m := c.cur().mon
		for len(m.Workspaces) < 16 {
			m.Workspaces = append(m.Workspaces, m.newWorkspace())
		}
		for _, w := range m.Workspaces {
			w.Overflow, w.MaxColumns = OverflowCascade, 1
			w.Columns = make([]Column, 16)
			for i := range w.Columns {
				w.Columns[i] = Column{Windows: []WindowID{WindowID(i + 100)}}
				w.SetBandStart(i, true)
			}
		}
		c.updatePositionHints(nil)
		defer c.stopPositionHintTimer()
		run := func() { m.Active = (m.Active + 1) % 16; c.updatePositionHints(nil) }
		run()
		require.Equal(t, [16]uint8{16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16}, c.cur().positionHint.sample.Counts)
		require.Zero(t, testing.AllocsPerRun(100, run))

	})
}

func TestPositionHintRunTimerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		c.cfg.Focus.PositionHint, c.cfg.Animations.On = true, true
		c.ch.Commands = nil
		now := time.Unix(1000, 0)
		clock := portsmocks.NewMockClock(t)
		clock.EXPECT().Now().RunAndReturn(func() time.Time { return now }).Maybe()
		timer := portsmocks.NewMockTimer(t)
		tick := make(chan time.Time, 1)
		timer.EXPECT().C().Return((<-chan time.Time)(tick)).Maybe()
		timer.EXPECT().Reset(500 * time.Millisecond).Return(true).Once()
		timer.EXPECT().Reset(100 * time.Millisecond).Return(true).Once()
		timer.EXPECT().Stop().Return(true).Once()
		timer.EXPECT().Reset(positionHintHold).Return(true).Once()
		clock.EXPECT().NewTimer(positionHintHold).Return(timer).Once()
		// The second timer is the existing animation fallback, not another hint timer.
		frame := portsmocks.NewMockTimer(t)
		frame.EXPECT().C().Return(make(chan time.Time)).Maybe()
		frame.EXPECT().Stop().Return(true).Maybe()
		frame.EXPECT().Reset(mock.Anything).Return(true).Maybe()
		clock.EXPECT().NewTimer(mock.Anything).Return(frame).Maybe()
		c.opts.Clock = clock
		a, b := c.screens[0], c.screens[1]
		a.mon.Current().Overflow, a.mon.Current().MaxColumns = OverflowCascade, 1
		a.mon.Current().Focus = 1
		c.updatePositionHints(nil)
		a.mon.Current().Focus = 0
		c.updatePositionHints(nil)
		now = now.Add(100 * time.Millisecond)
		c.focusScreen = 1
		c.updatePositionHints(nil)
		require.Same(t, timer, c.positionHintTimer.timer)
		frames := make(chan domain.OutputFrame)
		c.ch.Frames = frames
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		synctest.Wait()
		now = now.Add(500 * time.Millisecond)
		tick <- now
		synctest.Wait()
		require.True(t, a.positionHint.fading)
		require.False(t, b.positionHint.fading)
		// B still holds for 100ms; the same timer selects its deadline.
		now = now.Add(100 * time.Millisecond)
		tick <- now
		synctest.Wait()
		require.True(t, b.positionHint.fading)
		require.Nil(t, c.positionHintTimer.timerC)
		now = now.Add(positionHintFade)
		frames <- domain.OutputFrame{Output: "A"}
		synctest.Wait()
		frames <- domain.OutputFrame{Output: "B"}
		synctest.Wait()
		require.False(t, a.positionHint.sample.Shown())
		require.False(t, b.positionHint.sample.Shown())
		require.False(t, c.animating())
		require.Nil(t, c.positionHintTimer.timerC)
		// Owner is durably blocked: disabling a newly restarted hint stops
		// the retained timer instead of leaving an idle wakeup armed.
		c.focusScreen = 0
		c.updatePositionHints(nil)
		require.NotNil(t, c.positionHintTimer.timerC)
		c.cfg.Focus.PositionHint = false
		c.updatePositionHints(nil)
		require.Nil(t, c.positionHintTimer.timerC)
		cancel()
		synctest.Wait()
		require.NoError(t, <-done)
	})
}
