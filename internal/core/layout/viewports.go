package layout

// ViewportsAt pages a row that scrolls sideways: count is how many usable
// widths its columns take (at least 1), at the one shown at view. A view
// between two is on the nearest, but on the last only at the row's end: any
// other means that more columns follow.
func (w *Lanes) ViewportsAt(view int) (count, at int) {
	v := w.Snapshot().WithFacts()
	page := v.Usable.W - v.Gap
	if page <= 0 || len(v.Columns) == 0 || !v.Layout.Scrolls() {
		return 1, 0
	}
	native := newNativeWidths(&v, v.facts)
	override := v.Layout.OverridesWidth()
	row, pages := 0, 0
	for i := range v.Columns {
		var width int
		if override {
			width = v.Layout.ColumnWidth(v, i, false)
		} else {
			width = nativeColumnWidth(&v, &native, i, false)
		}
		row += width + v.Gap
		// A fullscreen column is wider than the usable width: still one page.
		pages += min(width+v.Gap, page)
	}
	count = max((pages+page-1)/page, 1)
	end := row - page
	if count == 1 || end <= 0 {
		return count, 0
	}
	if v.fullscreenSized(len(v.Columns) - 1) {
		// It rests aligned on the output, not on the usable area.
		end -= v.Gap + v.Output.X + v.Output.W - v.Usable.X - v.Usable.W
	}
	if view >= end {
		return count, count - 1
	}
	nearest := (2*max(view, 0)*(count-1) + end - 1) / (2 * end)
	return count, min(nearest, count-2)
}
