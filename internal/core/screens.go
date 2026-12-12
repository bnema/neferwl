package core

import (
	"cmp"
	"math"
	"slices"

	"github.com/bnema/neferwl/internal/core/geom"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// screen is one connected output: its monitor tree, scale, layer surfaces and
// place in the global layout (ADR 011). Outputs are ordered by config
// (output.<name>.*), then by connection; order places them (placeOutputs).
type screen struct {
	// hintSize is hint.size, logical px (0 follows the output density); it
	// sizes the tab bar (applyTabBar).
	hintSize float64
	// tabs is the scratch of the tab bars of the scene being built.
	tabs             tabBarScratch
	routeBuf, routes []WindowID
	routeGen         uint64
	routeSent        bool // a route was sent: Scene.Routes carries routeGen
	lineageFocus     focusHistory
	positionHint     positionHintState
	info             domain.OutputInfo
	mon              *Monitor
	scale, cfgScale  float64
	// transform is how the physical target holds the screen's logical
	// output (output.<name>.transform); 90/270 swap width and height.
	transform domain.BufferTransform
	primary   bool
	isolated  bool
	x, y      int  // logical origin in the global layout
	off       bool // turned off by a client (output power management)
	layers    []domain.LayerSurface
	placed    []domain.SceneLayer
	// capture holds the attached layers of the capture exclusion: shown over
	// a fullscreen window (capture.go).
	capture map[WindowID]bool
	// capScene and capMarks are what the last scene carried (Capture and
	// CaptureIndicators): immutable, shared by the next one while unchanged.
	capScene *domain.SceneCapture
	capMarks []domain.CaptureIndicator
	// last is the scene published for this screen: an identical next one
	// keeps its Seq (Scene.SameAs). Zero after a protected publish.
	last       domain.Scene
	sceneCache sceneCache
	// windowBuf is owner scratch for building windows on a non-flipping output.
	windowBuf []domain.SceneWindow
	// publishedStashShown tracks modality changes independently of pointer
	// motion, so a visibility publish can revoke stale client pointer focus.
	publishedStashShown bool
	// settledLayout is the monitor's layout as of the last publish: what
	// configures are sized from. shown is the same with the rect motions applied: what is
	// drawn and hit-tested. They are the same slice while no rect motion
	// runs. Both are built once per publish (refreshShown); shown is nil
	// before the first publish, then callers measure the monitor's layout.
	settledLayout, shown []Placement
	// layoutBuf backs settledLayout (and shown, while no rect motion runs),
	// rebuilt in place by every refreshShown; shownBuf and settledBuf back
	// shown and settledLayout while rect motions run. All three are owner
	// goroutine scratch reused across publishes: a Scene never aliases them
	// (its windows are copied from the placements), and a caller that
	// keeps a layout past the next publish copies it (Layout() is fresh).
	layoutBuf, shownBuf, settledBuf []Placement
	// leaveIDs is withLeaving's scratch list.
	leaveIDs []WindowID
	// rects are the running per-window rect motions (transition.go) of
	// rectsWS, the workspace they began on (nil: the overview); created
	// lazily.
	rects   map[WindowID]rectMotion
	rectsWS *Workspace
}

// springing reports whether a camera or rect spring runs on the screen.
func (s *screen) springing() bool { return s.mon.springing() || len(s.rects) > 0 }

// stopRects drops the rect motions: the windows are drawn where they are.
func (s *screen) stopRects() { clear(s.rects); s.rectsWS = nil }

// rectsOwner is what the screen's rect motions belong to: its workspace on
// screen, or nil in a preview (the overview or the column switcher), where the
// workspace changes under the cards.
func (s *screen) rectsOwner() *Workspace {
	if s.mon.previewing() {
		return nil
	}
	return s.mon.Current()
}

// shownLayout is the layout as drawn, for hit-testing and popups; before
// the first publish it is the monitor's.
func (s *screen) shownLayout() []Placement {
	if s.shown != nil {
		return s.shown
	}
	return s.mon.Layout()
}

func (s *screen) name() string { return s.info.Name }

// modeSize is the physical mode size in the screen's logical orientation:
// width and height swap for a 90/270 transform.
func (s *screen) modeSize() (w, h int) {
	return s.transform.Size(s.info.Width, s.info.Height)
}

// rect is the screen's place in the global logical layout.
func (s *screen) rect() Rect {
	o := s.mon.Output()
	return Rect{X: s.x, Y: s.y, W: o.W, H: o.H}
}

func (s *screen) placement() domain.OutputPlacement {
	r := s.rect()
	return domain.OutputPlacement{Info: s.info, X: r.X, Y: r.Y, Width: r.W, Height: r.H, Scale: s.scale, Transform: s.transform, Primary: s.primary && !s.isolated, Isolated: s.isolated}
}

// setScale resizes the logical output; layer placement follows.
func (s *screen) setScale(v float64) {
	s.scale = geom.SnapScale(v)
	w, h := s.modeSize()
	s.mon.SetOutput(geom.Logical(w, s.scale), geom.Logical(h, s.scale))
	s.applyTabBar()
	s.arrange()
}

// tabPadY is the space above and below a tab title, logical px.
const tabPadY = 3

// applyTabBar sets the tab bar height of the screen's workspaces: the hint
// font size in logical px plus the padding.
func (s *screen) applyTabBar() {
	scale := s.scale
	if scale <= 0 {
		scale = 1
	}
	font := ports.HintFontPixels(s.info.Width, s.info.Height, s.info.PhysicalW, s.info.PhysicalH, scale, s.hintSize) / scale
	s.mon.SetTabBar(int(math.Round(font)) + 2*tabPadY)
}

// arrange places the layer surfaces and gives workspaces the usable area.
func (s *screen) arrange() {
	var usable domain.Rect
	o := s.mon.Output()
	s.placed, usable = arrangeLayers(o.W, o.H, s.layers)
	s.mon.SetUsable(usable)
}

// order sorts screens by config order, then connection order, and places them
// in the global layout (placeOutputs).
func (c *Core) order() {
	rank := func(s *screen) int {
		if i := c.outputIndex(s.name()); i >= 0 {
			return i
		}
		return len(c.cfg.Outputs)
	}
	focused := c.cur()
	slices.SortStableFunc(c.screens, func(a, b *screen) int { return rank(a) - rank(b) })
	c.focusScreen = slices.Index(c.screens, focused)
	items := make([]placeItem, len(c.screens))
	for i, s := range c.screens {
		r := s.rect()
		items[i].name, items[i].w, items[i].h = s.name(), r.W, r.H
		if cfg, ok := c.outputConfig(s.name()); ok {
			items[i].pos, items[i].anchor = cfg.Pos, cfg.Anchor
		}
		s.isolated = !c.opts.PlaceVirtuals && !s.info.Physical() && items[i].pos == nil && items[i].anchor.Relation == domain.RelationNone
		items[i].isolated = s.isolated
	}
	for i, p := range placeOutputs(items) {
		c.screens[i].x, c.screens[i].y = p.X, p.Y
	}
}

// outputIndex is the position of the output.<name> entry in the config, or
// -1; names are unique in the config.
func (c *Core) outputIndex(name string) int {
	return slices.IndexFunc(c.cfg.Outputs, func(o domain.OutputConfig) bool { return o.Name == name })
}

// outputConfig returns the output.<name> entry.
func (c *Core) outputConfig(name string) (domain.OutputConfig, bool) {
	i := c.outputIndex(name)
	if i < 0 {
		return domain.OutputConfig{}, false
	}
	return c.cfg.Outputs[i], true
}

// layout lists the connected outputs; the placeholder is not one.
func (c *Core) layout() domain.Layout { return c.layoutInto(make(domain.Layout, 0, len(c.screens))) }

// layoutInto is layout built in l[:0]: the result aliases l's storage.
func (c *Core) layoutInto(l domain.Layout) domain.Layout {
	l = l[:0]
	for _, s := range c.screens {
		if s.name() != "" {
			p := s.placement()
			if cfg, ok := c.outputConfig(s.name()); ok {
				p.Inputs = slices.Clone(cfg.Inputs)
				p.InputOrder = c.outputIndex(s.name())
			}
			for id := range c.inputNames {
				if i := c.boundInput(id); i >= 0 && c.screens[i] == s {
					p.Devices = append(p.Devices, id)
				}
			}
			slices.Sort(p.Devices)
			l = append(l, p)
		}
	}
	return l
}

// cur is the focused screen: new windows open there and binds apply to it.
func (c *Core) cur() *screen { return c.screens[c.focusScreen] }

func (c *Core) screenIndex(name string) int {
	return slices.IndexFunc(c.screens, func(s *screen) bool { return s.name() == name })
}

// screenAt is the index of the first connected screen containing the global
// point, or -1. It does not allocate.
func (c *Core) screenAt(x, y float64) int {
	for i, s := range c.screens {
		if s.name() == "" || s.isolated {
			continue
		}
		r := s.rect()
		if x >= float64(r.X) && x < float64(r.X+r.W) && y >= float64(r.Y) && y < float64(r.Y+r.H) {
			return i
		}
	}
	return -1
}

// pointerScreenAt includes an isolated output when the device is bound to it.
func (c *Core) pointerScreenAt(x, y float64, device domain.InputDeviceID) int {
	if target := c.boundInput(device); target >= 0 && c.screens[target].placement().Contains(x, y) {
		return target
	}
	return c.screenAt(x, y)
}

// clampPointer keeps the pointer on a screen: a point outside every screen
// stays on the screen under (fromX, fromY), or the first one, clamped to its
// edges.
func (c *Core) clampPointer(fromX, fromY, x, y float64) (float64, float64) {
	i := c.screenAt(x, y)
	if i >= 0 {
		return x, y
	}
	if i = c.screenAt(fromX, fromY); i < 0 {
		i = slices.IndexFunc(c.screens, func(s *screen) bool { return s.name() != "" && !s.isolated })
		if i < 0 {
			return x, y
		}
	}
	r := c.screens[i].rect()
	return min(max(x, float64(r.X)), float64(r.X+r.W)-1), min(max(y, float64(r.Y)), float64(r.Y+r.H)-1)
}

// screenOf returns the screen and workspace holding the window.
func (c *Core) screenOf(id WindowID) (*screen, *Workspace) {
	for _, s := range c.screens {
		if w, _ := s.mon.find(id); w != nil {
			return s, w
		}
	}
	return nil, nil
}

// byName finds a named workspace on any screen.
func (c *Core) byName(name string) (*screen, *Workspace) {
	for _, s := range c.screens {
		if w := s.mon.byName(name); w != nil {
			return s, w
		}
	}
	return nil, nil
}

// isPrimary reports output.<name>.primary.
func (c *Core) isPrimary(name string) bool {
	o, _ := c.outputConfig(name)
	return o.Primary
}

// anyWindow reports whether any workspace holds a window.
func (c *Core) anyWindow() bool {
	for _, s := range c.screens {
		for w := range s.mon.all() {
			if !w.Empty() {
				return true
			}
		}
	}
	return false
}

// configScale is output.<name>.scale, else 1.
func (c *Core) configScale(name string) float64 {
	v := 1.0
	if o, ok := c.outputConfig(name); ok && o.Scale != 0 {
		v = o.Scale
	}
	return geom.SnapScale(v)
}

// configTransform is output.<name>.transform, else 0.
func (c *Core) configTransform(name string) domain.BufferTransform {
	o, _ := c.outputConfig(name)
	return o.Transform
}

// applyOutputConfig picks up output.<name>.scale and .transform when they
// changed in the config. A new scale replaces any live scale-up/scale-down
// adjustment; a transform alone keeps it.
func (c *Core) applyOutputConfig() {
	for _, s := range c.screens {
		v, t := c.configScale(s.name()), c.configTransform(s.name())
		if v == s.cfgScale && t == s.transform {
			continue
		}
		scale := s.scale
		if v != s.cfgScale {
			scale = v
		}
		s.cfgScale, s.transform = v, t
		s.setScale(scale)
	}
	c.order()
}

// addScreen handles a connected output or a new mode for a known one. The
// first output takes over the placeholder screen core starts with; a new
// monitor gets its named workspaces and takes its guests back.
func (c *Core) addScreen(info domain.OutputInfo) {
	if i := c.screenIndex(info.Name); i >= 0 {
		s := c.screens[i]
		changed := s.info.Ref() != info.Ref()
		s.info = info
		c.noteTwins(s)
		keyChanged := s.mon.Key != info.Key()
		if keyChanged {
			// Another monitor on the same connector: key rules change.
			s.mon.Key = info.Key()
			c.settings(s)
		}
		if changed {
			// Another identity on the same connector: its stash windows
			// may come back.
			c.returnStash(s)
		}
		s.transform = c.configTransform(info.Name)
		s.setScale(s.scale)
		c.order()
		if keyChanged {
			// Named workspace homes match the key too.
			c.named()
		}
		return
	}
	var s *screen
	if len(c.screens) == 1 && c.screens[0].name() == "" {
		s = c.screens[0]
		s.info = info
		// The home monitor came back first: its stash windows are home.
		s.mon.stash.ClearHome(func(r domain.MonitorRef) bool { return c.resolveHome(r) == s })
	} else {
		s = &screen{info: info, mon: newMonitorWithIDs(info.Name, info.Key(), &c.nextWorkspaceID)}
		c.resetRoutes(s)
		c.screens = append(c.screens, s)
	}
	c.noteTwins(s)
	s.off = c.offGone[info.Name]
	delete(c.offGone, info.Name)
	s.mon.Name, s.mon.Key = info.Name, info.Key()
	c.settings(s)
	c.returnStash(s)
	s.cfgScale = c.configScale(info.Name)
	s.transform = c.configTransform(info.Name)
	s.setScale(s.cfgScale)
	s.primary = c.isPrimary(info.Name)
	c.order()
	// Initial output discovery may have selected an isolated output before any
	// reachable one arrived. Relayout itself must never undo explicit focus.
	if c.cur().isolated && !c.anyWindow() {
		if i := slices.IndexFunc(c.screens, func(s *screen) bool { return !s.isolated && s.name() != "" }); i >= 0 {
			c.focusScreen = i
		}
	}

	// The primary output takes the focus while nothing is open yet
	// (startup). Later, plugging it in never moves the user.
	if s.primary && !s.isolated && !c.anyWindow() {
		c.focusScreen = slices.Index(c.screens, s)
	}
	c.named()
}

// removeScreen moves every workspace of an unplugged output to the focused
// screen (another one if it was focused), numbered ones below its numbered
// workspaces, hidden ones hidden. They remember their home and position and
// return when it is plugged in again. Virtual outputs instead forget home
// and position: recreating one never pulls adopted workspaces back. References
// to a removed virtual home on other outputs are cleared too. The last output becomes the
// placeholder again: it keeps its windows for the next output.
func (c *Core) removeScreen(name string) {
	delete(c.hdrCaps, name)
	delete(c.presented, name)
	i := c.screenIndex(name)
	if i < 0 {
		return
	}
	gone := c.screens[i]
	if !gone.info.Physical() {
		for _, s := range c.screens {
			for w := range s.mon.all() {
				if s == gone || c.homeOf(w) == gone {
					forgetHome(w)
					w.HomeSpec = ""
				}
			}
		}
	}
	if c.switcher.sc == c.screens[i] {
		c.cancelSwitcher()
	}
	// A capture session's off-screen workspace of this output goes with it.
	if c.configures.cw.sc == c.screens[i] {
		c.configures.cw.reset()
	}
	if c.screens[i].off {
		if c.offGone == nil {
			c.offGone = map[string]bool{}
		}
		c.offGone[name] = true
	}
	// A workspace at home on gone returns to the same position; guests keep
	// the position saved when they left their own home.
	for pos, w := range gone.mon.Workspaces {
		if len(w.Homes) > 0 && c.homeOf(w) == gone {
			w.HomePos = pos
		}
	}
	if len(c.screens) == 1 {
		// The placeholder keeps the workspaces of a physical last output:
		// stranded, they return to it even when on screen (settleGuests).
		if gone.info.Physical() {
			for pos, w := range gone.mon.Workspaces {
				strand(w, gone, pos)
			}
			for _, w := range gone.mon.hidden {
				strand(w, gone, 0)
			}
			if c.cfg.Stash.Scope == domain.StashScopeOutput {
				// Its windows return with it, whichever output comes first.
				gone.mon.stash.TagHome(gone.info.Ref())
			}
		}
		c.screens[0].info = domain.OutputInfo{}
		c.screens[0].layers = nil
		// The next output is a new one for wayland: it needs its routes sent.
		c.resetRoutes(c.screens[0])
		// Nothing draws the placeholder: its springs would only wake the
		// fallback timer, and start from the old output's geometry if an
		// output came back.
		c.screens[0].stopAnimations()
		return
	}
	if c.swipe != nil && c.swipe.screen == gone {
		// Its slide would stay on the workspaces the host adopts.
		c.dropSwipe()
		c.swipe = nil
	}
	focused := c.cur()
	c.screens = slices.Delete(c.screens, i, i+1)
	c.focusScreen = slices.Index(c.screens, focused)
	if c.focusScreen < 0 {
		// A removed focus needs a reachable adoption host when one remains.
		// A surviving explicit focus, including an isolated output, stays put.
		c.focusScreen = max(slices.IndexFunc(c.screens, func(s *screen) bool { return !s.isolated }), 0)
	}
	host := c.cur()
	// The gone monitor's stash joins the host's; its lendee gives it back.
	unlend(&gone.mon.lendee)
	if c.cfg.Stash.Scope == domain.StashScopeOutput && gone.info.Physical() {
		// Its windows return with it (addScreen).
		gone.mon.stash.TagHome(gone.info.Ref())
	}
	host.mon.stash.Absorb(&gone.mon.stash, false)
	if l := host.mon.lendee; l != nil {
		l.Reattach()
	}
	// A gone holder gives the session stash to the focused screen.
	if c.stashHolder == gone.name() {
		unlend(&c.stashLendee)
		c.stashHolder = ""
	}
	for pos, w := range gone.mon.Workspaces {
		if w.Empty() && w.Name == "" {
			continue
		}
		if home, idx := c.homeIndex(w); home == host {
			// A guest from the host goes home.
			homePos := w.HomePos
			arrive(w, host, idx)
			host.mon.adopt(w, false, homePos)
			continue
		}
		tagHome(w, gone, pos)
		w.Stranded = false
		host.mon.adopt(w, false, len(host.mon.Workspaces))
	}
	for _, w := range gone.mon.hidden {
		if home, idx := c.homeIndex(w); home == host {
			arrive(w, host, idx)
		} else {
			tagHome(w, gone, 0)
		}
		w.Stranded = false
		host.mon.adopt(w, true, 0)
	}
	c.order()
}

// settleGuests returns guests to their connected home monitor, at their
// original positions. A guest on screen stays until the user leaves it
// (golden rule: automatic events never move the user), unless it is
// stranded: kept by the placeholder when every output was gone, it never
// chose its host. It is shown on its home, and the focus follows it, once
// that home is on. Each workspace's home is resolved once; without a move it
// does not allocate (it runs on every workspace switch).
func (c *Core) settleGuests() {
	focused := c.cur()
	moves := c.settleMoves[:0]
	for _, host := range c.screens {
		shown := host.mon.Current()
		for _, w := range host.mon.Workspaces {
			moves = c.settleCandidate(moves, host, w, false, w == shown)
		}
		for _, w := range host.mon.hidden {
			moves = c.settleCandidate(moves, host, w, true, w == shown)
		}
	}
	// One bucket per home, in screen order; guests in HomePos order.
	slices.SortStableFunc(moves, func(a, b guestMove) int { return cmp.Or(a.homeAt-b.homeAt, a.w.HomePos-b.w.HomePos) })
	for start := 0; start < len(moves); {
		end := start + 1
		for end < len(moves) && moves[end].home == moves[start].home {
			end++
		}
		c.settleBucket(moves[start:end], focused)
		start = end
	}
	clear(moves)
	c.settleMoves = moves[:0]
}

// guestMove is one workspace settleGuests sends home: idx is its matched
// Homes entry (-1 for HomeSpec), anchor its OverviewAfter before any take.
type guestMove struct {
	w, anchor        *Workspace
	host, home       *screen
	homeAt, idx      int
	hidden, onScreen bool
}

// settleCandidate classifies w, held by host: an unnamed empty workspace
// belongs nowhere (normalize may drop it); one at home is refreshed (no
// longer stranded, its ref follows the screen); a guest is appended to moves
// unless the user looks at it, or it is stranded and its home is off.
func (c *Core) settleCandidate(moves []guestMove, host *screen, w *Workspace, hidden, onScreen bool) []guestMove {
	if w.Empty() && w.Name == "" {
		if len(w.Homes) > 0 || w.HomePos != 0 || w.Stranded {
			forgetHome(w)
		}
		return moves
	}
	if len(w.Homes) == 0 && w.HomeSpec == "" {
		return moves
	}
	home, idx := c.homeIndex(w)
	switch {
	case home == nil:
	case home == host:
		w.Stranded = false
		if idx >= 0 {
			refreshHome(w, idx, host)
		}
	case onScreen && (!w.Stranded || home.off):
	default:
		moves = append(moves, guestMove{w: w, anchor: w.OverviewAfter, host: host, home: home, homeAt: slices.Index(c.screens, home), idx: idx, hidden: hidden, onScreen: onScreen})
	}
	return moves
}

// settleBucket moves the guests of one home there. A monitor showing an
// empty workspace (just plugged in) shows its first returning workspace; a
// stranded one that was on screen is shown, and takes the focus with it
// when its host had it.
func (c *Core) settleBucket(bucket []guestMove, focused *screen) {
	home := bucket[0].home
	// Every anchor was snapshot before take normalizes a host and clears
	// references to numbered workspaces returning alongside named rows.
	for _, g := range bucket {
		g.host.mon.take(g.w)
	}
	idle := home.mon.Current().Empty() && home.mon.Current().Name == ""
	// One workspace is shown: the one the focused host showed, else the
	// first one shown elsewhere (bucket order), else, on an idle home, the
	// first numbered one.
	var show *Workspace
	follow := false
	for _, g := range bucket {
		switch {
		case !g.onScreen || follow:
		case g.host == focused:
			show, follow = g.w, true
		case show == nil:
			show = g.w
		}
	}
	for _, g := range bucket {
		homePos := g.w.HomePos
		arrive(g.w, home, g.idx)
		home.mon.adopt(g.w, g.hidden, homePos)
		if show == nil && idle && !g.hidden {
			show = g.w
		}
	}
	if show != nil {
		home.mon.show(show)
	}
	if follow {
		c.focusScreen = slices.Index(c.screens, home)
	}
	for _, g := range bucket {
		if g.hidden && indexOf(home.mon.Workspaces, g.anchor) >= 0 {
			g.w.OverviewAfter = g.anchor
		}
	}
}

// named applies the named workspaces from config. One that exists stays on
// its screen; a new one is created on its home monitor, or on the first
// screen as a guest when its home is not connected.
func (c *Core) named() {
	target := map[string]*screen{}
	for _, spec := range c.specs {
		if s, _ := c.byName(spec.Name); s != nil {
			target[spec.Name] = s
			continue
		}
		target[spec.Name] = c.screens[0]
		for _, s := range c.screens {
			if s.mon.matches(spec.Monitor) {
				target[spec.Name] = s
			}
		}
	}
	for _, s := range c.screens {
		var mine []NamedWorkspace
		for _, spec := range c.specs {
			if target[spec.Name] == s {
				mine = append(mine, spec)
			}
		}
		s.mon.SetNamed(mine)
		s.mon.useSpecs(c.specs)
	}
	for _, spec := range c.specs {
		s, w := c.byName(spec.Name)
		switch {
		case spec.Monitor == "":
			w.HomeSpec = ""
		case !s.mon.matches(spec.Monitor):
			w.HomeSpec = spec.Monitor
		case w.HomeSpec != "":
			// Its holder is its configured home: it arrived in place, and the
			// config stays authoritative over homes learned before.
			w.HomeSpec = ""
			forgetHome(w)
		}
	}
}

// bringNamed prepares a "workspace <name>" toggle from the focused screen.
// The workspace goes to its home monitor when connected, else to the focused
// screen; that screen takes the focus. It reports true when the workspace
// is already on screen there after a focus change: reaching it must not
// toggle it away.
func (c *Core) bringNamed(name string) bool {
	src, w := c.byName(name)
	i := slices.IndexFunc(c.specs, func(s NamedWorkspace) bool { return s.Name == name })
	if w == nil || i < 0 {
		return false
	}
	to, home := c.focusScreen, c.specs[i].Monitor
	if h := slices.IndexFunc(c.screens, func(s *screen) bool { return s.mon.matches(home) }); h >= 0 {
		to, home = h, ""
	}
	dst := c.screens[to]
	if to != c.focusScreen {
		c.focusScreen = to
		if src == dst && dst.mon.Current() == w {
			return true
		}
	}
	if src != dst {
		moveNamed(src, dst, w, home)
	}
	return false
}

// moveNamed moves the named workspace w from src to dst, without changing
// what dst shows. home is its new w.HomeSpec: a guest keeps waiting for its
// home; any other forgets the output it was unplugged from (Homes).
func moveNamed(src, dst *screen, w *Workspace, home string) {
	hidden := src.mon.isHidden(w)
	src.mon.take(w)
	w.HomeSpec = home
	if home == "" {
		forgetHome(w)
	}
	dst.mon.adopt(w, hidden, len(dst.mon.Workspaces))
}

// settings applies output-wide config to a monitor.
func (c *Core) settings(s *screen) {
	m := s.mon
	s.hintSize = c.cfg.Hint.Size
	s.applyTabBar()
	rules := c.cfg.Layout.LayoutRules
	for _, o := range c.cfg.Layout.Outputs {
		if m.matches(o.Output) {
			rules = o.Over(rules)
		}
	}
	m.SetOverflow(Overflow(rules.Overflow))
	m.SetMaxColumns(rules.MaxColumns)
	m.SetGaps(c.cfg.Layout.Gaps)
	m.SetBorder(c.cfg.Border.Width)
	m.SetStash(c.cfg.Stash.Width, c.cfg.Stash.Gap)
	m.SetStashCapture(c.cfg.Stash.Capture)
	m.SetStashTerminal(c.cfg.Stash.SpawnTerminal && len(c.cfg.Terminal.Command) > 0)
	m.SetFollowMove(c.cfg.Focus.FollowMove)
}

// direction is where a monitor action looks for a neighbor screen.
type direction uint8

const (
	dirLeft direction = iota + 1
	dirRight
	dirUp
	dirDown
)

// neighbor returns the index of the screen next to the focused one in
// direction d, or -1 at the edge. Candidates lie fully beyond the focused
// screen's edge; one sharing part of that edge wins over a diagonal one, then
// the smallest gap, the largest shared edge, the closest centers and the
// lowest index decide. Overlapping outputs (for instance two anchored to the
// same reference) are reached only when no screen lies fully beyond the edge
// in that direction: a second pass then takes the screens whose rectangle
// intersects the focused one and whose center is strictly beyond the focused
// center, ranked the same way with a gap of 0. A screen that does have a
// strict candidate never falls back, so an overlapping one can stay out of
// reach. Screens with the same center on the axis are unreachable by direction
// (the pointer still reaches them). There is no wrap.
func (c *Core) neighbor(d direction) int {
	if c.cur().isolated || d < dirLeft || d > dirDown {
		return -1
	}
	// span is the extent of s along the move (lo, hi) and across it.
	span := func(s *screen) (lo, hi, clo, chi int) {
		r := s.rect()
		if d == dirUp || d == dirDown {
			return r.Y, r.Y + r.H, r.X, r.X + r.W
		}
		return r.X, r.X + r.W, r.Y, r.Y + r.H
	}
	lo, hi, clo, chi := span(c.cur())
	pick := func(fallback bool) int {
		best, bestKey := -1, [4]int{}
		for i, s := range c.screens {
			if i == c.focusScreen || s.name() == "" || s.isolated {
				continue
			}
			l, h, cl, ch := span(s)
			gap := l - hi
			beyond := l+h > lo+hi // centers, doubled
			if d == dirLeft || d == dirUp {
				gap = lo - h
				beyond = l+h < lo+hi
			}
			if fallback {
				if !beyond || min(hi, h)-max(lo, l) <= 0 || min(chi, ch)-max(clo, cl) <= 0 {
					continue
				}
				gap = 0
			} else if gap < 0 {
				continue
			}
			overlap := min(chi, ch) - max(clo, cl)
			diagonal := 0
			if overlap <= 0 {
				diagonal = 1
			}
			key := [4]int{diagonal, gap, -max(overlap, 0), abs(cl + ch - clo - chi)}
			if best < 0 || slices.Compare(key[:], bestKey[:]) < 0 {
				best, bestKey = i, key
			}
		}
		return best
	}
	if i := pick(false); i >= 0 {
		return i
	}
	return pick(true)
}

// moveWorkspace moves the workspace on screen to the neighbor screen, where
// it is appended and shown; it becomes its new home (ADR 011).
func (c *Core) moveWorkspace(d direction) {
	to := c.neighbor(d)
	if to < 0 {
		return
	}
	from := c.cur()
	w := from.mon.Current()
	if w.Empty() && w.Name == "" {
		return
	}
	hidden := from.mon.isHidden(w)
	from.mon.take(w)
	dst := c.screens[to]
	w.HomeSpec = ""
	if dst.info.Physical() {
		pushHome(w, dst.info.Ref())
		w.Stranded = false
	} else {
		forgetHome(w)
	}
	dst.mon.adopt(w, hidden, len(dst.mon.Workspaces))
	dst.mon.show(w)
	c.focusScreen = to
}

// abs is the absolute value of n.
func abs(n int) int { return max(n, -n) }

// outputAt is geometric lookup for client placement, including isolated outputs.
func (c *Core) outputAt(x, y float64) int {
	for i, s := range c.screens {
		if s.name() != "" && s.placement().Contains(x, y) {
			return i
		}
	}
	return -1
}
