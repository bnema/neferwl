package core

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// maxControlWaits caps the pending control waits: a request that would add
// a wait past it is refused with busy before it runs. Requests that add no
// wait, and quit, always pass.
const maxControlWaits = 64

// waitsFull reports whether one more pending wait would exceed the cap.
func (c *Core) waitsFull() bool { return len(c.controlWaits)+len(c.outputWaits) >= maxControlWaits }

// addsWait reports whether a request with this completion waits past its
// own pass (waitControl queues it).
func addsWait(level domain.WaitLevel, until *domain.Until, shots []domain.ShotRequest) bool {
	return level > domain.WaitCommitted || until != nil || len(shots) > 0
}

// control runs on the owner, just like input.
func (c *Core) control(ctx context.Context, r ports.ControlRequest) error {
	switch r := r.(type) {
	case ports.ControlOutput:
		return c.controlOutput(ctx, r)
	case ports.ControlDo:
		return c.controlDo(ctx, r)
	case ports.ControlQuery:
		c.controlQuery(r)
	case ports.ControlInject:
		return c.controlInject(ctx, r)
	case ports.ControlCapture:
		return c.controlCapture(ctx, r)
	case ports.ControlClosed:
		c.dropConnWaits(r.Conn)
	}
	return nil
}

func (c *Core) controlDo(ctx context.Context, r ports.ControlDo) error {
	// A "do" runs a bind chain: every action must be known before any runs.
	segments := domain.SplitActions(r.Action)
	// The chain needs every cap of its actions: spawning needs more than act.
	// "none" needs none, so a lone shot needs only capture (checked in
	// controlShots); a none without a shot still needs act.
	var need domain.Caps
	for _, seg := range segments {
		need |= domain.ActionCaps(seg)
	}
	if need == 0 && len(r.Shots) == 0 {
		need = domain.CapAct
	}
	if r.Caps&need != need {
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrForbidden})
		return nil
	}
	if len(segments) == 0 {
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrUnknownCommand})
		return nil
	}
	// Unknown commands win over bad arguments, wherever they are.
	bad := chainOrder(segments) != nil
	for _, seg := range segments {
		spec, ok := domain.LookupCommand(seg)
		if !ok || (spec.Kind != domain.CommandAction && spec.Kind != domain.CommandActionArg) {
			controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrUnknownCommand})
			return nil
		}
		if strings.HasPrefix(seg, "mode ") {
			name, ok := ModeArg(Action(seg))
			bad = bad || !ok || !c.hasMode(name)
		} else {
			bad = bad || validAction(Action(seg), nil) != nil
		}
	}
	targeted := r.Target != "" || r.TargetID != 0
	if bad || r.Target != "" && r.TargetID != 0 || targeted && (len(segments) != 1 || !targetAllowed(Action(segments[0]))) {
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrBadRequest})
		return nil
	}
	// Only a lone quit runs on a locked session: session rm needs it.
	// Protected input runs only reset-outputs, from physical keys
	// (lockedReset); control refuses it too.
	// A locked desktop refuses even quit: its reply would carry state.
	quit := slices.Contains(segments, string(ActionQuit))
	loneQuit := len(segments) == 1 && quit
	if (!loneQuit || c.opts.SessionKind == domain.KindDesktop) && c.protectionRequested() {
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrLocked})
		return nil
	}
	// After the lock check: a locked session tells nothing about targets.
	// Mark and ID targets both match only the windows state.windows shows.
	target := r.TargetID
	if targeted {
		if r.Target != "" {
			target = c.markHolder(r.Target)
		}
		if target == 0 || !c.stateWindowTarget(target) {
			controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrNoTarget})
			return nil
		}
	}
	shots, code := c.controlShots(r.Shots, r.Caps)
	if code != "" {
		controlReply(r.Reply, ports.ControlReply{Err: code})
		return nil
	}
	if !quit && addsWait(r.Wait, r.Until, shots) && c.waitsFull() {
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrBusy})
		return nil
	}
	before := c.state()
	baseline := c.sceneSeqs()
	c.bindCombo, c.bindSource = "", domain.BindSourceControl
	c.spawnBarred = r.Caps&domain.CapAdmin == 0
	defer func() { c.spawnBarred = false }()
	var err error
	if target != 0 {
		err = c.runTargeted(ctx, target, Action(segments[0]))
	} else {
		err = c.runBind(ctx, Action(strings.Join(segments, "; ")))
	}
	if quit {
		// There is no subsequent settle/present pass after ErrQuit.
		c.publishState()
		now := c.state()
		controlReply(r.Reply, ports.ControlReply{Done: domain.WaitCommitted, Rev: c.rev, State: now, Diff: domain.DiffState(before, now)})
		return err
	}
	c.waitControl(before, baseline, r.Wait, r.Until, r.Timeout, r.Reply, shots, r.Conn)
	return err
}

