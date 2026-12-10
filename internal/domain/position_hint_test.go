package domain

import "testing"

// The active dot overflows its cell by (active-diameter)/2 on each side; it
// must stay inside the padding (so inside Bounds, which damage uses) and
// keep a gap to its neighbours.
func TestPositionHintActiveDotFitsItsCell(t *testing.T) {
	over := (PositionHintActiveDiameter - PositionHintDiameter) / 2
	if over > PositionHintPadding {
		t.Fatalf("active dot overflows the padding: %d > %d", over, PositionHintPadding)
	}
	if over >= PositionHintGap {
		t.Fatalf("active dot touches its neighbour: %d >= %d", over, PositionHintGap)
	}
}

// The drop starts as the white dot on the source and ends as the white dot
// on the target: no jump when a pour begins or lands.
func TestPositionHintDropEnds(t *testing.T) {
	const r = PositionHintActiveDiameter / 2.0
	start := PositionHintDropAt(0)
	if start.Tail != 0 || start.TailR != r || start.FillR != 0 {
		t.Fatalf("start is not the source dot: %+v", start)
	}
	end := PositionHintDropAt(1)
	if end.Fill != 0 || end.FillR != r || end.TailR != 0 || end.HeadR != 0 || end.NeckR != 0 {
		t.Fatalf("end is not the target dot: %+v", end)
	}
	// Mid-pour the white spans the gap: the head is past halfway while the
	// source still holds white.
	mid := PositionHintDropAt(0.45)
	if mid.Head < 0.5 || mid.TailR == 0 || mid.NeckR == 0 {
		t.Fatalf("mid-pour does not bridge the gap: %+v", mid)
	}
}
