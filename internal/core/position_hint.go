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
	workspace *Workspace
	// dots is the workspace's dot count, dot the one on screen.
	dots, dot int
	// window is the focused window, fullscreen the fullscreen one: they tell
	// a fullscreen toggle from a move.
	window, fullscreen WindowID
	focused            bool
	initialized        bool
	start              time.Time
	live               bool
	fading             bool
	sample             domain.PositionHint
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
	// dotGlide is the same between the dots of one workspace (bands in
	// cascade, viewports in scroll): the white's place, in dots; dotFrom and
	// dotDir its pour, as pourFrom and pourDir. dotWS is the workspace it
	// measures in: another one resets it.
	dotGlide motion.Chase
	dotWS    *Workspace
	dotFrom  int
	dotDir   int
}

// hide drops the hint's sample. Its white forgets its place: shown again,
// it starts on its dot.
func (h *positionHintState) hide() {
	h.live, h.sample, h.placed = false, domain.PositionHint{}, false
	h.glide.Reset(0)
	h.resetDots()
}

// resetDots forgets the white's place between a workspace's dots.
func (h *positionHintState) resetDots() {
	h.dotGlide.Reset(0)
	h.dotWS, h.dotDir = nil, 0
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
		// Disabled hints skip the column walk; dropping the baseline keeps a
		// later re-enable from announcing the position it finds.
		if !c.cfg.Focus.PositionHint {
			*h = positionHintState{}
			continue
		}
		w := sc.mon.Current()
		dots, dot := positionHintDots(w)
		window, _ := w.Focused()
		focused := i == c.focusScreen
		content, _ := w.Engine().Axes()
		// More viewports without a move: columns were pushed out of view.
		moved := h.dot != dot || dots > h.dots && content == layout.Horizontal
		if h.window == window && (h.fullscreen != w.Fullscreen || w.Fullscreen != 0 && (window == w.Fullscreen || w.Cover() != 0)) {
			// Entering or leaving fullscreen resizes the column, and columns
			// come and go behind it: the user did not move. One scrolled out
			// of view changes nothing.
			moved = false
		}
		changed := h.initialized && (h.workspace != w || moved || focused && !h.focused)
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
		if changed && h.workspace == w && h.dotWS != w && content == layout.Horizontal {
			// Shown for a move along the row: the white pours from the
			// viewport it left. Bands follow the columns' view instead.
			h.dotWS, h.dotFrom = w, positionHintViewport(h.dots, h.dot)
			h.dotGlide.Reset(float64(h.dotFrom))
		}
		h.workspace, h.dots, h.dot, h.focused, h.initialized = w, dots, dot, focused, true
		h.window, h.fullscreen = window, w.Fullscreen
		if c.protectionRequested() {
			h.hide()
			continue
		}
		// A workspace slide moves the white with it: the hint shows while
		// the fingers move the view, and holds while the slide's spring
		// lands it. Only the screen being stepped moves it (below), like
		// the slide itself.
		// A band slide in cascade does the same with the columns' view.
		bands := c.swipingBands(sc)
		sliding := c.animOn() && sc.mon.shown == nil && sc.mon.switchView.Busy() || h.glide.On || h.dotGlide.On || bands
		if changed || sliding && (h.live || c.swipingWorkspaces(sc) || bands) {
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
	if h.placed && h.sample.Vertical != h.vertical {
		// The workspace's dots changed kind too: bands, viewports.
		h.resetDots()
	}
	// The fingers move the white themselves: no spring between them.
	if !follow || !h.placed || h.sample.Vertical != h.vertical || c.swipingWorkspaces(sc) {
		h.glide.Reset(target)
	}
	h.vertical, h.placed = h.sample.Vertical, true
	h.glide.Step(target, c.now(), positionHintGlide, c.cfg.Animations.Slowdown)
	pos := clampFloat(h.glide.Pos, float64(first), float64(first+int(h.sample.Workspaces)-1))
	h.pour(pos)
	h.sample.Pour = float32(math.Abs(pos - float64(h.pourFrom)))
	h.sample.PourFrom, h.sample.PourDir = int8(h.pourFrom-active), int8(h.pourDir)
	h.sample.PourDots = [2]uint8{positionHintDot(m, h.sample, h.pourFrom), positionHintDot(m, h.sample, h.pourFrom+h.pourDir)}
	c.glidePositionHintDot(sc, h.pourDir != 0 || h.glide.On)
}

// glidePositionHintDot pours the white between the dots of the current
// workspace. In cascade it glides toward where the columns' view shows the
// bands, like the workspace pour follows the workspace slide: a band change
// pours the drop from the band it left into the focused one, and a band
// swipe pours it under the fingers. A scrolling row can rest between two
// viewports, so its white pours into the nearest once the view reaches it.
// A workspace pour (across) owns the white: it rests on the active dot then.
func (c *Core) glidePositionHintDot(sc *screen, across bool) {
	h := &sc.positionHint
	w := sc.mon.Current()
	last := float64(max(1, int(h.sample.Counts[h.sample.Active])) - 1)
	target := float64(h.sample.ActiveDot)
	follow := c.animOn() && !across
	if content, _ := w.Engine().Axes(); content == layout.Vertical {
		follow = follow && w.Slidable() && w.Usable.H > 0
		if follow {
			target = w.ColumnsPosition() / float64(w.Usable.H)
		}
	}
	target = clampFloat(target, 0, last)
	if h.dotWS != w || !follow {
		h.dotFrom, h.dotDir = int(math.Round(target)), 0
	}
	// The fingers move the white themselves: no spring between them.
	if h.dotWS != w || !follow || c.swipingBands(sc) {
		h.dotGlide.Reset(target)
	}
	h.dotWS = w
	h.dotGlide.Step(target, c.now(), positionHintGlide, c.cfg.Animations.Slowdown)
	if !follow {
		return
	}
	pos := clampFloat(h.dotGlide.Pos, 0, last)
	h.dotFrom, h.dotDir = pourStep(pos, h.dotFrom)
	if h.dotDir == 0 && h.dotFrom == int(h.sample.ActiveDot) {
		// Resting on the active dot: the plain white.
		return
	}
	h.sample.Across = true
	h.sample.Pour = float32(math.Abs(pos - float64(h.dotFrom)))
	h.sample.PourFrom, h.sample.PourDir = 0, int8(h.dotDir)
	h.sample.PourDots = [2]uint8{uint8(h.dotFrom), uint8(h.dotFrom + h.dotDir)}
}

// positionHintDots is how many dots w has in a hint along its own workspace
// axis, and the one on screen: its bands, or the viewports of its row. They
// are not capped.
func positionHintDots(w *Workspace) (count, at int) {
	content, _ := w.Engine().Axes()
	switch {
	case content.Span(w.Usable) <= 0:
		return 1, 0
	case content == layout.Horizontal:
		return w.Viewports()
	default:
		return max(1, w.Engine().LaneCount(w.Snapshot())), w.LaneOf(w.Focus)
	}
}

// positionHintViewport is the dot of viewport at of count: past the cap, the
// last dot stays the end of the row.
func positionHintViewport(count, at int) int {
	if count > domain.PositionHintMax && at < count-1 {
		return min(at, domain.PositionHintMax-2)
	}
	return min(at, domain.PositionHintMax-1)
}

// positionHintLine is positionHintDots in m's hint, capped: a workspace
// that steps along another axis than the hint has a single dot.
func positionHintLine(m *Monitor, w *Workspace) (count, at uint8) {
	if _, axis := w.Engine().Axes(); axis != m.overviewAxis() {
		return 1, 0
	}
	n, i := positionHintDots(w)
	if content, _ := w.Engine().Axes(); content == layout.Horizontal {
		i = positionHintViewport(n, i)
	}
	n = min(n, domain.PositionHintMax)
	return uint8(n), uint8(max(0, min(i, n-1)))
}

// positionHintDot is the dot on screen of workspace i (full list).
func positionHintDot(m *Monitor, h domain.PositionHint, i int) uint8 {
	n := 0
	for w := range m.all() {
		if !m.hasPositionDot(w) {
			continue
		}
		if n == i {
			_, at := positionHintLine(m, w)
			return at
		}
		n++
	}
	return h.ActiveDot
}

// pourEpsilon is how close to a dot, in dots, the white rests on it.
const pourEpsilon = 1e-3

// pour moves the white's source and direction to pos: on a dot it rests
// there; in a gap it pours from the dot it left, which stays its source
// while pos turns back, and becomes the gap's near end when pos jumped
// past it.
func (h *positionHintState) pour(pos float64) {
	h.pourFrom, h.pourDir = pourStep(pos, h.pourFrom)
}

// pourStep is the source and direction of a white at pos that poured from
// from, as pour describes.
func pourStep(pos float64, from int) (int, int) {
	if r := math.Round(pos); math.Abs(pos-r) < pourEpsilon {
		return int(r), 0
	}
	lo := int(math.Floor(pos))
	switch {
	case from == lo:
		return from, 1
	case from == lo+1:
		return from, -1
	case float64(from) < pos:
		return lo, 1
	default:
		return lo + 1, -1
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

// swipingBands reports whether fingers slide the bands of sc's current
// workspace: a column swipe along a vertical content axis (cascade).
func (c *Core) swipingBands(sc *screen) bool {
	g := c.swipe
	if g == nil || g.mode != swipeColumns || g.screen != sc || g.ws != sc.mon.Current() {
		return false
	}
	content, _ := g.ws.Engine().Axes()
	return content == layout.Vertical
}

// swipingWorkspaces reports whether fingers slide sc's workspaces.
func (c *Core) swipingWorkspaces(sc *screen) bool {
	return c.swipe != nil && c.swipe.mode == swipeWorkspaces && c.swipe.screen == sc
}

// positionHintLayout has one line of dots per workspace of m.all() with
// hasPositionDot, windowed at the active one when they exceed the cap. The
// lines share their start; excess dots clamp. It returns the active
// workspace's index, the first one shown and their count, in the full list.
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
	first = max(0, active-domain.PositionHintMax+1)
	h.Workspaces, h.Active = uint8(min(total, domain.PositionHintMax)), uint8(active-first)
	i := 0
	for w := range m.all() {
		if !m.hasPositionDot(w) {
			continue
		}
		if i >= first && i < first+domain.PositionHintMax {
			count, at := positionHintLine(m, w)
			h.Counts[i-first] = count
			if i == active {
				h.ActiveDot = at
			}
		}
		i++
	}
	return h, active, first, total
}

// positionHintAnimating drives fade and trail frames through the shared
// scene publication, like springs and the focus flash: each frame
// republishes the whole scene, which allocates its slices. The hint state
// itself allocates nothing.
func (c *Core) positionHintAnimating(sc *screen) bool {
	h := &sc.positionHint
	return h.live && (h.fading || h.glide.On || h.dotGlide.On)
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