// stateWindowTarget matches the mapped workspace windows on named outputs
// that state.windows exposes. The outputless placeholder retains its windows.
func (c *Core) stateWindowTarget(id WindowID) bool {
	if c.windows.lookup(id).client.ID == 0 {
		return false
	}
	s, _ := c.screenOf(id)
	return s != nil && s.name() != ""
}

func (c *Core) controlQuery(r ports.ControlQuery) {
	switch {
	case r.Caps&domain.CapRead == 0:
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrForbidden})
	case c.opts.SessionKind == domain.KindDesktop && c.protectionRequested():
		// A locked desktop answers no read, not even the title-free state.
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrLocked})
	case r.What != "state":
		controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrBadRequest})
	default:
		// State contains no window titles, including while protected.
		c.publishState()
		controlReply(r.Reply, ports.ControlReply{State: c.state(), Rev: c.rev, Done: domain.WaitCommitted})
	}
}

func (c *Core) controlInject(ctx context.Context, r ports.ControlInject) error {
	refuse := func(code string) {
		controlAdmission(r.Admission, code)
		controlReply(r.Reply, ports.ControlReply{Err: code})
	}
	if r.Caps&domain.CapInput == 0 {
		refuse(ports.ControlErrForbidden)
		return nil
	}
	if c.protectionRequested() {
		refuse(ports.ControlErrLocked)
		return nil
	}
	shots, code := c.controlShots(r.Shots, r.Caps)
	if code != "" {
		refuse(code)
		return nil
	}
	if addsWait(r.Wait, r.Until, shots) && c.waitsFull() {
		refuse(ports.ControlErrBusy)
		return nil
	}
	controlAdmission(r.Admission, "")
	before, baseline := c.state(), c.sceneSeqs()
	for _, ev := range r.Events {
		if err := c.inputEvent(ctx, ev, false); err != nil {
			// The batch stops here: answer it so the client does not hang.
			if errors.Is(err, errSecurityChanged) || c.protectionRequested() {
				controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrLocked})
			} else {
				c.publishState()
				now := c.state()
				controlReply(r.Reply, ports.ControlReply{Done: domain.WaitCommitted, Rev: c.rev, State: now, Diff: domain.DiffState(before, now)})
			}
			return err
		}
		// An epoch transition during a batch must not route later events
		// to lock surfaces, even if their stamps match the new epoch.
		if c.protectionRequested() {
			controlReply(r.Reply, ports.ControlReply{Err: ports.ControlErrLocked})
			return nil
		}
	}
	c.waitControl(before, baseline, r.Wait, r.Until, r.Timeout, r.Reply, shots, r.Conn)
	return nil
}

func controlReply(ch chan<- ports.ControlReply, reply ports.ControlReply) {
	select {
	case ch <- reply:
	default:
	}
}

// controlShots validates before execution and expands all-output selectors in
// snapshot order. Caller-supplied sequence values are never trusted.
func (c *Core) controlShots(requests []domain.ShotRequest, caps domain.Caps) ([]domain.ShotRequest, string) {
	if len(requests) == 0 {
		return nil, ""
	}
	if caps&domain.CapCapture == 0 {
		return nil, ports.ControlErrForbidden
	}
	if c.protectionRequested() {
		return nil, ports.ControlErrLocked
	}
	var shots []domain.ShotRequest
	for _, q := range requests {
		found := false
		// The screens in state order, without building the state.
		for _, sc := range c.screens {
			if name := sc.name(); name != "" && (q.Output == "" || q.Output == name) {
				shots = append(shots, domain.ShotRequest{Output: name, Raw: q.Raw})
				found = true
			}
		}
		if !found {
			return nil, ports.ControlErrBadRequest
		}
	}
	return shots, ""
}

func controlAdmission(ch chan<- ports.ControlAdmission, code string) {
	select {
	case ch <- ports.ControlAdmission{Err: code}:
	default:
	}
}
