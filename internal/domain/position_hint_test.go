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
