package drm

import "time"

// armPacing refreshes the commit pacing deadlines using Run's reusable timers.
// A nil channel disables that wake in Run's select. Handling the wake and
// deciding whether to commit remain in Run.
func (o *Output) armPacing(enabled, dirty bool, vrrTimer, cursorTimer, stateTimer, gapTimer *time.Timer) (vrrOff, cursorDue, stateDue, gapDue <-chan time.Time) {
	// A composed screen that stopped changing still drops VRR on time.
	if enabled && o.vrrOn && !o.frame.pendingCommit() && !o.composedSince.IsZero() {
		vrrTimer.Reset(max(0, vrrHold-time.Since(o.composedSince)))
		vrrOff = vrrTimer.C
	} else {
		vrrTimer.Stop()
	}
	// A held cursor move commits alone if no frame comes in time.
	if enabled && !o.protected && o.cursorHeld && !o.frame.pendingCommit() {
		cursorTimer.Reset(max(0, cursorMinInterval-time.Since(o.lastFrame)))
		cursorDue = cursorTimer.C
	} else {
		cursorTimer.Stop()
	}
	// A deferred state change commits alone if no frame carried it.
	if enabled && !o.protected && !o.off && !o.stateAt.IsZero() && !o.frame.pendingCommit() {
		stateTimer.Reset(max(0, time.Until(o.stateAt)))
		stateDue = stateTimer.C
	} else {
		stateTimer.Stop()
	}
	// A game frame waiting out the VRR flip gap commits when it ends.
	if enabled && dirty && !o.frame.pendingCommit() && !o.flipGapUntil.IsZero() {
		gapTimer.Reset(max(0, time.Until(o.flipGapUntil)))
		gapDue = gapTimer.C
	} else {
		gapTimer.Stop()
	}
	return
}
