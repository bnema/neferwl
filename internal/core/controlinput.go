package core

import (
	"context"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// inputEvent is the common owner path for native and control input. Even
// stale input is activity, but admission prevents it becoming client input.
// Only admitted user input, never seat or device lifecycle, is signalled.
func (c *Core) inputEvent(ctx context.Context, ev ports.InputEvent, user bool) error {
	if err := c.securityCheckpoint(ctx); err != nil {
		return err
	}
	if err := c.userActivity(ctx); err != nil {
		return err
	}
	// Commands can backpressure: recheck after activity, before admission/binds.
	if err := c.securityCheckpoint(ctx); err != nil {
		return err
	}
	ev, admitted, lifecycle := c.admitInput(ev)
	if !admitted {
		return nil
	}
	if user && !lifecycle {
		c.signalUserInput(domain.UserInput{})
	}
	return c.handleInput(ctx, ev)
}

// signalUserInput reports non-control input without blocking the owner or
// changing idle notification timing.
func (c *Core) signalUserInput(input domain.UserInput) {
	if c.ch.UserInput == nil || c.protectionRequested() {
		return
	}
	last := &c.lastUserInput
	if input.Virtual {
		last = &c.lastVirtualInput
	}
	now := c.now()
	if now.Sub(*last) < ports.ActivityInterval {
		return
	}
	select {
	case c.ch.UserInput <- input:
		*last = now
	default:
	}
}
