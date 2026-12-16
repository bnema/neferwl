package core

import (
	"cmp"
	"slices"

	"github.com/bnema/neferwl/internal/core/layout"
	"github.com/bnema/neferwl/internal/domain"
)

// publishState sends the script-facing snapshot when it changed. It is
// built in the owner's scratch every publish and copied only when sent: an
// animation frame that changes nothing allocates nothing here.
func (c *Core) publishState() {
	if c.ch.State == nil && c.ch.Events == nil {
		return
	}
	c.scratch.state = c.stateInto(c.scratch.state)
	// The first snapshot is always sent, even an empty one.
	changed := c.sent.state.Outputs == nil || !sameState(c.scratch.state, c.sent.state)
	if changed {
		st := cloneState(c.scratch.state)
		c.sent.state = st
		if c.ch.State != nil {
			latest(c.ch.State, st)
		}
	}
	if c.ch.Events == nil {
		return
	}
	// The events channel is suspended while a desktop is locked; the state
	// file keeps updating.
	locked := c.opts.SessionKind == domain.KindDesktop && c.protectionRequested()
	switch {
	case locked && !c.evLocked:
		c.evLocked = true
		latest(c.ch.Events, domain.StateEvent{Locked: true})
	case locked:
	case c.evLocked:
		// Unlock adds exactly one, whatever changed under the lock.
		c.evLocked = false
		c.rev++
		latest(c.ch.Events, domain.StateEvent{Rev: c.rev, State: c.sent.state, Reset: true})
	case changed:
		c.rev++
		latest(c.ch.Events, domain.StateEvent{Rev: c.rev, State: c.sent.state, Reset: c.rev == 1})
	}
}

// state is a fresh snapshot, the caller's to keep.
func (c *Core) state() domain.State { return cloneState(c.stateInto(domain.State{})) }

// stateInto builds the snapshot in st's storage: the result aliases it and
// its Window points into its Windows. The placeholder screen is not an
// output.
func (c *Core) stateInto(st domain.State) domain.State {
	st.Output, st.Window, st.Mode, st.Help, st.StashScope = c.cur().name(), nil, c.mode, c.help.shown, c.cfg.Stash.Scope
	st.Outputs, st.Windows = st.Outputs[:0], st.Windows[:0]
	// Workspaces keep their Columns storage across calls (see workspaceInto).
	nws := 0
	if c.scratch.shown == nil {
		c.scratch.shown = map[WindowID]bool{}
	}
	shown := c.scratch.shown
	focus, _ := c.cur().mon.Focused()
	for _, s := range c.screens {
		if s.name() == "" {
			continue
		}
		caps, _ := c.outputHDRCaps(s.name())
		config, configured := c.outputConfig(s.name())
		if !configured {
			config.SDRExpandIntensity = domain.DefaultSDRExpandIntensity
		}
		m := s.mon
		cur := m.Current()
		o := domain.OutputState{Name: s.name(), Count: numbered(m), Workspace: cur.Name, WorkspaceID: cur.ID}
		pl := s.placement()
		o.X, o.Y, o.Width, o.Height, o.Scale = pl.X, pl.Y, pl.Width, pl.Height, pl.Scale
		o.HDR = domain.OutputHDRState{Tier: caps.Caps.Tier.String(), PeakNits: caps.Caps.PeakNits, PeakSource: caps.Caps.PeakSource.String(), Headroom: caps.Caps.Headroom, Active: caps.Active, SDRExpand: config.SDRExpand.String(), Expandable: caps.Caps.Expandable()}
		if i := indexOf(m.Workspaces, cur); i >= 0 {
			o.Active = i + 1
		}
		st.Outputs = append(st.Outputs, o)
		// Visible follows the configures: drawn on the output.
		clear(shown)
		// Read at once, into publish's scratch: the snapshot holds no
		// placement.
		c.realBuf = m.layoutInto(c.realBuf)
		view := m.viewport()
		for _, p := range c.realBuf {
			shown[p.ID] = view.shows(p)
		}
		for w := range m.all() {
			n := indexOf(m.Workspaces, w) + 1
			st.Workspaces = c.workspaceInto(st.Workspaces, nws, w, s.name(), n, w == cur)
			nws++
			c.scratch.ids = w.AppendWindows(c.scratch.ids[:0])
			for _, id := range c.scratch.ids {
				rec := c.windows.lookup(id)
				v := domain.WindowState{ID: id, AppID: rec.client.AppID, PID: rec.client.PID, Sandbox: rec.client.Sandbox, ContentType: contentTypeName(rec.client.ContentType), Xwayland: rec.client.Xwayland, Output: s.name(), Workspace: n, WorkspaceID: w.ID, WorkspaceName: w.Name, Visible: shown[id], IdleInhibit: rec.idleInhibit, ShortcutsInhibited: rec.inhibitShortcuts, Floating: w.IsFloat(id), Fullscreen: w.IsFullscreenMember(id), Marks: rec.marks}
				curve, reason := decideSDRExpansion(sdrExpansionInput{Output: caps, Config: config, Rule: rec.expansionRule, ColorDescription: rec.client.ColorDescription, Fullscreen: w.Fullscreen == id && w == cur, Game: rec.client.ContentType == domain.ContentGame})
				v.SDRExpansion = domain.SDRExpansionState{Active: curve.Active(), Reason: reason}
				if curve.Active() {
					v.SDRExpansion.Top = curve.Top
					v.SDRExpansion.Decode = curve.Decode.String()
					v.SDRExpansion.Intensity = (curve.Top - 1) / (curve.MaxOut - 1)
				}
				if c.constrained.ID == id {
					switch c.constrained.Mode {
					case domain.ConstraintLock:
						v.PointerConstraint = constraintLocked
					case domain.ConstraintConfine:
						v.PointerConstraint = constraintConfined
					}
				}
				if i := w.StashIndex(id); i >= 0 {
					v.StashIndex, v.StashCount = i+1, w.StashLen()
					v.Hidden, _ = w.StashVisibility()
				}
				if !v.Floating {
					v.Column, v.Row = w.Cell(id)
				}
				v.Rect = c.floatRectState(w, id)
				st.Windows = append(st.Windows, v)
			}
		}
	}
	st.Workspaces = st.Workspaces[:nws]
	slices.SortFunc(st.Windows, func(a, b domain.WindowState) int { return cmp.Compare(a.ID, b.ID) })
	for i := range st.Windows {
		if st.Windows[i].ID == focus && focus != 0 {
			st.Window = &st.Windows[i]
		}
	}
	return st
}

