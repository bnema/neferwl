package layout

import (
	"testing"
	"testing/synctest"
)

// A viewport is a usable width of columns; the last is lit only at the end
// of the row.
func TestViewportsAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tests := []struct {
			name    string
			columns int
			edit    func(*Lanes)
			// ats is the lit viewport with each column scrolled to in turn,
			// from the row's start.
			ats   []int
			count int
		}{
			{"empty", 0, nil, nil, 1},
			{"alone", 1, nil, []int{0}, 1},
			{"full view", 3, nil, []int{0, 0, 0}, 1},
			{"one past", 4, nil, []int{0, 0, 0, 1}, 2},
			{"between two", 5, nil, []int{0, 0, 0, 0, 1}, 2},
			{"three viewports", 7, nil, []int{0, 0, 0, 0, 1, 1, 2}, 3},
			{"no gaps", 7, func(w *Lanes) { w.Gaps = 0 }, []int{0, 0, 0, 0, 1, 1, 2}, 3},
			{"wide column", 3, func(w *Lanes) { w.Columns[1].Cells = 2 }, []int{0, 0, 1}, 2},
			{"maximized", 2, func(w *Lanes) { w.Columns[1].FullWidth = true }, []int{0, 1}, 2},
			// 10 px past the view: the row's start is not its end.
			{"barely past", 2, func(w *Lanes) {
				stamp := w.NewStamp()
				for i := range w.Columns {
					w.Columns[i].Span, w.Columns[i].SpanStamp = 5000, stamp
				}
			}, []int{0, 1}, 2},
			{"beside a panel", 4, func(w *Lanes) { w.Usable.W = 600 }, []int{0, 0, 0, 1}, 2},
			{"fullscreen last", 4, func(w *Lanes) { w.Fullscreen = 4 }, []int{0, 0, 0, 1}, 2},
			{"fullscreen beside a panel", 4, func(w *Lanes) {
				w.Fullscreen = 4
				w.Usable.X, w.Usable.W = 40, 900
			}, []int{0, 0, 0, 1}, 2},
			{"fullscreen alone", 1, func(w *Lanes) { w.Fullscreen = 1 }, []int{0}, 1},
			{"fixed", 7, func(w *Lanes) { w.Overflow = OverflowFixed }, []int{0, 0, 0, 0, 0, 0, 0}, 1},
		}
		for _, tt := range tests {
			w := benchLane(tt.columns, false)
			if tt.edit != nil {
				tt.edit(w)
			}
			if count, _ := w.ViewportsAt(0); count != tt.count {
				t.Errorf("%s: %d viewports, want %d", tt.name, count, tt.count)
			}
			for i, want := range tt.ats {
				w.Focus = i
				w.View = w.Engine().ScrollTarget(w.Snapshot())
				if _, at := w.ViewportsAt(w.View); at != want {
					t.Errorf("%s: viewport %d at column %d (view %d), want %d", tt.name, at, i, w.View, want)
				}
			}
		}
	})
}
