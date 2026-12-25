package workspace

import (
	"testing"

	"github.com/bnema/neferwl/internal/core/layout"
	"github.com/bnema/neferwl/internal/domain"
)

// With gaps a tile's inset does not depend on whether it is in view.
func TestGappedTileInsetOutOfView(t *testing.T) {
	for _, tc := range []struct {
		name     string
		overflow Overflow
		tabbed   bool
		panel    bool
		want     domain.Sides
	}{
		{name: "scrolled column", overflow: OverflowScroll, want: domain.SideAll},
		{name: "under a panel", overflow: OverflowScroll, panel: true, want: domain.SideAll},
		{name: "cascade band", overflow: OverflowCascade, want: domain.SideAll},
		{name: "tab", overflow: OverflowScroll, tabbed: true, want: domain.SideAll &^ domain.SideTop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Workspace{Lanes: layout.Lanes{Overflow: tc.overflow, MaxColumns: 1}, TabBar: 10}
			w.SetOutput(100, 100)
			w.SetGaps(4)
			if tc.panel {
				w.SetUsable(Rect{W: 100, H: 80})
			}
			w.AddWindow(1)
			shown := WindowID(1)
			if tc.tabbed {
				// Two tabs in one column; the second is the one shown.
				w.AddWindow(2)
				w.ConsumeOrExpel(-1)
				w.ToggleTabbed()
				shown = 2
			}
			// The first column leaves the view as the new one takes the focus.
			w.AddWindow(3)
			p := previewOf(t, w.Layout(), shown)
			if p.Hidden || p.Rect.Overlaps(w.Usable) {
				t.Fatalf("tile %d is not out of view: %+v", shown, p)
			}
			if p.Inset != tc.want || p.Neighbors != 0 {
				t.Fatalf("inset %04b neighbors %04b, want inset %04b, none", p.Inset, p.Neighbors, tc.want)
			}
		})
	}
}

// A fullscreen tile has no inset, with gaps too.
func TestGappedFullscreenTileHasNoInset(t *testing.T) {
	w := &Workspace{}
	w.SetOutput(100, 100)
	w.SetGaps(4)
	w.AddWindow(1)
	w.SetFullscreen(1, true)
	if p := previewOf(t, w.Layout(), 1); p.Inset != 0 {
		t.Fatalf("fullscreen inset %04b", p.Inset)
	}
}