// floatRectState is the rect a float reports. While the pointer drags or
// resizes it, the last published rect stays: the live one changes with every
// motion, and publishing it would write the state, the file and an event per
// frame. The final rect is published when the drag ends.
func (c *Core) floatRectState(w *Workspace, id WindowID) Rect {
	if d := c.drag; d != nil && d.float && d.id == id {
		if i, ok := slices.BinarySearchFunc(c.sent.state.Windows, id, func(v domain.WindowState, id WindowID) int { return cmp.Compare(v.ID, id) }); ok {
			return c.sent.state.Windows[i].Rect
		}
	}
	r, _ := w.FloatRect(id)
	return r
}

// contentTypeName returns the script-facing hint without allocating.
func contentTypeName(kind domain.ContentType) string {
	switch kind {
	case domain.ContentPhoto:
		return contentPhoto
	case domain.ContentVideo:
		return contentVideo
	case domain.ContentGame:
		return contentGame
	default:
		return ""
	}
}

const (
	contentPhoto = "photo"
	contentVideo = "video"
	contentGame  = "game"
)

// Values of domain.WindowState.PointerConstraint.
const (
	constraintLocked   = "locked"
	constraintConfined = "confined"
)

// workspaceInto fills ws[i] (appended when ws is shorter) with w's settled
// geometry, reusing the storage the element held: no slide, fade or zoom,
// floats and the stash left out. A fullscreen tiled window covers the output.
func (c *Core) workspaceInto(ws []domain.WorkspaceState, i int, w *Workspace, output string, number int, visible bool) []domain.WorkspaceState {
	if i < cap(ws) {
		ws = ws[:i+1]
	} else {
		ws = append(ws, domain.WorkspaceState{})
	}
	v := &ws[i]
	cols, stash := v.Columns[:0], v.Stash[:0]
	focused, _ := w.Focused()
	*v = domain.WorkspaceState{Focused: focused, ID: w.ID, Number: number, Name: w.Name, Output: output, Visible: visible, Overflow: string(w.Overflow), Cover: w.Fullscreen}
	for i := range w.StashLen() {
		stash = append(stash, w.StashID(i))
	}
	v.Stash, v.StashShown = stash, w.StashShown()
	c.scratch.rects = w.Engine().ColumnRects(w.Snapshot(), c.scratch.rects, layout.RectOpts{})
	for ci, col := range w.Columns {
		if ci < cap(cols) {
			cols = cols[:ci+1]
		} else {
			cols = append(cols, domain.ColumnState{})
		}
		cv := &cols[ci]
		tiles := cv.Windows[:0]
		r := c.scratch.rects[ci]
		c.scratch.rows = layout.RowRectsInto(c.scratch.rows[:0], r, col, w.Gap())
		held := w.HeldColumn(ci)
		for ri, id := range col.Windows {
			tr := c.scratch.rows[ri]
			if col.Tabbed {
				// Every tab shows, when selected, below the bar.
				bar := min(w.TabInset(), r.H)
				tr = Rect{X: r.X, Y: r.Y + bar, W: r.W, H: r.H - bar}
			}
			if w.Fullscreen == id {
				tr = w.Output
			} else if held && w.IsFullscreenMember(id) {
				// Output-sized at its own column, as placed.
				tr = w.Engine().FullscreenRect(w.Snapshot(), r)
			}
			tiles = append(tiles, domain.TileState{ID: id, Rect: tr})
		}
		*cv = domain.ColumnState{Rect: r, Windows: tiles, Tabbed: col.Tabbed}
		if col.Tabbed {
			cv.Active = col.Focus + 1
		}
	}
	v.Columns = cols
	return ws
}

