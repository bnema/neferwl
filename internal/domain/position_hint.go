package domain

import "math"

const (
	// PositionHintMax caps the workspaces of a hint, and the dots of each.
	PositionHintMax      = 16
	PositionHintDiameter = 12
	// PositionHintActiveDiameter fits in the padding and gap around its cell.
	PositionHintActiveDiameter = 16
	PositionHintGap            = 12
	PositionHintPadding        = 14
	PositionHintBottom         = 48
	PositionHintRadius         = 14
	// PositionHintDropSmooth is how far, in logical pixels, the parts of a
	// moving drop melt into each other (a smooth union).
	PositionHintDropSmooth = 4
)

// PositionHint is a bounded, comparable snapshot. Scenes copy it by value;
// neither fading nor a changed grid shares mutable storage with a renderer.
//
// Each workspace is a line of dots, one per part of its content: a column
// of bands, or a row of viewports when Vertical (the workspaces stack).
type PositionHint struct {
	Opacity    float32
	Vertical   bool
	Workspaces uint8
	// Counts are the dots of each workspace.
	Counts [PositionHintMax]uint8
	// Active is the shown workspace, ActiveDot its dot on screen.
	Active, ActiveDot uint8
	// The white is a drop that pours from workspace PourFrom to workspace
	// PourFrom+PourDir, counted from the active one, Pour of the way
	// (0..1). PourDir is -1, 1, or 0 for a white resting on PourFrom.
	Pour              float32
	PourFrom, PourDir int8
	// PourDots are the dots of the source and target workspaces the white
	// pours between: each one's own, as ActiveDot is the active one's.
	PourDots [2]uint8
	// Across pours the drop between two dots of one workspace instead:
	// in workspace Active+PourFrom, from dot PourDots[0] into dot
	// PourDots[1] (PourDots[0]+PourDir), Pour of the way.
	Across bool
}

// PositionHintDrop is the shape of the white Pour of the way from a dot to
// the next. Tail and Head are fractions of the way from the source dot's
// center (0) to the target's (1); Fill is logical pixels back from the
// target's center toward the source, so the fill stays in the target dot
// whatever the dots' distance; radii are logical pixels, 0 dropping the
// part.
// The source drop (Tail) is sucked toward the target while it shrinks, a
// small Head runs ahead of it joined by a thin Neck, and the target fills
// from the side the drop enters: a circle of radius FillR, centered at
// Fill, that inflates from the target's edge facing the source to the
// whole target dot.
type PositionHintDrop struct {
	Tail, Head, Fill           float64
	TailR, HeadR, NeckR, FillR float64
}

// PositionHintDropAt is the drop's shape at pour p: the white dot on the
// source at 0 (a lone Tail), on the target at 1 (a lone Fill), continuous
// between.
func PositionHintDropAt(p float64) PositionHintDrop {
	p = max(0, min(1, p))
	const r = PositionHintActiveDiameter / 2.0
	if p == 0 {
		return PositionHintDrop{TailR: r}
	}
	const least = 2.5
	cube := func(t float64) float64 { return t * t * t }
	easeOut := func(t float64) float64 { return 1 - cube(1-t) }
	easeInOut := func(t float64) float64 {
		if t < 0.5 {
			return 4 * cube(t)
		}
		return 1 - cube(2-2*t)/2
	}
	clamp := func(t float64) float64 { return max(0, min(1, t)) }
	// The head leaves first and reaches the target halfway; the tail waits,
	// then is sucked in, ever faster.
	head := easeOut(clamp(p / 0.5))
	tail := math.Pow(clamp((p-0.2)/0.6), 2)
	d := PositionHintDrop{Tail: tail, Head: head}
	if tail < 1 {
		d.TailR = r - (r-least)*clamp(tail*1.1)
	}
	if p < 0.8 {
		d.HeadR = least + 1.5*math.Sin(math.Pi*clamp(p/0.8))
	}
	if neck := 1.3 * clamp((0.85-p)/0.15); neck > 0.2 && head-tail > 0 {
		d.NeckR = neck
	}
	if fill := easeInOut(clamp((p - 0.25) / 0.75)); fill > 0 {
		// From the edge facing the source (one radius back from the
		// target's center) to the center.
		d.Fill = r * (1 - fill)
		d.FillR = r * fill
	}
	return d
}

func (h PositionHint) Shown() bool { return h.Opacity > 0 && h.Workspaces > 0 }

// Bounds is the hint's logical output-local background rectangle.
func (h PositionHint) Bounds(width, height int) Rect {
	if !h.Shown() {
		return Rect{}
	}
	cols, rows := min(int(h.Workspaces), PositionHintMax), 1
	for _, n := range h.Counts[:cols] {
		rows = max(rows, min(int(n), PositionHintMax))
	}
	if h.Vertical {
		cols, rows = rows, cols
	}
	w := 2*PositionHintPadding + cols*PositionHintDiameter + (cols-1)*PositionHintGap
	ht := 2*PositionHintPadding + rows*PositionHintDiameter + (rows-1)*PositionHintGap
	return Rect{X: (width - w) / 2, Y: height - PositionHintBottom - ht, W: w, H: ht}
}
