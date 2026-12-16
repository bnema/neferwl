package domain

import (
	"slices"
)

// StateEvent is one published state as the core hands it to event
// subscribers. Rev numbers published states. Locked reports that the desktop
// is locked: it carries no Rev and no State. Reset is advisory: the state is
// a fresh baseline, not an increment.
type StateEvent struct {
	Rev    uint64
	State  State
	Locked bool
	Reset  bool
}

// StateChange is a bit set of the categories in which two states differ.
type StateChange uint8

// State change categories; one change can set several.
const (
	// ChangeFocus: the focused output or window differs.
	ChangeFocus StateChange = 1 << iota
	// ChangeWindow: the window set or a window's own fields differ.
	ChangeWindow
	// ChangeWorkspace: a window's workspace, the outputs' workspace fields
	// or the workspaces' structure differ.
	ChangeWorkspace
	// ChangeGeometry: an output placement or a column, tile or window rect
	// differs.
	ChangeGeometry
	// ChangeOther: the bind mode, help, stash scope or output HDR differs.
	ChangeOther
)

var stateChangeNames = [...]struct {
	bit  StateChange
	name string
}{
	{ChangeFocus, "focus"},
	{ChangeWindow, "window"},
	{ChangeWorkspace, "workspace"},
	{ChangeGeometry, "geometry"},
	{ChangeOther, "other"},
}

// Names lists the set categories in the fixed order focus, window,
// workspace, geometry, other. The result is never nil.
func (c StateChange) Names() []string {
	names := []string{}
	for _, n := range stateChangeNames {
		if c&n.bit != 0 {
			names = append(names, n.name)
		}
	}
	return names
}

// StateChanges reports in which categories after differs from before. The
// categories are computed independently.
func StateChanges(before, after State) StateChange {
	var c StateChange
	if before.Output != after.Output || focusedID(before) != focusedID(after) {
		c |= ChangeFocus
	}
	if windowsDiffer(before.Windows, after.Windows, func(w WindowState) WindowState {
		return zeroWindowGeometry(zeroWindowWorkspace(w))
	}) {
		c |= ChangeWindow
	}
	if windowWorkspaceDiffers(before.Windows, after.Windows) ||
		!slices.EqualFunc(before.Outputs, after.Outputs, func(a, b OutputState) bool {
			return zeroOutputGeometry(zeroOutputHDR(a)) == zeroOutputGeometry(zeroOutputHDR(b))
		}) ||
		!workspacesEqual(before.Workspaces, after.Workspaces) {
		c |= ChangeWorkspace
	}
	if !slices.EqualFunc(before.Outputs, after.Outputs, func(a, b OutputState) bool {
		return outputGeometry(a) == outputGeometry(b)
	}) ||
		windowRectsDiffer(before.Windows, after.Windows) ||
		workspaceRectsDiffer(before.Workspaces, after.Workspaces) {
		c |= ChangeGeometry
	}
	if before.Mode != after.Mode || before.Help != after.Help || before.StashScope != after.StashScope ||
		!slices.EqualFunc(before.Outputs, after.Outputs, func(a, b OutputState) bool { return a.HDR == b.HDR }) {
		c |= ChangeOther
	}
	return c
}

func focusedID(s State) WindowID {
	if s.Window == nil {
		return 0
	}
	return s.Window.ID
}

// zeroWindowWorkspace clears the fields that belong to the workspace category.
func zeroWindowWorkspace(w WindowState) WindowState {
	w.Output, w.Workspace, w.WorkspaceID, w.WorkspaceName = "", 0, 0, ""
	return w
}

// zeroWindowGeometry clears the fields that belong to the geometry category.
func zeroWindowGeometry(w WindowState) WindowState {
	w.Rect = Rect{}
	return w
}

// windowWorkspaceDiffers reports whether a window present on both sides
// changed its workspace fields.
func windowWorkspaceDiffers(a, b []WindowState) bool {
	byID := make(map[WindowID]WindowState, len(a))
	for _, w := range a {
		byID[w.ID] = w
	}
	for _, w := range b {
		if old, ok := byID[w.ID]; ok && (old.Output != w.Output || old.Workspace != w.Workspace || old.WorkspaceID != w.WorkspaceID || old.WorkspaceName != w.WorkspaceName) {
			return true
		}
	}
	return false
}

// zeroOutputGeometry clears the output placement fields.
func zeroOutputGeometry(o OutputState) OutputState {
	o.X, o.Y, o.Width, o.Height, o.Scale = 0, 0, 0, 0, 0
	return o
}

func zeroOutputHDR(o OutputState) OutputState {
	o.HDR = OutputHDRState{}
	return o
}

// outputGeometry is the geometry projection of an output.
func outputGeometry(o OutputState) [5]float64 {
	return [5]float64{float64(o.X), float64(o.Y), float64(o.Width), float64(o.Height), o.Scale}
}

// windowRectsDiffer reports a window present on both sides whose Rect differs.
func windowRectsDiffer(a, b []WindowState) bool {
	byID := make(map[WindowID]Rect, len(a))
	for _, w := range a {
		byID[w.ID] = w.Rect
	}
	for _, w := range b {
		if r, ok := byID[w.ID]; ok && r != w.Rect {
			return true
		}
	}
	return false
}

// windowsDiffer reports whether the window ID sets differ, or a window
// differs once proj is applied to both sides.
func windowsDiffer(a, b []WindowState, proj func(WindowState) WindowState) bool {
	if len(a) != len(b) {
		return true
	}
	byID := make(map[WindowID]WindowState, len(a))
	for _, w := range a {
		byID[w.ID] = w
	}
	for _, w := range b {
		old, ok := byID[w.ID]
		if !ok || proj(old) != proj(w) {
			return true
		}
	}
	return false
}

// workspacesEqual compares workspaces, ignoring column and tile rects.
func workspacesEqual(a, b []WorkspaceState) bool {
	return slices.EqualFunc(a, b, func(x, y WorkspaceState) bool {
		return x.Focused == y.Focused && x.ID == y.ID && x.Number == y.Number && x.Name == y.Name &&
			x.Output == y.Output && x.Visible == y.Visible && x.Overflow == y.Overflow && x.Cover == y.Cover &&
			x.StashShown == y.StashShown && slices.Equal(x.Stash, y.Stash) &&
			slices.EqualFunc(x.Columns, y.Columns, func(p, q ColumnState) bool {
				return p.Tabbed == q.Tabbed && p.Active == q.Active &&
					slices.EqualFunc(p.Windows, q.Windows, func(s, t TileState) bool { return s.ID == t.ID })
			})
	})
}

// workspaceRectsDiffer reports a differing column or tile rect. Where the
// structure differs (counts), that is the workspace category, not this one.
func workspaceRectsDiffer(a, b []WorkspaceState) bool {
	for i := 0; i < min(len(a), len(b)); i++ {
		for j := 0; j < min(len(a[i].Columns), len(b[i].Columns)); j++ {
			p, q := a[i].Columns[j], b[i].Columns[j]
			if p.Rect != q.Rect {
				return true
			}
			for k := 0; k < min(len(p.Windows), len(q.Windows)); k++ {
				if p.Windows[k].Rect != q.Windows[k].Rect {
					return true
				}
			}
		}
	}
	return false
}