func sameState(a, b domain.State) bool {
	return a.Output == b.Output && a.Mode == b.Mode && a.Help == b.Help && a.StashScope == b.StashScope && slices.Equal(a.Outputs, b.Outputs) && slices.Equal(a.Windows, b.Windows) &&
		slices.EqualFunc(a.Workspaces, b.Workspaces, func(x, y domain.WorkspaceState) bool {
			return x.Focused == y.Focused && x.ID == y.ID && x.Number == y.Number && x.Name == y.Name && x.Output == y.Output && x.Visible == y.Visible && x.Overflow == y.Overflow && x.Cover == y.Cover &&
				x.StashShown == y.StashShown && slices.Equal(x.Stash, y.Stash) &&
				slices.EqualFunc(x.Columns, y.Columns, func(p, q domain.ColumnState) bool {
					return p.Rect == q.Rect && p.Tabbed == q.Tabbed && p.Active == q.Active && slices.Equal(p.Windows, q.Windows)
				})
		}) &&
		(a.Window == nil) == (b.Window == nil) && (a.Window == nil || *a.Window == *b.Window)
}

// cloneState copies st out of the scratch: empty lists stay non-nil (JSON
// []), and Window is its own copy.
func cloneState(st domain.State) domain.State {
	out := domain.State{Output: st.Output, Mode: st.Mode, Help: st.Help, StashScope: st.StashScope, Outputs: append([]domain.OutputState{}, st.Outputs...), Windows: append([]domain.WindowState{}, st.Windows...)}
	tileCount := 0
	for _, w := range st.Workspaces {
		for _, col := range w.Columns {
			tileCount += len(col.Windows)
		}
	}
	tiles := make([]domain.TileState, tileCount)
	out.Workspaces = make([]domain.WorkspaceState, len(st.Workspaces))
	for i, w := range st.Workspaces {
		out.Workspaces[i] = w
		out.Workspaces[i].Stash = append([]domain.WindowID{}, w.Stash...)
		out.Workspaces[i].Columns = make([]domain.ColumnState, len(w.Columns))
		for j, col := range w.Columns {
			n := len(col.Windows)
			// Cap each view so appending cannot overwrite another column.
			copy(tiles[:n], col.Windows)
			col.Windows, tiles = tiles[:n:n], tiles[n:]
			out.Workspaces[i].Columns[j] = col
		}
	}
	if st.Window != nil {
		w := *st.Window
		out.Window = &w
	}
	return out
}

// numbered counts numbered workspaces, without the trailing spare one
// unless it is on screen.
func numbered(m *Monitor) int {
	n := len(m.Workspaces)
	if last := m.Workspaces[n-1]; n > 1 && last.Empty() && last.Name == "" && m.Current() != last {
		n--
	}
	return n
}
