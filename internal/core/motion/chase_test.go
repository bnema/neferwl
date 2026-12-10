package motion

import (
	"testing"
	"time"
)

var chaseSpring = Spring{DampingRatio: 1, Stiffness: 260, Snap: 0.01}

func TestChaseTrailsAndSettles(t *testing.T) {
	start := time.Unix(10, 0)
	var c Chase
	c.Reset(0)
	c.Step(0, start, chaseSpring, 1)
	if c.On || c.Pos != 0 {
		t.Fatalf("at rest on its target: %+v", c)
	}
	// The first step toward a moved target starts the spring.
	c.Step(1, start, chaseSpring, 1)
	if !c.On || c.Pos != 0 {
		t.Fatalf("the spring did not start where the value rests: %+v", c)
	}
	now := start
	prev := 0.0
	for range 5 {
		now = now.Add(16 * time.Millisecond)
		c.Step(1, now, chaseSpring, 1)
		if !c.On || c.Pos <= prev || c.Pos >= 1 {
			t.Fatalf("does not trail toward the target: %+v (prev %v)", c, prev)
		}
		prev = c.Pos
	}
	c.Step(1, now.Add(time.Second), chaseSpring, 1)
	if c.On || c.Pos != 1 {
		t.Fatalf("did not settle on the target: %+v", c)
	}
}

// The spring is solved exactly between steps: the frame rate does not
// change where the value is.
func TestChaseFrameRateIndependent(t *testing.T) {
	start := time.Unix(10, 0)
	run := func(frame time.Duration) float64 {
		var c Chase
		c.Reset(0)
		for at := time.Duration(0); at <= 96*time.Millisecond; at += frame {
			c.Step(2, start.Add(at), chaseSpring, 1)
		}
		return c.Pos
	}
	if a, b := run(8*time.Millisecond), run(32*time.Millisecond); a-b > 1e-9 || b-a > 1e-9 {
		t.Fatalf("120Hz at %v, 30Hz at %v", a, b)
	}
}

func TestChaseSlowdown(t *testing.T) {
	start := time.Unix(10, 0)
	at := func(slow float64, d time.Duration) float64 {
		var c Chase
		c.Reset(0)
		c.Step(1, start, chaseSpring, slow)
		c.Step(1, start.Add(d), chaseSpring, slow)
		return c.Pos
	}
	if a, b := at(1, 20*time.Millisecond), at(2, 40*time.Millisecond); a-b > 1e-9 || b-a > 1e-9 {
		t.Fatalf("slowdown 2 is not twice as long: %v vs %v", a, b)
	}
}

// A target moved long after the value settled is chased from that step,
// not reached at once over the idle time.
func TestChaseRestartsAfterRest(t *testing.T) {
	start := time.Unix(10, 0)
	var c Chase
	c.Reset(0)
	c.Step(1, start, chaseSpring, 1)
	c.Step(1, start.Add(time.Second), chaseSpring, 1)
	if c.On || c.Pos != 1 {
		t.Fatalf("did not settle: %+v", c)
	}
	later := start.Add(10 * time.Second)
	c.Step(2, later, chaseSpring, 1)
	c.Step(2, later.Add(16*time.Millisecond), chaseSpring, 1)
	if !c.On || c.Pos <= 1 || c.Pos >= 1.5 {
		t.Fatalf("jumped over the rest: %+v", c)
	}
}
