package core

import (
	"math"
	"time"

	"github.com/bnema/neferwl/internal/core/layout"
	"github.com/bnema/neferwl/internal/core/motion"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

const positionHintHold = 600 * time.Millisecond
const positionHintFade = 150 * time.Millisecond

// positionHintGlide is the spring the white chases the view's place with,
// in dots: soft enough that a keyboard switch pours the drop from one dot
// to the next in about 400ms, slower than the workspace slide it follows.
var positionHintGlide = motion.Spring{
	DampingRatio: 1,
	Stiffness:    90,
	Snap:         motion.PixelSnap / (domain.PositionHintDiameter + domain.PositionHintGap),
}

// positionHintState belongs exclusively to the core owner. Published samples
// are fixed-size values, so no buffer recycling or renderer acknowledgement is
// needed. The timer is retained (but stopped when idle) and Reset on reuse.
type positionHintState struct {
	workspace   *Workspace
	band        int
	focused     bool
	initialized bool
	start       time.Time
	live        bool
	fading      bool
	sample      domain.PositionHint
	// glide is the white's place, in dots of the full list; vertical is
	// the axis it measures along (a new one resets it). placed is set once
	// glide holds a place: a reset hint starts on its dot.
	glide    motion.Chase
	vertical bool
	placed   bool
	// pourFrom is the dot (full list) the white left last; pourDir the way
	// it pours, 0 while it rests on a dot. A white that turns back in the
	// gap keeps its source: the drop flows back into it.
	pourFrom int
	pourDir  int
}

// hide drops the hint's sample. Its white forgets its place: shown again,
// it starts on its dot.
func (h *positionHintState) hide() {
	h.live, h.sample, h.placed = false, domain.PositionHint{}, false
	h.glide.Reset(0)
}

type positionHintTimer struct {
	timer  ports.Timer
	timerC <-chan time.Time
}

// updatePositionHints compares actual positions at the publication boundary,
// independent of which input/action changed them. Initial output discovery is
// not a move. Other outputs retain their own start time and sample.
func (c *Core) updatePositionHints(only *screen) {
	for i, sc := range c.screens {
		h := &sc.positionHint
		// Overview selection is provisional. Preserve the last committed
		// baseline until closing, so accept compares against entry and cancel
		// cannot announce intermediate browsing positions.
		if sc.mon.ov.open {
			h.hide()
			continue
		}
		// Disabled hints skip the band walk; dropping the baseline keeps a
		// later re-enable from announcing the position it finds.
		if !c.cfg.Focus.PositionHint {
			*h = positionHintState{}
			continue
		}
		w := sc.mon.Current()
		band := w.LaneOf(w.Focus)
		focused := i == c.focusScreen
		changed := h.initialized && (h.workspace != w || h.band != band || focused && !h.focused)
		// Transferring the current workspace changes the source's fallback
		// position too, but only the receiving output should announce it.
		if h.initialized && h.workspace != w {
			for _, other := range c.screens {
				if other != sc && other.mon.has(h.workspace) {
					changed = false
					break
				}
			}
		}
		h.workspace, h.band, h.focused, h.initialized = w, band, focused, true
		if c.protectionRequested() || w.Cover() != 0 {
			h.hide()
			continue
		}
		// A workspace slide moves the white with it: the hint shows while
		// the fingers move the view, and holds while the slide's spring
		// lands it. Only the screen being stepped moves it (below), like
		// the slide itself.
		sliding := c.animOn() && sc.mon.shown == nil && sc.mon.switchView.Busy() || h.glide.On
		if changed || sliding && (h.live || c.swipingWorkspaces(sc)) {
			h.start, h.live, h.fading = c.now(), true, false
		}
		if !h.live {
			continue
		}
		if !changed && only != nil && only != sc {
			continue
		}
		elapsed := c.now().Sub(h.start)
		opacity := float32(1)
		h.fading = elapsed >= positionHintHold
		if h.fading {
			if !c.animOn() || elapsed >= positionHintHold+positionHintFade {
				h.hide()
				continue
			}
			opacity = 1 - float32(elapsed-positionHintHold)/float32(positionHintFade)
		}
		var active, first, total int
		h.sample, active, first, total = positionHintLayout(sc.mon)
		h.sample.Opacity = opacity
		c.glidePositionHint(sc, active, first, total)
	}
	c.armPositionHintTimer()
}

// listsHidden reports whether the hidden workspace n is listed in the
// overview and the position hint: when it holds windows or is on screen.
func (m *Monitor) listsHidden(n *Workspace) bool { return !n.Empty() || n == m.Current() }

// hasPositionDot reports whether w has a dot: every numbered workspace
// (the empty spare included), and the hidden ones listsHidden keeps.
func (m *Monitor) hasPositionDot(w *Workspace) bool {
	return m.listsHidden(w) || !m.isHidden(w)
}

// glidePositionHint sets the white's pour on the sample of sc (Pour,
// PourFrom, PourDir). Its place glides toward where the workspace slide
// shows the view (the active dot plus the slide's offset: numbered
// workspaces are the first dots, in order); between two dots it is a drop
// pouring from the dot it left into the next. With animations off, along a
// new axis, or once the list renumbered under the slide, it rests on the
// active dot; under the fingers it is where they put the view. A dot added
// after the current one (the spare) keeps the glide.
func (c *Core) glidePositionHint(sc *screen, active, first, total int) {
	h := &sc.positionHint
	m := sc.mon
	target := float64(active)
	follow := c.animOn() && !m.isHidden(m.Current()) && !m.switchRenumbered()
	if follow && m.shown == nil {
		target += m.switchView.Off
	}
	target = clampFloat(target, 0, float64(total-1))
	if !h.placed || h.sample.Vertical != h.vertical {
		// A white shown again pours from the dot nearest to it.
		h.pourFrom, h.pourDir = int(math.Round(target)), 0
	}
	// The fingers move the white themselves: no spring between them.
	if !follow || !h.placed || h.sample.Vertical != h.vertical || c.swipingWorkspaces(sc) {
		h.glide.Reset(target)
	}
	h.vertical, h.placed = h.sample.Vertical, true
	h.glide.Step(target, c.now(), positionHintGlide, c.cfg.Animations.Slowdown)
	shown := int(h.sample.Columns)
	if h.sample.Vertical {
		shown = int(h.sample.Counts[0])
	}
	pos := clampFloat(h.glide.Pos, float64(first), float64(first+shown-1))
	h.pour(pos)
	h.sample.Pour = float32(math.Abs(pos - float64(h.pourFrom)))
	h.sample.PourFrom, h.sample.PourDir = int8(h.pourFrom-active), int8(h.pourDir)
	if !h.sample.Vertical {
		h.sample.PourRows = [2]uint8{positionHintRow(m, h.sample, h.pourFrom, first), positionHintRow(m, h.sample, h.pourFrom+h.pourDir, first)}
	}
}

// positionHintRow is the row of dot i (full list) in a hint whose
// workspaces are columns: its workspace's focused band, in its column.
func positionHintRow(m *Monitor, h domain.PositionHint, i, first int) uint8 {
	n := 0
	for w := range m.all() {
		if !m.hasPositionDot(w) {
			continue
		}
		if n == i && i >= first && i-first < len(h.Counts) {
			count := max(1, int(h.Counts[i-first]))
			return uint8(min(w.LaneOf(w.Focus), count-1))
		}
		n++
	}
	return h.ActiveRow
}

// pourEpsilon is how close to a dot, in dots, the white rests on it.
const pourEpsilon = 1e-3

// pour moves the white's source and direction to pos: on a dot it rests
// there; in a gap it pours from the dot it left, which stays its source
// while pos turns back, and becomes the gap's near end when pos jumped
// past it.
func (h *positionHintState) pour(pos float64) {
	if r := math.Round(pos); math.Abs(pos-r) < pourEpsilon {
		h.pourFrom, h.pourDir = int(r), 0
		return
	}
	lo := int(math.Floor(pos))
	switch {
	case h.pourFrom == lo:
		h.pourDir = 1
	case h.pourFrom == lo+1:
		h.pourDir = -1
	case float64(h.pourFrom) < pos:
		h.pourFrom, h.pourDir = lo, 1
	default:
		h.pourFrom, h.pourDir = lo+1, -1
	}
}

func clampFloat(v, lo, hi float64) float64 { return max(lo, min(hi, v)) }

// switchRenumbered reports whether the current workspace has another index
// in the list the running slide measures in (switchList) than in
// Workspaces: a workspace before it was dropped or added (an empty one left
// behind), so the slide's offset and the old dot indices name other dots.
func (m *Monitor) switchRenumbered() bool {
	return m.switchList != nil && indexOf(m.switchList, m.Current()) != m.Active
}

// swipingWorkspaces reports whether fingers slide sc's workspaces.
func (c *Core) swipingWorkspaces(sc *screen) bool {
	return c.swipe != nil && c.swipe.mode == swipeWorkspaces && c.swipe.screen == sc
}

// positionHintLayout has one dot per workspace of m.all() with
// hasPositionDot, windowed at the active one when they exceed the cap.
// Bands stay top-aligned; excess rows clamp. It returns the active dot's
// index, the first dot shown and the dot count, in the full list.
func positionHintLayout(m *Monitor) (h domain.PositionHint, active, first, total int) {
	h = domain.PositionHint{Vertical: m.overviewAxis() == layout.Vertical}
	for w := range m.all() {
		if !m.hasPositionDot(w) {
			continue
		}
		if w == m.Current() {
			active = total
		}
		total++
	}
	cap := domain.PositionHintMaxColumns
	if h.Vertical {
		cap = domain.PositionHintMaxRows
	}
	first = max(0, active-cap+1)
	if h.Vertical {
		h.Columns, h.Counts[0], h.ActiveRow = 1, uint8(min(total, cap)), uint8(active-first)
		return h, active, first, total
	}
	h.Columns, h.ActiveCol = uint8(min(total, cap)), uint8(active-first)
	i := 0
	for w := range m.all() {
		if !m.hasPositionDot(w) {
			continue
		}
		if i >= first && i < first+cap {
			n := max(1, w.Engine().LaneCount(w.Snapshot()))
			content, _ := w.Engine().Axes()
			if content.Span(w.Usable) <= 0 {
				n = 1
			}
			h.Counts[i-first] = uint8(min(n, domain.PositionHintMaxRows))
		}
		i++
	}
	// The active row is a dot of the active column, as PourRows are.
	w := m.Current()
	h.ActiveRow = uint8(min(w.LaneOf(w.Focus), max(1, int(h.Counts[h.ActiveCol]))-1))
	return h, active, first, total
}

// positionHintAnimating drives fade and trail frames through the shared
// scene publication, like springs and the focus flash: each frame
// republishes the whole scene, which allocates its slices. The hint state
// itself allocates nothing.
func (c *Core) positionHintAnimating(sc *screen) bool {
	h := &sc.positionHint
	return h.live && (h.fading || h.glide.On)
}

// One timer wakes at the earliest hold boundary. Fade frames use the existing
// flip/fallback scheduler; with no live hints no timer is armed or clock read.
func (c *Core) armPositionHintTimer() {
	var earliest time.Time
	for _, sc := range c.screens {
		if sc.positionHint.live && !sc.positionHint.fading {
			end := sc.positionHint.start.Add(positionHintHold)
			if earliest.IsZero() || end.Before(earliest) {
				earliest = end
			}
		}
	}
	t := &c.positionHintTimer
	if earliest.IsZero() {
		c.stopPositionHintTimer()
		return
	}
	d := max(earliest.Sub(c.now()), time.Nanosecond)
	if t.timer == nil {
		t.timer = c.opts.Clock.NewTimer(d)
	} else {
		t.timer.Reset(d)
	}
	t.timerC = t.timer.C()
}

func (c *Core) stopPositionHintTimer() {
	t := &c.positionHintTimer
	if t.timerC != nil {
		t.timer.Stop()
		t.timerC = nil
	}
}
