package wayland

import (
	"context"
	"time"

	"bnema.dev/purego-libwayland/server"
	"github.com/bnema/go-wayland-bindings/server/extidlenotify"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/go-wayland-bindings/server/wlroutputpowermanagement"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// Idle and output power. ext_idle_notifier_v1: each notification has its
// own timeout, restarted by user activity (ports.UserActivity from core,
// or Channels.IdleActivity from D-Bus clients); idle inhibitors, surfaces
// or D-Bus clients (Channels.IdleInhibited), hold every notification but
// input-idle ones.
// zwlr_output_power_v1: a client such as wlopm turns a display off or on;
// core decides and the scene carries it.

// idleNotification is one ext_idle_notification_v1.
type idleNotification struct {
	res     *extidlenotify.ExtIdleNotificationV1
	timeout time.Duration
	input   bool // get_input_idle_notification: ignores idle inhibitors
	idle    bool // idled sent, resumed not yet
	timer   ports.Timer
	gen     uint64 // bumped on stop: a firing timer of an older gen is stale
}

// outputPower is one zwlr_output_power_v1.
type outputPower struct {
	res    *wlroutputpowermanagement.ZwlrOutputPowerV1
	output string
}

func registerIdle(d *server.Display, s *Server) error {
	if err := extidlenotify.NewExtIdleNotifierV1Global(d, 2, func(c server.Client, v, id uint32) {
		_, _ = extidlenotify.NewExtIdleNotifierV1(c, int32(v), id, idleNotifier{s})
	}); err != nil {
		return err
	}
	if err := wlroutputpowermanagement.NewZwlrOutputPowerManagerV1Global(d, 1, func(c server.Client, v, id uint32) {
		_, _ = wlroutputpowermanagement.NewZwlrOutputPowerManagerV1(c, int32(v), id, powerManager{s})
	}); err != nil {
		return err
	}
	s.onPermissionWatch(s.revalidateOutputPowers)
	return nil
}

// revalidateOutputPowers fails every output power object whose client no
// longer holds CapOutputs after a policy change: like the object of a gone
// output, it is inert from then on. Display goroutine only
// (onPermissionWatch).
func (s *Server) revalidateOutputPowers() {
	kept := s.powers[:0]
	for _, p := range s.powers {
		if !p.res.Alive() {
			continue
		}
		if s.mayUse(p.res.Client(), domain.CapOutputs) {
			kept = append(kept, p)
			continue
		}
		p.fail()
	}
	clear(s.powers[len(kept):])
	s.powers = kept
}

type idleNotifier struct{ server *Server }

func (idleNotifier) Destroy(*extidlenotify.ExtIdleNotifierV1) {}

func (n idleNotifier) GetIdleNotification(r *extidlenotify.ExtIdleNotifierV1, id, timeout uint32, _ *wayland.Seat) {
	n.server.addIdle(r, id, timeout, false)
}

func (n idleNotifier) GetInputIdleNotification(r *extidlenotify.ExtIdleNotifierV1, id, timeout uint32, _ *wayland.Seat) {
	n.server.addIdle(r, id, timeout, true)
}

type idleNotificationHandler struct{}

func (idleNotificationHandler) Destroy(*extidlenotify.ExtIdleNotificationV1) {}

func (s *Server) addIdle(r *extidlenotify.ExtIdleNotifierV1, id, timeout uint32, input bool) {
	res, err := extidlenotify.NewExtIdleNotificationV1(r.Client(), r.Version(), id, idleNotificationHandler{})
	if err != nil {
		return
	}
	n := &idleNotification{res: res, timeout: time.Duration(timeout) * time.Millisecond, input: input}
	s.idleNotes = append(s.idleNotes, n)
	res.OnDestroy = func() {
		n.stop()
		for i, x := range s.idleNotes {
			if x == n {
				s.idleNotes = append(s.idleNotes[:i], s.idleNotes[i+1:]...)
				break
			}
		}
	}
	s.armIdle(n)
}

// idleHeld reports whether an idle inhibitor keeps n from firing.
func (s *Server) idleHeld(n *idleNotification) bool {
	return !n.input && s.inhibited()
}

// inhibited reports whether any idle inhibitor is in effect.
func (s *Server) inhibited() bool {
	return len(s.idleWindows) > 0 || s.busInhibited
}

// forwardBusIdle applies D-Bus idle inhibition and simulated activity on
// the display goroutine. A closed channel stops only its own forwarding.
func (s *Server) forwardBusIdle(ctx context.Context) {
	inhibited, activity := s.channels.IdleInhibited, s.channels.IdleActivity
	for inhibited != nil || activity != nil {
		var apply func()
		select {
		case <-ctx.Done():
			return
		case <-s.display.Stopped():
			return
		case on, ok := <-inhibited:
			if !ok {
				inhibited = nil
				continue
			}
			apply = func() {
				wasHeld := s.inhibited()
				s.busInhibited = on
				s.syncIdle(wasHeld)
			}
		case _, ok := <-activity:
			if !ok {
				activity = nil
				continue
			}
			apply = s.userActivity
		}
		if !s.display.Do(apply) {
			return
		}
	}
}

// armIdle restarts n's timer, unless an inhibitor holds it. The timer
// fires on the display goroutine.
func (s *Server) armIdle(n *idleNotification) {
	n.stop()
	if s.idleHeld(n) {
		return
	}
	gen := n.gen
	// Core reports activity at most once per ActivityInterval: a shorter
	// timeout would fire while the user is still typing.
	n.timer = s.clock.AfterFunc(max(n.timeout, ports.ActivityInterval), func() {
		s.display.Do(func() {
			// A timer stopped or replaced while it waited for Do is stale.
			if n.gen != gen || !n.res.Alive() || n.idle || s.idleHeld(n) {
				return
			}
			n.idle = true
			n.res.SendIdled()
		})
	})
}

func (n *idleNotification) stop() {
	n.gen++
	if n.timer != nil {
		n.timer.Stop()
		n.timer = nil
	}
}

// userActivity resumes idle notifications and restarts their timers.
func (s *Server) userActivity() {
	for _, n := range s.idleNotes {
		if n.idle {
			n.idle = false
			n.res.SendResumed()
		}
		s.armIdle(n)
	}
}

// syncIdle follows idle inhibitors: while one exists, inhibitable timers
// stop; once the last one goes, they start again from zero.
func (s *Server) syncIdle(wasHeld bool) {
	if held := s.inhibited(); held != wasHeld {
		for _, n := range s.idleNotes {
			if !n.input {
				s.armIdle(n)
			}
		}
	}
}

type powerManager struct{ server *Server }

func (powerManager) Destroy(*wlroutputpowermanagement.ZwlrOutputPowerManagerV1) {}

func (m powerManager) GetOutputPower(r *wlroutputpowermanagement.ZwlrOutputPowerManagerV1, id uint32, wl *wayland.Output) {
	s := m.server
	o := s.outputOf(wl)
	p := &outputPower{}
	res, err := wlroutputpowermanagement.NewZwlrOutputPowerV1(r.Client(), r.Version(), id, powerHandler{s, p})
	if err != nil {
		return
	}
	p.res = res
	if o == nil {
		// Unplugged or unknown output: the object is inert.
		res.SendFailed()
		return
	}
	name := o.name()
	activate := func() {
		if s.outputByNameExact(name) == nil {
			res.SendFailed() // the output went while it waited
			return
		}
		p.output = name
		s.powers = append(s.powers, p)
		res.OnDestroy = func() {
			for i, x := range s.powers {
				if x == p {
					s.powers = append(s.powers[:i], s.powers[i+1:]...)
					break
				}
			}
		}
		res.SendMode(powerMode(!s.outputsOff[p.output]))
	}
	if !s.mayUse(r.Client(), domain.CapOutputs) {
		// A client without CapOutputs (mayUse, permission.go): silent
		// and inert until a grant.
		res.OnDestroy = s.deferGrant(r.Client(), domain.CapOutputs, activate)
		return
	}
	activate()
}

type powerHandler struct {
	server *Server
	p      *outputPower
}

func (powerHandler) Destroy(*wlroutputpowermanagement.ZwlrOutputPowerV1) {}

func (h powerHandler) SetMode(r *wlroutputpowermanagement.ZwlrOutputPowerV1, mode uint32) {
	if h.p.output == "" || !h.server.mayUseCached(r.Client(), domain.CapOutputs) {
		return
	}
	if mode != uint32(wlroutputpowermanagement.ZwlrOutputPowerV1ModeOff) && mode != uint32(wlroutputpowermanagement.ZwlrOutputPowerV1ModeOn) {
		r.PostError(uint32(wlroutputpowermanagement.ZwlrOutputPowerV1ErrorInvalidMode), "invalid mode")
		return
	}
	h.server.emit(ports.OutputPower{Output: h.p.output, On: mode == uint32(wlroutputpowermanagement.ZwlrOutputPowerV1ModeOn)})
}

func powerMode(on bool) uint32 {
	if on {
		return uint32(wlroutputpowermanagement.ZwlrOutputPowerV1ModeOn)
	}
	return uint32(wlroutputpowermanagement.ZwlrOutputPowerV1ModeOff)
}

// fail makes the object inert; the caller removes it from the live list.
func (p *outputPower) fail() {
	p.res.SendFailed()
	p.res.OnDestroy = nil
	p.output = ""
}

// setOutputsOff applies core's power state: each object of an output
// whose mode changed hears it; objects of gone outputs fail.
func (s *Server) setOutputsOff(off map[string]bool) {
	names := map[string]bool{}
	for _, o := range s.outputs {
		names[o.name()] = true
	}
	kept := s.powers[:0]
	for _, p := range s.powers {
		if !p.res.Alive() {
			continue
		}
		if !names[p.output] || !s.mayUseCached(p.res.Client(), domain.CapOutputs) {
			// Failed objects are inert, even if an output of that name
			// comes back.
			p.fail()
			continue
		}
		if off[p.output] != s.outputsOff[p.output] {
			p.res.SendMode(powerMode(!off[p.output]))
		}
		kept = append(kept, p)
	}
	clear(s.powers[len(kept):])
	s.powers = kept
	s.outputsOff = off
}
