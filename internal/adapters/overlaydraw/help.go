package overlaydraw

import (
	"image"
	"image/color"
	"math"
	"strconv"

	"github.com/bnema/neferwl/internal/domain"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// helpMaxKeys and helpMaxAction bound a row's two cells, in characters:
// longer text is cut with an ellipsis.
const helpMaxKeys, helpMaxAction = 28, 32

// Help rasterizes the keyboard shortcut sheet: a rounded translucent panel
// with a header, the sections laid out in as few columns as fit, and a
// footer. The modifier symbols (domain.HelpCmd...) are drawn as vector
// shapes, so any font shows them. Like Panel, it reuses its buffer while
// the size stays the same and is not safe for concurrent use.
type Help struct {
	faces  map[float64]font.Face
	gen    uint64
	img    image.RGBA
	ink    image.Uniform
	drawer font.Drawer
	shape  vector.Rasterizer
	// Per Draw: the face's metrics in pixels, and the widths of the
	// section titles and the rows' keys and actions in it.
	face                      font.Face
	sym, adv, ascent, lineH   int
	capH                      float64
	fg, dim, background       color.RGBA
	titleW, contW, keyW, actW []int
	hidden                    int    // rows the last Draw left out
	row                       []byte // one background row, for fill
}

// helpScales are the font sizes tried, as fractions of style.FontPx, until
// every row fits; below the last one the text would be hard to read.
var helpScales = [...]float64{1, .9, .8, .75}

// helpCont marks a section continued from the previous column.
const helpCont = " (cont.)"

// helpSegment is a run of one section's rows in a column; cont is set when
// the section started in the previous column.
type helpSegment struct {
	sec  int // index of the section
	cont bool
	rows []domain.HelpRow
	from int // index of rows[0] among all rows, for their widths
}

// helpColumn is the segments drawn in one column, its height, and the widths
// of its keys and its actions.
type helpColumn struct {
	segs       []helpSegment
	h          int
	keys, acts int
}

// helpLayout is a sheet laid out for one font size.
type helpLayout struct {
	cols   []helpColumn
	w, h   int
	hidden int // rows left out, shown as "+N more"
}

// helpMetrics are the sizes of one font, in pixels.
type helpMetrics struct {
	pad, gap, colGap, secGap, headH, footH int
}

// Draw returns premultiplied BGRA pixels owned by h and valid until the next
// Draw call. The sheet is at most maxWidth × maxHeight physical pixels. Long
// sections continue in the next column; when the rows do not fit, the font
// shrinks down to helpScales' last size, then the rows that still do not fit
// are left out and the footer counts them. Sizes follow style.FontPx, already
// in physical pixels. A nil content, limits too small for the header, a row
// and the footer, or a font that cannot load draw nothing.
func (h *Help) Draw(c *domain.HelpContent, maxWidth, maxHeight int, style Style) (pix []byte, w, ht int) {
	h.hidden = 0
	if c == nil || maxWidth <= 0 || maxHeight <= 0 {
		return nil, 0, 0
	}
	if st := currentFont(); st.gen != h.gen {
		closeFaces(&h.faces)
		h.gen = st.gen
	}
	var lay helpLayout
	var mt helpMetrics
	ok := false
	for i, scale := range helpScales {
		if !h.setFace(style.FontPx * scale) {
			return nil, 0, 0
		}
		mt = h.metrics()
		if lay, ok = h.fit(c, mt, maxWidth, maxHeight, i == len(helpScales)-1); ok {
			break
		}
	}
	h.hidden = lay.hidden
	footer := c.Footer
	if lay.hidden > 0 {
		// The count matters more than the toggle chord: drop the chord
		// when both do not fit.
		more := "+" + strconv.Itoa(lay.hidden) + " more"
		footer = c.Footer + "  ·  " + more
		if h.measure(footer)+2*mt.pad > maxWidth {
			footer = more
		}
		lay.w = max(lay.w, h.measure(footer)+2*mt.pad)
	}
	// Too small for the header, a row and the footer: nothing to show.
	if !ok || lay.w > maxWidth || lay.h > maxHeight {
		h.face, h.hidden = nil, 0
		return nil, 0, 0
	}
	w, ht = lay.w, lay.h
	size := w * ht * 4
	if h.img.Rect.Dx() != w || h.img.Rect.Dy() != ht || cap(h.img.Pix) < size {
		h.img.Pix = make([]byte, size)
	} else {
		h.img.Pix = h.img.Pix[:size]
		clear(h.img.Pix)
	}
	h.img.Stride, h.img.Rect = w*4, image.Rect(0, 0, w, ht)
	h.fg, h.background = style.Foreground, panelAlpha(style.Background, .9)
	h.dim = helpMix(style.Foreground, style.Background, .55)
	h.fill(w, ht, float64(h.lineH)*.5)
	h.drawer.Dst, h.drawer.Src, h.drawer.Face = &h.img, &h.ink, h.face
	h.text(mt.pad, mt.pad, c.Title, h.fg)
	h.text(w-mt.pad-h.measure(c.Note), mt.pad, c.Note, h.dim)
	x := mt.pad
	for _, col := range lay.cols {
		y := mt.pad + mt.headH
		for j, seg := range col.segs {
			if j > 0 {
				y += mt.secGap
			}
			title := c.Sections[seg.sec].Title
			if seg.cont {
				title += helpCont
			}
			h.text(x, y, title, h.dim)
			y += h.lineH
			for _, r := range seg.rows {
				h.text(x, y, h.clip(r.Keys, helpMaxKeys), h.fg)
				h.text(x+col.keys+mt.gap, y, h.clip(r.Action, helpMaxAction), h.dim)
				y += h.lineH
			}
		}
		x += col.keys + mt.gap + col.acts + mt.colGap
	}
	h.text(mt.pad, ht-mt.pad-h.lineH, footer, h.dim)
	h.face, h.drawer.Face = nil, nil
	for i := 0; i < size; i += 4 {
		h.img.Pix[i], h.img.Pix[i+2] = h.img.Pix[i+2], h.img.Pix[i]
	}
	return h.img.Pix, w, ht
}

// fill paints the rounded background: rows outside the corners are copied
// whole, so the cost does not grow with the sheet's area.
func (h *Help) fill(w, ht int, radius float64) {
	bg := [4]uint8{h.background.R, h.background.G, h.background.B, h.background.A}
	if cap(h.row) < w*4 {
		h.row = make([]byte, w*4)
	}
	row := h.row[:w*4]
	for x := 0; x < w; x++ {
		copy(row[x*4:], bg[:])
	}
	r := int(math.Ceil(radius))
	for y := 0; y < ht; y++ {
		line := h.img.Pix[y*w*4 : (y+1)*w*4]
		if y >= r && y < ht-r {
			copy(line, row)
			continue
		}
		dy := math.Max(radius-(float64(y)+.5), math.Max(float64(y)+.5-(float64(ht)-radius), 0))
		for x := 0; x < w; x++ {
			dx := math.Max(radius-(float64(x)+.5), math.Max(float64(x)+.5-(float64(w)-radius), 0))
			if dx*dx+dy*dy <= radius*radius {
				copy(line[x*4:], bg[:])
			} else {
				clear(line[x*4 : x*4+4])
			}
		}
	}
}

// setFace selects the font at px pixels and reads its metrics.
func (h *Help) setFace(px float64) bool {
	face := cachedFace(&h.faces, px)
	if face == nil {
		return false
	}
	h.face = face
	m := face.Metrics()
	h.lineH, h.ascent = m.Height.Ceil(), m.Ascent.Ceil()
	h.capH = float64(m.CapHeight) / 64
	if h.capH <= 0 {
		h.capH = .7 * float64(h.ascent)
	}
	adv, ok := face.GlyphAdvance('M')
	if !ok {
		adv = m.Height / 2
	}
	h.adv = adv.Ceil()
	// A symbol takes a cell and a quarter, so that it has room around it.
	h.sym = (adv * 5 / 4).Ceil()
	return true
}

func (h *Help) metrics() helpMetrics {
	return helpMetrics{
		pad:    int(math.Round(.9 * float64(h.lineH))),
		gap:    2 * h.adv, // between the keys and the action
		colGap: 4 * h.adv, // between columns
		secGap: h.lineH / 2,
		headH:  h.lineH + h.lineH/2, // header line and the space under it
		footH:  h.lineH/2 + h.lineH, // space and footer line
	}
}

// fit lays c out with the current font: the fewest columns that fit the
// height, more while the sheet is taller than wide and the width allows.
// It fails when no layout fits, unless partial allows leaving out the rows
// past the columns that fit the width.
func (h *Help) fit(c *domain.HelpContent, mt helpMetrics, maxWidth, maxHeight int, partial bool) (helpLayout, bool) {
	h.keyW, h.actW = h.keyW[:0], h.actW[:0]
	h.titleW, h.contW = h.titleW[:0], h.contW[:0]
	total := 0
	for _, s := range c.Sections {
		h.titleW = append(h.titleW, h.measure(s.Title))
		h.contW = append(h.contW, h.measure(s.Title+helpCont))
		for _, r := range s.Rows {
			h.keyW = append(h.keyW, h.measure(h.clip(r.Keys, helpMaxKeys)))
			h.actW = append(h.actW, h.measure(h.clip(r.Action, helpMaxAction)))
		}
		total += len(s.Rows)
	}
	frame := max(h.measure(c.Title)+3*h.sym+h.measure(c.Note), h.measure(c.Footer))
	limit := maxHeight - 2*mt.pad - mt.headH - mt.footH
	size := func(cols []helpColumn) helpLayout {
		bodyW, bodyH := -mt.colGap, 0
		for i := range cols {
			col := &cols[i]
			for _, seg := range col.segs {
				tw := h.titleW[seg.sec]
				if seg.cont {
					tw = h.contW[seg.sec]
				}
				col.keys = max(col.keys, tw)
				for j := range seg.rows {
					col.keys = max(col.keys, h.keyW[seg.from+j])
					col.acts = max(col.acts, h.actW[seg.from+j])
				}
			}
			bodyW += col.keys + mt.gap + col.acts + mt.colGap
			bodyH = max(bodyH, col.h)
		}
		return helpLayout{cols: cols, w: max(bodyW, frame) + 2*mt.pad, h: bodyH + mt.headH + mt.footH + 2*mt.pad}
	}
	full := helpPack(c.Sections, limit, h.lineH, mt.secGap)
	if full == nil {
		return helpLayout{}, false
	}
	// The tallest columns: balancing them below can pair wide rows in one
	// column and come out wider, so this one stays the fallback.
	best := size(full)
	found := best.w <= maxWidth
	for n := len(full); ; n++ {
		// The shortest columns that still pack into n.
		lo, hi := 2*h.lineH, limit
		for lo < hi {
			mid := (lo + hi) / 2
			if len(helpPack(c.Sections, mid, h.lineH, mt.secGap)) <= n {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		lay := size(helpPack(c.Sections, lo, h.lineH, mt.secGap))
		if lay.w > maxWidth {
			break
		}
		best, found = lay, true
		if lay.h <= lay.w || len(lay.cols) < n {
			break
		}
	}
	if found || !partial {
		return best, found
	}
	// Keep the rows that fit the width in reading order: whole columns,
	// then the first rows of the next one. Draw picks the footer, so it
	// does not size the frame here.
	frame = h.measure(c.Title) + 3*h.sym + h.measure(c.Note)
	var kept []helpColumn
	shown, bodyW := 0, -mt.colGap
	fits := func(keys, acts int) bool { return 2*mt.pad+bodyW+mt.colGap+keys+mt.gap+acts <= maxWidth }
	for _, col := range full {
		if fits(col.keys, col.acts) {
			kept = append(kept, col)
			bodyW += mt.colGap + col.keys + mt.gap + col.acts
			for _, seg := range col.segs {
				shown += len(seg.rows)
			}
			continue
		}
		var part helpColumn
		keys, acts := 0, 0
		for _, seg := range col.segs {
			k := h.titleW[seg.sec]
			if seg.cont {
				k = h.contW[seg.sec]
			}
			k, a, n := max(keys, k), acts, 0
			for j := range seg.rows {
				nk, na := max(k, h.keyW[seg.from+j]), max(a, h.actW[seg.from+j])
				if !fits(nk, na) {
					break
				}
				k, a, n = nk, na, j+1
			}
			if n == 0 {
				break
			}
			if len(part.segs) > 0 {
				part.h += mt.secGap
			}
			part.h += (n + 1) * h.lineH
			part.segs = append(part.segs, helpSegment{sec: seg.sec, cont: seg.cont, rows: seg.rows[:n], from: seg.from})
			keys, acts, shown = k, a, shown+n
			if n < len(seg.rows) {
				break
			}
		}
		if len(part.segs) > 0 {
			kept = append(kept, part)
		}
		break
	}
	if shown == 0 {
		return helpLayout{}, false
	}
	best = size(kept)
	best.hidden = total - shown
	return best, true
}

// helpPack flows the sections, in order, into columns at most limit high. A
// section that does not fit continues in the next column under its repeated
// title; a title never ends a column without a row under it. Nil when limit
// cannot hold a title and a row.
func helpPack(sections []domain.HelpSection, limit, lineH, secGap int) []helpColumn {
	if limit < 2*lineH {
		return nil
	}
	cols := []helpColumn{{}}
	from := 0
	for i, s := range sections {
		col := &cols[len(cols)-1]
		gap := 0
		if len(col.segs) > 0 {
			gap = secGap
		}
		need := gap + lineH
		if len(s.Rows) > 0 {
			need += lineH
		}
		if len(col.segs) > 0 && col.h+need > limit {
			cols = append(cols, helpColumn{})
			col, gap = &cols[len(cols)-1], 0
		}
		col.h += gap + lineH
		col.segs = append(col.segs, helpSegment{sec: i, from: from})
		start := 0
		for j := range s.Rows {
			if col.h+lineH > limit {
				cols = append(cols, helpColumn{h: lineH})
				col, start = &cols[len(cols)-1], j
				col.segs = append(col.segs, helpSegment{sec: i, cont: true, from: from + j})
			}
			col.segs[len(col.segs)-1].rows = s.Rows[start : j+1]
			col.h += lineH
		}
		from += len(s.Rows)
	}
	return cols
}

// helpSymbol reports a modifier symbol drawn as a shape.
func helpSymbol(r rune) bool {
	return r == domain.HelpCmd || r == domain.HelpShift || r == domain.HelpCtrl || r == domain.HelpAlt
}

// measure is the width of s in pixels, the symbols one cell each.
func (h *Help) measure(s string) int {
	w, start := fixed.Int26_6(0), 0
	for i, r := range s {
		if helpSymbol(r) {
			w += font.MeasureString(h.face, s[start:i]) + fixed.I(h.sym)
			start = i + len(string(r))
		}
	}
	return (w + font.MeasureString(h.face, s[start:])).Ceil()
}

// clip cuts s to n characters, the last of them an ellipsis.
func (h *Help) clip(s string, n int) string {
	count := 0
	for i := range s {
		if count == n-1 {
			if len(s[i:]) > len(string([]rune(s[i:])[0])) {
				return s[:i] + "…"
			}
			return s
		}
		count++
	}
	return s
}

// text draws s with its top at y, the symbols as shapes.
func (h *Help) text(x, y int, s string, c color.RGBA) {
	h.ink.C = c
	baseline := y + h.ascent
	dot := fixed.I(x)
	start := 0
	flush := func(end int) {
		if end > start {
			h.drawer.Dot = fixed.Point26_6{X: dot, Y: fixed.I(baseline)}
			h.drawer.DrawString(s[start:end])
			dot = h.drawer.Dot.X
		}
	}
	for i, r := range s {
		if !helpSymbol(r) {
			continue
		}
		flush(i)
		h.symbol(r, dot.Round(), baseline, c)
		dot += fixed.I(h.sym)
		start = i + len(string(r))
	}
	flush(len(s))
}

// symbol draws a modifier symbol in the cell at x, standing on baseline.
// Shapes are in a unit box, (0,0) its top-left; they are drawn with
// strokes about a tenth of the box wide.
func (h *Help) symbol(r rune, x, baseline int, c color.RGBA) {
	size := math.Min(h.capH, .8*float64(h.sym))
	stroke := math.Max(1, size*.12)
	box := int(math.Ceil(size + 2*stroke))
	left := float64(x) + (float64(h.sym)-size)/2
	top := float64(baseline) - size
	ox, oy := int(math.Floor(left-stroke)), int(math.Floor(top-stroke))
	h.shape.Reset(box+2, box+2)
	pt := func(u, v float64) (float32, float32) {
		return float32(left - float64(ox) + u*size), float32(top - float64(oy) + v*size)
	}
	line := func(points ...[2]float64) {
		for i := 0; i+1 < len(points); i++ {
			ax, ay := pt(points[i][0], points[i][1])
			bx, by := pt(points[i+1][0], points[i+1][1])
			h.segment(ax, ay, bx, by, float32(stroke/2))
		}
	}
	switch r {
	case domain.HelpShift:
		line([2]float64{.5, 0}, [2]float64{1, .52}, [2]float64{.74, .52}, [2]float64{.74, 1}, [2]float64{.26, 1}, [2]float64{.26, .52}, [2]float64{0, .52}, [2]float64{.5, 0})
	case domain.HelpCtrl:
		line([2]float64{.1, .6}, [2]float64{.5, .15}, [2]float64{.9, .6})
	case domain.HelpAlt:
		line([2]float64{0, .2}, [2]float64{.34, .2}, [2]float64{.7, .85}, [2]float64{1, .85})
		line([2]float64{.6, .2}, [2]float64{1, .2})
	case domain.HelpCmd:
		const a, b, rr = .34, .66, .17
		line([2]float64{a - rr, a}, [2]float64{b + rr, a})
		line([2]float64{a - rr, b}, [2]float64{b + rr, b})
		line([2]float64{a, a - rr}, [2]float64{a, b + rr})
		line([2]float64{b, a - rr}, [2]float64{b, b + rr})
		// A loop on each corner: three quarters of a circle, open
		// towards the middle.
		for _, corner := range [4]struct{ cx, cy, from float64 }{{a - rr, a - rr, 90}, {b + rr, a - rr, 180}, {b + rr, b + rr, 270}, {a - rr, b + rr, 0}} {
			var arc [13][2]float64
			for i := range arc {
				t := (corner.from + float64(i)*270/12) * math.Pi / 180
				arc[i] = [2]float64{corner.cx + rr*math.Cos(t), corner.cy + rr*math.Sin(t)}
			}
			line(arc[:]...)
		}
	}
	h.ink.C = c
	h.shape.Draw(&h.img, image.Rect(ox, oy, ox+box+2, oy+box+2).Intersect(h.img.Rect), &h.ink, image.Point{})
}

// segment adds a stroke from a to b, half-width r, with square caps that
// fill the joins. Every quad turns the same way, so overlaps do not cancel.
func (h *Help) segment(ax, ay, bx, by, r float32) {
	dx, dy := bx-ax, by-ay
	l := float32(math.Hypot(float64(dx), float64(dy)))
	if l == 0 {
		return
	}
	ux, uy := dx/l*r, dy/l*r // along, half-width long
	nx, ny := -uy, ux        // normal
	ax, ay, bx, by = ax-ux, ay-uy, bx+ux, by+uy
	h.shape.MoveTo(ax+nx, ay+ny)
	h.shape.LineTo(bx+nx, by+ny)
	h.shape.LineTo(bx-nx, by-ny)
	h.shape.LineTo(ax-nx, ay-ny)
	h.shape.ClosePath()
}

// helpMix is fg over bg at opacity a, opaque.
func helpMix(fg, bg color.RGBA, a float64) color.RGBA {
	m := func(x, y uint8) uint8 { return uint8(math.Round(float64(x)*a + float64(y)*(1-a))) }
	return color.RGBA{m(fg.R, bg.R), m(fg.G, bg.G), m(fg.B, bg.B), 255}
}
