package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func evBase() State {
	return State{
		Output:  "A",
		Outputs: []OutputState{{Name: "A", Active: 1, Count: 2, WorkspaceID: 1}},
		Window:  &WindowState{ID: 1, Output: "A", Workspace: 1, WorkspaceID: 1},
		Windows: []WindowState{{ID: 1, AppID: "x", Output: "A", Workspace: 1, WorkspaceID: 1}, {ID: 2, Output: "A", Workspace: 1, WorkspaceID: 1}},
		Workspaces: []WorkspaceState{{ID: 1, Number: 1, Output: "A", Focused: 1, Columns: []ColumnState{
			{Rect: Rect{W: 100, H: 100}, Windows: []TileState{{ID: 1, Rect: Rect{W: 100, H: 100}}}},
		}}},
	}
}

func evClone(s State) State {
	s.Outputs = append([]OutputState(nil), s.Outputs...)
	s.Windows = append([]WindowState(nil), s.Windows...)
	ws := append([]WorkspaceState(nil), s.Workspaces...)
	for i := range ws {
		cols := append([]ColumnState(nil), ws[i].Columns...)
		for j := range cols {
			cols[j].Windows = append([]TileState(nil), cols[j].Windows...)
		}
		ws[i].Columns = cols
	}
	s.Workspaces = ws
	if s.Window != nil {
		w := *s.Window
		s.Window = &w
	}
	return s
}

func TestStateChanges(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*State)
		want   StateChange
	}{
		{"equal", func(*State) {}, 0},
		{"focus output", func(s *State) { s.Output = "B" }, ChangeFocus},
		{"focus window", func(s *State) { s.Window.ID = 2 }, ChangeFocus},
		{"focus cleared", func(s *State) { s.Window = nil }, ChangeFocus},
		{"window field", func(s *State) { s.Windows[0].AppID = "y" }, ChangeWindow},
		{"window added", func(s *State) { s.Windows = append(s.Windows, WindowState{ID: 3}) }, ChangeWindow},
		{"window mark", func(s *State) { s.Windows[1].Marks = "agent" }, ChangeWindow},
		{"window workspace", func(s *State) { s.Windows[1].Workspace = 2; s.Windows[1].WorkspaceID = 9 }, ChangeWorkspace},
		{"workspace focused", func(s *State) { s.Workspaces[0].Focused = 2 }, ChangeWorkspace},
		{"workspace columns", func(s *State) { s.Workspaces[0].Columns[0].Tabbed = true }, ChangeWorkspace},
		{"tile added", func(s *State) {
			s.Workspaces[0].Columns[0].Windows = append(s.Workspaces[0].Columns[0].Windows, TileState{ID: 2})
		}, ChangeWorkspace},
		{"output workspace", func(s *State) { s.Outputs[0].Active = 2 }, ChangeWorkspace},
		{"column rect", func(s *State) { s.Workspaces[0].Columns[0].Rect.W = 50 }, ChangeGeometry},
		{"tile rect", func(s *State) { s.Workspaces[0].Columns[0].Windows[0].Rect.H = 50 }, ChangeGeometry},
		{"output placement", func(s *State) { s.Outputs[0].X = 1920 }, ChangeGeometry},
		{"output scale", func(s *State) { s.Outputs[0].Scale = 1.5 }, ChangeGeometry},
		{"window rect", func(s *State) { s.Windows[1].Rect = Rect{X: 5, W: 10, H: 10} }, ChangeGeometry},
		{"mode", func(s *State) { s.Mode = "resize" }, ChangeOther},
		{"help", func(s *State) { s.Help = true }, ChangeOther},
		{"stash scope", func(s *State) { s.StashScope = StashScopeOutput }, ChangeOther},
		{"output hdr", func(s *State) { s.Outputs[0].HDR.Active = true }, ChangeOther},
		{"multi", func(s *State) {
			s.Output = "B"
			s.Mode = "m"
			s.Workspaces[0].Columns[0].Rect.W = 1
			s.Windows[0].AppID = "z"
		}, ChangeFocus | ChangeWindow | ChangeGeometry | ChangeOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := evBase()
			after := evClone(before)
			tt.mutate(&after)
			assert.Equal(t, tt.want, StateChanges(before, after))
		})
	}
}

func TestStateChangesNilFocus(t *testing.T) {
	a := evBase()
	a.Window = nil
	b := evClone(a)
	assert.Equal(t, StateChange(0), StateChanges(a, b))
	b.Window = &WindowState{ID: 1}
	assert.Equal(t, ChangeFocus, StateChanges(a, b))
	assert.Equal(t, ChangeFocus, StateChanges(b, a))
}

func TestStateChangeNames(t *testing.T) {
	assert.Equal(t, []string{}, StateChange(0).Names())
	assert.NotNil(t, StateChange(0).Names())
	all := ChangeOther | ChangeGeometry | ChangeWorkspace | ChangeWindow | ChangeFocus
	assert.Equal(t, []string{"focus", "window", "workspace", "geometry", "other"}, all.Names())
	assert.Equal(t, []string{"window", "geometry"}, (ChangeGeometry | ChangeWindow).Names())
}
