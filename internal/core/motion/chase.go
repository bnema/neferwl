package motion

import "time"

// Chase is a value that follows a moving target with a spring: each Step
// restarts the spring from where the value is, at its speed, toward where
// the target is now. A target held still is reached like a Motion's To; a
// moving one is trailed, which stretches whatever spans value and target.
type Chase struct {
	// Pos is the current value.
	Pos float64
	vel float64
	at  time.Time
	// On reports whether the value still moves toward its target.
	On bool
}

// Reset puts the value at pos, at rest.
func (c *Chase) Reset(pos float64) { *c = Chase{Pos: pos} }

// Step moves the value to now, toward target, with s (From, To and
// Velocity are ignored), slowed down slow times (slow <= 0 is 1). The
// target is taken as still since the previous step, so the spring's exact
// solution holds over any interval. The first step after Reset or after
// the value settled starts the spring at now: a target moved long after a
// rest is chased, not reached at once. A settled value lands on target; s
// settles through Snap, which must be > 0 (critically damped springs
// only), or the value never settles.
func (c *Chase) Step(target float64, now time.Time, s Spring, slow float64) {
	if slow <= 0 {
		slow = 1
	}
	if c.at.IsZero() {
		c.at = now
	}
	dt := now.Sub(c.at)
	c.at = now
	if dt > 0 {
		s.From, s.To, s.Velocity = c.Pos, target, c.vel*slow
		tau := time.Duration(float64(dt) / slow)
		c.Pos, c.vel = s.valueAt(tau), s.velocityAt(tau)/slow
	}
	s.To = target
	if s.settled(c.Pos, c.vel*slow) {
		*c = Chase{Pos: target}
		return
	}
	c.On = true
}
