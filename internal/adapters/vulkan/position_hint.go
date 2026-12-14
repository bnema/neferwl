package vulkan

import (
	"image"
	"math"

	"github.com/bnema/neferwl/internal/domain"
)

func (w *sceneWalk) positionHint() {
	h := w.s.PositionHint
	if !h.Shown() {
		return
	}
	b := h.Bounds(w.s.OutputWidth, w.s.OutputHeight)
	alpha := w.alpha
	w.alpha = h.Opacity * 0.8
	w.hintRound(w.physRect(b.X, b.Y, b.W, b.H), w.phys(domain.PositionHintRadius), [3]uint8{30, 30, 38})
	// The white resting on a dot covers it: that dot has no grey under it,
	// which would ring the white while the hint fades. A pouring white moves
	// off its dots, so both keep their grey.
	restCol, restRow := -1, -1
	if h.PourDir == 0 {
		restCol, restRow = positionHintCell(h, 0)
	}
	for col := range min(int(h.Columns), domain.PositionHintMaxColumns) {
		for row := range min(int(h.Counts[col]), domain.PositionHintMaxRows) {
			if col == restCol && row == restRow {
				continue
			}
			opacity, d := float32(0.2), domain.PositionHintDiameter
			if !h.Vertical && col == int(h.ActiveCol) {
				opacity = 0.45
			}
			w.alpha = h.Opacity * opacity
			x, y := positionHintCellOrigin(b, col, row)
			w.hintRound(w.physRect(x, y, d, d), w.phys(d)/2, [3]uint8{190, 190, 200})
		}
	}
	w.alpha = h.Opacity
	w.positionHintActive(h, b)
	w.alpha = alpha
}

// positionHintCell is the (column, row) of the white's source dot (end 0)
// or target dot (end 1). A drop pouring Across stays in its column, between
// two of its bands.
func positionHintCell(h domain.PositionHint, end int) (int, int) {
	if h.Across && !h.Vertical {
		return int(h.ActiveCol) + int(h.PourFrom), int(h.PourRows[end])
	}
	n := int(h.PourFrom) + end*int(h.PourDir)
	if h.Vertical {
		return int(h.ActiveCol), int(h.ActiveRow) + n
	}
	return int(h.ActiveCol) + n, int(h.PourRows[end])
}

// positionHintCellOrigin is the logical top-left of a dot's cell in the
// hint's bounds b.
func positionHintCellOrigin(b domain.Rect, col, row int) (int, int) {
	const step = domain.PositionHintDiameter + domain.PositionHintGap
	return b.X + domain.PositionHintPadding + col*step, b.Y + domain.PositionHintPadding + row*step
}

// positionHintActive draws the white over the dots as one drop draw over
// the dots it spans (its shape a smooth union in the shader): resting on
// dot PourFrom, or pouring from it into the next. Resting and pouring share
// the path, so the white does not shift by a pixel as a pour starts or
// ends. It is white and opaque whatever border.active is: a grey accent
// must not blend it into the other dots of its column.
func (w *sceneWalk) positionHintActive(h domain.PositionHint, b domain.Rect) {
	const r = domain.PositionHintActiveDiameter / 2.0
	// center is the logical center of the source (0) or target (1) dot.
	center := func(end int) (float64, float64) {
		col, row := positionHintCell(h, end)
		x, y := positionHintCellOrigin(b, col, row)
		return float64(x) + domain.PositionHintDiameter/2.0, float64(y) + domain.PositionHintDiameter/2.0
	}
	ax, ay := center(0)
	bx, by := ax, ay
	pour := 0.0
	if h.PourDir != 0 && h.Pour > 0 {
		bx, by = center(1)
		pour = float64(h.Pour)
	}
	drop := domain.PositionHintDropAt(pour)
	// The quad covers both dots and the gap between them, padded by how far
	// the smooth union bulges past the parts (k·1.5/4) plus the
	// antialiased half pixel.
	s := float32(w.scale)
	k := domain.PositionHintDropSmooth * s
	pad := int(math.Ceil(float64(k)*1.5/4)) + 1
	rect := w.physRectF(min(ax, bx)-r, min(ay, by)-r, max(ax, bx)-min(ax, bx)+2*r, max(ay, by)-min(ay, by)+2*r).Inset(-pad)
	n := len(w.draws)
	w.fill(rect, [3]uint8{255, 255, 255})
	if len(w.draws) == n {
		return
	}
	lerp := func(f float64) (float32, float32) {
		return float32((ax + (bx-ax)*f) * w.scale), float32((ay + (by-ay)*f) * w.scale)
	}
	pc := &w.draws[n].pc
	pc.misc[1] |= flagDrop
	tx, ty := lerp(drop.Tail)
	hx, hy := lerp(drop.Head)
	// The fill is drop.Fill logical pixels back from the target toward the
	// source.
	fx, fy := float32(bx*w.scale), float32(by*w.scale)
	if d := math.Hypot(bx-ax, by-ay); d > 0 {
		fx -= float32((bx - ax) / d * drop.Fill * w.scale)
		fy -= float32((by - ay) / d * drop.Fill * w.scale)
	}
	pc.mapv = [4]float32{tx, ty, float32(drop.TailR) * s, 0}
	pc.mapy = [4]float32{hx, hy, float32(drop.HeadR) * s, 0}
	pc.crop = [4]float32{fx, fy, float32(drop.FillR) * s, 0}
	pc.expand = [4]float32{float32(drop.NeckR) * s, k, 0, 0}
}

// hintRound draws one rounded quad (SDF in the shader), so the pill and each
// dot cost a single draw whatever the scale. Fills are one translucent draw,
// so alpha stays exact.
func (w *sceneWalk) hintRound(r image.Rectangle, radius int, color [3]uint8) {
	radius = min(radius, r.Dx()/2, r.Dy()/2)
	w.fillRounded(r, color, float32(radius))
}
