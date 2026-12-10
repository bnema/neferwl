package overlaydraw

import (
	"image"
	"image/color"
	"math"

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
	// Per Draw: the face's metrics in pixels.
	face                font.Face
	sym, ascent, lineH  int
	capH                float64
	fg, dim, background color.RGBA
}

// helpColumn is the sections drawn in one column, its height, and the
// widths of its keys and its actions.
type helpColumn struct {
	sections   []domain.HelpSection
	h          int
	keys, acts int
}

// Draw returns premultiplied BGRA pixels owned by h and valid until the next
// Draw call. The sheet is at most maxWidth × maxHeight physical pixels:
// rows that do not fit are left out. Sizes follow style.FontPx, already in
// physical pixels. A nil content, non-positive limits or a font that cannot
// load draw nothing.
func (h *Help) Draw(c *domain.HelpContent, maxWidth, maxHeight int, style Style) (pix []byte, w, ht int) {
	if c == nil || maxWidth <= 0 || maxHeight <= 0 {
		return nil, 0, 0
	}
	if st := currentFont(); st.gen != h.gen {
		closeFaces(&h.faces)
		h.gen = st.gen
	}
	face := cachedFace(&h.faces, style.FontPx)
	if face == nil {
		return nil, 0, 0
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
	// A symbol takes a cell and a quarter, so that it has room around it.
	h.sym = (adv * 5 / 4).Ceil()
	pad := int(math.Round(.9 * float64(h.lineH)))
	gap := 2 * adv.Ceil()        // between the keys and the action
	colGap := 4 * adv.Ceil()     // between columns
	secGap := h.lineH / 2        // between sections
	headH := h.lineH + h.lineH/2 // header line and the space under it
	footH := h.lineH/2 + h.lineH // space and footer line
	headW := h.measure(c.Title) + 3*h.sym + h.measure(c.Note)
	// The fewest columns that fit the height and are not taller than wide.
	var cols []helpColumn
	for n := 1; n <= max(1, len(c.Sections)); n++ {
		next := helpColumns(c.Sections, n, h.lineH, secGap)
		bodyW, bodyH := -colGap, 0
		for i := range next {
			col := &next[i]
			for _, s := range col.sections {
				col.keys = max(col.keys, h.measure(s.Title))
				for _, r := range s.Rows {
					col.keys = max(col.keys, h.measure(h.clip(r.Keys, helpMaxKeys)))
					col.acts = max(col.acts, h.measure(h.clip(r.Action, helpMaxAction)))
				}
			}
			bodyW += col.keys + gap + col.acts + colGap
			bodyH = max(bodyH, col.h)
		}
		nw, nh := max(bodyW, headW, h.measure(c.Footer))+2*pad, bodyH+headH+footH+2*pad
		if cols != nil && nw > maxWidth {
			break // keep the last layout that fit the width
		}
		cols, w, ht = next, nw, nh
		if ht <= maxHeight && ht <= w || len(cols) < n {
			break
		}
	}
	w, ht = min(w, maxWidth), min(ht, maxHeight)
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
	radius := float64(h.lineH) * .5
	for y := 0; y < ht; y++ {
		for x := 0; x < w; x++ {
			dx := math.Max(radius-(float64(x)+.5), math.Max(float64(x)+.5-(float64(w)-radius), 0))
			dy := math.Max(radius-(float64(y)+.5), math.Max(float64(y)+.5-(float64(ht)-radius), 0))
			if dx*dx+dy*dy <= radius*radius {
				h.img.SetRGBA(x, y, h.background)
			}
		}
	}
	h.drawer.Dst, h.drawer.Src, h.drawer.Face = &h.img, &h.ink, face
	right := w - pad
	h.text(pad, pad, c.Title, h.fg)
	h.text(right-h.measure(c.Note), pad, c.Note, h.dim)
	bottom := ht - pad - footH // body rows must end above the footer
	x := pad
	for _, col := range cols {
		y := pad + headH
		for j, s := range col.sections {
			if j > 0 {
				y += secGap
			}
			if y+h.lineH > bottom {
				break
			}
			h.text(x, y, s.Title, h.dim)
			y += h.lineH
			for _, r := range s.Rows {
				if y+h.lineH > bottom {
					break
				}
				h.text(x, y, h.clip(r.Keys, helpMaxKeys), h.fg)
				h.text(x+col.keys+gap, y, h.clip(r.Action, helpMaxAction), h.dim)
				y += h.lineH
			}
		}
		x += col.keys + gap + col.acts + colGap
	}
	h.text(pad, ht-pad-h.lineH, c.Footer, h.dim)
	h.face, h.drawer.Face = nil, nil
	for i := 0; i < size; i += 4 {
		h.img.Pix[i], h.img.Pix[i+2] = h.img.Pix[i+2], h.img.Pix[i]
	}
	return h.img.Pix, w, ht
}

// helpColumns splits sections, in order, into at most n columns, the
// tallest as short as possible.
func helpColumns(sections []domain.HelpSection, n, lineH, secGap int) []helpColumn {
	height := func(s domain.HelpSection) int { return (1 + len(s.Rows)) * lineH }
	pack := func(limit int) []helpColumn {
		cols := []helpColumn{{}}
		for _, s := range sections {
			col := &cols[len(cols)-1]
			sh := height(s)
			if len(col.sections) > 0 {
				sh += secGap
			}
			if len(col.sections) > 0 && col.h+sh > limit {
				cols = append(cols, helpColumn{})
				col, sh = &cols[len(cols)-1], height(s)
			}
			col.sections = append(col.sections, s)
			col.h += sh
		}
		return cols
	}
	// The smallest height limit that packs into n columns.
	lo, hi := 0, 0
	for _, s := range sections {
		lo = max(lo, height(s))
		hi += height(s) + secGap
	}
	for lo < hi {
		mid := (lo + hi) / 2
		if len(pack(mid)) <= n {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return pack(lo)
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
