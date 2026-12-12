package core

import (
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

func TestCloneStateTileOwnership(t *testing.T) {
	src := domain.State{Workspaces: []domain.WorkspaceState{
		{Columns: []domain.ColumnState{
			{Windows: []domain.TileState{{ID: 1}, {ID: 2}}},
			{},
		}},
		{Columns: []domain.ColumnState{{Windows: []domain.TileState{{ID: 3}}}}},
	}}
	cloned := cloneState(src)
	if !sameState(src, cloned) {
		t.Fatal("clone changed snapshot contents")
	}
	for _, w := range cloned.Workspaces {
		for _, col := range w.Columns {
			if col.Windows == nil || cap(col.Windows) != len(col.Windows) {
				t.Fatalf("cloned tiles must be non-nil and capacity-capped: len=%d cap=%d", len(col.Windows), cap(col.Windows))
			}
		}
	}
	first := &cloned.Workspaces[0].Columns[0]
	first.Windows[0].ID = 4
	if got := src.Workspaces[0].Columns[0].Windows[0].ID; got != 1 {
		t.Fatalf("mutating cloned tiles changed source tile to %d", got)
	}
	src.Workspaces[0].Columns[0].Windows[1].ID = 5
	if got := first.Windows[1].ID; got != 2 {
		t.Fatalf("mutating source tiles changed cloned tile to %d", got)
	}
	first.Windows = append(first.Windows, domain.TileState{ID: 6})
	empty := &cloned.Workspaces[0].Columns[1]
	empty.Windows = append(empty.Windows, domain.TileState{ID: 7})
	if got := cloned.Workspaces[1].Columns[0].Windows[0].ID; got != 3 {
		t.Fatalf("appending to a cloned column changed another column's tile to %d", got)
	}

	allEmpty := cloneState(domain.State{Workspaces: []domain.WorkspaceState{{Columns: []domain.ColumnState{{}}}}})
	if allEmpty.Workspaces[0].Columns[0].Windows == nil {
		t.Fatal("empty tiles must serialize as [] even when the snapshot has no tiles")
	}
}
