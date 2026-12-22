package core

import (
	"context"
	"time"
)

// outputResetOff is how long reset-outputs keeps the displays off. Scenes are
// latest wins, so an off and on pair without a delay would be lost; a monitor
// that stayed black also needs to see its signal go away.
const outputResetOff = time.Second

// outputReset is the running reset-outputs cycle; the zero value is none.
// A security epoch change does not stop it: the displays must come back on.
type outputReset struct {
	timerC    <-chan time.Time
	timerStop func() bool
}

// resetOutputs turns the physical outputs off and, after outputResetOff, on
// again. The off phase lives in the scenes only (sceneOff): clients see no
// power change and windows are not suspended. An output a client had turned
// off ends on. A running cycle is left alone.
func (c *Core) resetOutputs(ctx context.Context) error {
	if c.reset.timerC != nil {
		return nil
	}
	c.reset.timerC, c.reset.timerStop = newTimer(c.opts.Clock, outputResetOff)
	// A display unplugged while off (deep sleep) reconnects on too.
	clear(c.offGone)
	woken := false
	for _, sc := range c.screens {
		if sc.off && !sc.info.Virtual {
			sc.off, woken = false, true
		}
	}
	// A stranded workspace waited for this home to power on.
	if woken {
		if err := c.workspaceVisible(ctx, false); err != nil {
			return err
		}
	}
	return c.publish(ctx)
}

// sceneOff reports whether sc's scene turns its display off: a client did, or
// a reset cycle is in its off phase. Virtual outputs are not cycled.
func (c *Core) sceneOff(sc *screen) bool {
	return sc.off || c.reset.timerC != nil && !sc.info.Virtual
}

func (c *Core) stopOutputReset() {
	if c.reset.timerStop != nil {
		c.reset.timerStop()
	}
	c.reset = outputReset{}
}
