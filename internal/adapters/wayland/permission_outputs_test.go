package wayland

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	wlr "github.com/bnema/go-wayland-bindings/server/wlroutputmanagement"
	power "github.com/bnema/go-wayland-bindings/server/wlroutputpowermanagement"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

// getOutputPower asks mgr for a power object of output and returns its
// first event.
func getOutputPower(t *testing.T, c *wlturbo.Display, mgr, output uint32) (*eventProxy, [2]uint32) {
	t.Helper()
	id, p := newEventProxy(c)
	requestProtocol(t, c, mgr, power.ZwlrOutputPowerManagerV1RequestGetOutputPower, id, output)
	return p, p.next(t, c)
}

func powersOf(t *testing.T, s *Server) int {
	t.Helper()
	n := -1
	if !s.display.Do(func() { n = len(s.powers) }) {
		t.Fatal("display stopped")
	}
	return n
}

// zwlr_output_power_manager_v1 stays advertised to a client without
// CapOutputs; its power objects stay silent and untracked until a grant,
// which sends them the mode. A revocation fails the live ones.
func TestPermissionOutputPower(t *testing.T) {
	self := selfExe(t)
	s, _, _, _, dir := contentServerWith(t, Options{Permissions: permStore(t, permLine(self, domain.CapCapture))}, logging.For(context.Background(), "wayland"))
	c := protocolClient(t, s, dir)
	output := bindProtocol(t, c, "wl_output")
	registerProtocol(t, c, output)
	mgr := bindProtocol(t, c, "zwlr_output_power_manager_v1")
	registerProtocol(t, c, mgr)
	modeEv, failed := uint32(power.ZwlrOutputPowerV1EventMode), uint32(power.ZwlrOutputPowerV1EventFailed)

	id, allowed := newEventProxy(c)
	requestProtocol(t, c, mgr, power.ZwlrOutputPowerManagerV1RequestGetOutputPower, id, output)
	allowed.none(t, c)
	if n := powersOf(t, s); n != 0 {
		t.Fatalf("waiting object tracked: %d", n)
	}

	setPermissions(t, s, permStore(t, permLine(self, domain.CapOutputs)), true)
	if e := allowed.next(t, c); e != [2]uint32{modeEv, uint32(power.ZwlrOutputPowerV1ModeOn)} {
		t.Fatalf("granted object got %v, want mode on", e)
	}
	if n := powersOf(t, s); n != 1 {
		t.Fatalf("allowed object tracked %d times", n)
	}
	// A change that keeps the cap keeps the object.
	setPermissions(t, s, permStore(t, permLine(self, domain.CapOutputs|domain.CapCapture)), true)
	allowed.none(t, c)

	setPermissions(t, s, permStore(t, permLine(self, domain.CapCapture)), true)
	if e := allowed.next(t, c); e[0] != failed {
		t.Fatalf("revoked object got %v, want failed", e)
	}
	allowed.none(t, c)
	if n := powersOf(t, s); n != 0 {
		t.Fatalf("revoked object still tracked: %d", n)
	}
	// Failed objects are inert: core's power changes reach them no more.
	if !s.display.Do(func() { s.setOutputsOff(map[string]bool{testOutputs[0].Info.Name: true}) }) {
		t.Fatal("display stopped")
	}
	roundtripWithin(t, c, 2*time.Second)
	allowed.none(t, c)
}

// A configuration created before the grant went applies nothing after: it
// is cancelled and core never hears of it.
func TestPermissionOutputManagementRevokedConfiguration(t *testing.T) {
	s, c, id, head, _, serial := managementSetup(t)
	cfg := c.AllocateID()
	p := &managementEvents{events: make(chan [2]uint32, 8), client: c}
	p.SetID(cfg)
	registerWireProxy(c, p)
	requestProtocol(t, c, id, wlr.ZwlrOutputManagerV1RequestCreateConfiguration, cfg, serial)
	ch := c.AllocateID()
	registerProtocol(t, c, ch)
	requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestEnableHead, ch, head)
	roundtripWithin(t, c, 2*time.Second)
	setPermissions(t, s, permStore(t, permLine(selfExe(t), domain.CapCapture)), true)
	waitManagementEvent(t, c, p.events, wlr.ZwlrOutputConfigurationV1EventCancelled)
	requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestApply)
	expectProtocolError(t, c, cfg, uint32(wlr.ZwlrOutputConfigurationV1ErrorAlreadyUsed))
	if !s.display.Do(func() {
		if len(s.outputReplies) != 0 {
			t.Errorf("revoked configuration sent to core: %d pending", len(s.outputReplies))
		}
	}) {
		t.Fatal("display stopped")
	}
}

func TestPermissionRetainedOutputConfiguration(t *testing.T) {
	for _, name := range []string{"stop then revoke", "submit before watcher"} {
		t.Run(name, func(t *testing.T) {
			s, c, manager, head, _, serial := managementSetup(t)
			cfg, p := newEventProxy(c)
			requestProtocol(t, c, manager, wlr.ZwlrOutputManagerV1RequestCreateConfiguration, cfg, serial)
			requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestDisableHead, head)
			roundtrip(t, c)
			if name == "stop then revoke" {
				requestProtocol(t, c, manager, wlr.ZwlrOutputManagerV1RequestStop)
				if got := p.next(t, c)[0]; got != uint32(wlr.ZwlrOutputConfigurationV1EventCancelled) {
					t.Fatalf("stop sent %d, want cancelled", got)
				}
				setPermissions(t, s, permStore(t, ""), true)
				requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestApply)
				expectProtocolError(t, c, cfg, uint32(wlr.ZwlrOutputConfigurationV1ErrorAlreadyUsed))
				return
			}
			setPermissions(t, s, permStore(t, ""), false)
			requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestApply)
			if got := p.next(t, c)[0]; got != uint32(wlr.ZwlrOutputConfigurationV1EventCancelled) {
				t.Fatalf("submit sent %d, want cancelled", got)
			}
		})
	}
}

// A grant that expires revokes like a reload: once the store serves the
// policy without it, the revalidator finishes the manager.
func TestPermissionOutputManagementExpiry(t *testing.T) {
	self := selfExe(t)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	s, _, _, _, dir := outputTestServer(t)
	setPermissions(t, s, permStore(t, self+" outputs until="+until.Format(time.RFC3339)+"\n"), false)
	clk := portsmocks.NewMockClock(t)
	var now atomic.Pointer[time.Time]
	clk.EXPECT().Now().RunAndReturn(func() time.Time { return *now.Load() }).Maybe()
	before, after := until.Add(-time.Minute), until.Add(time.Minute)
	now.Store(&before)
	if !s.display.Do(func() { s.clock = clk }) {
		t.Fatal("display stopped")
	}
	c := protocolClient(t, s, dir)
	g := outputManagementGate
	p := bindGated(t, c, g)
	if got := opcodes(p); slices.Contains(got, g.finished) {
		t.Fatalf("bind before the expiry got %v", got)
	}
	now.Store(&after)
	if !s.display.Do(s.onPermissionsChanged) {
		t.Fatal("display stopped")
	}
	roundtripWithin(t, c, 2*time.Second)
	if got := opcodes(p); !slices.Equal(got, []uint32{g.finished}) {
		t.Fatalf("expired manager got %v, want only finished", got)
	}
	if n := listedOn(t, s, g); n != 0 {
		t.Fatalf("expired manager still listed: %d", n)
	}
}

func TestPermissionOutputPowerSetMode(t *testing.T) {
	grant := permStore(t, permLine(selfExe(t), domain.CapOutputs))
	deny := permStore(t, "")
	for _, name := range []string{"denied at creation", "revoked by watcher", "policy swap before watcher"} {
		t.Run(name, func(t *testing.T) {
			initial := grant
			if name == "denied at creation" {
				initial = deny
			}
			s, events, _, _, dir := contentServerWith(t, Options{Permissions: initial}, logging.For(context.Background(), "wayland"))
			c := protocolClient(t, s, dir)
			output := bindProtocol(t, c, "wl_output")
			registerProtocol(t, c, output)
			mgr := bindProtocol(t, c, "zwlr_output_power_manager_v1")
			registerProtocol(t, c, mgr)
			id, p := newEventProxy(c)
			requestProtocol(t, c, mgr, power.ZwlrOutputPowerManagerV1RequestGetOutputPower, id, output)
			if initial == deny {
				p.none(t, c) // waiting: silent
			} else if e := p.next(t, c); e[0] != uint32(power.ZwlrOutputPowerV1EventMode) {
				t.Fatalf("initial event %v, want mode", e)
			}
			if initial == grant {
				notify := name == "revoked by watcher"
				setPermissions(t, s, deny, notify)
				if notify && p.next(t, c)[0] != uint32(power.ZwlrOutputPowerV1EventFailed) {
					t.Fatal("watcher did not fail the power object")
				}
			}
			requestProtocol(t, c, p.ID(), power.ZwlrOutputPowerV1RequestSetMode, uint32(power.ZwlrOutputPowerV1ModeOff))
			requestProtocol(t, c, p.ID(), power.ZwlrOutputPowerV1RequestSetMode, uint32(99))
			p.none(t, c)
			for len(events) > 0 {
				if ev, ok := (<-events).(ports.OutputPower); ok {
					t.Fatalf("unauthorized output power request: %v", ev)
				}
			}
		})
	}
}

func TestOutputNotificationsCheckCurrentPermission(t *testing.T) {
	for _, shape := range []string{"policy swap", "grant expiry"} {
		t.Run(shape, func(t *testing.T) {
			until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
			grant := permStore(t, selfExe(t)+" outputs until="+until.Format(time.RFC3339)+"\n")
			s, _, _, _, dir := contentServerWith(t, Options{Permissions: grant}, logging.For(context.Background(), "wayland"))
			now := until.Add(-time.Minute)
			clk := portsmocks.NewMockClock(t)
			clk.EXPECT().Now().RunAndReturn(func() time.Time { return now }).Maybe()
			var generation uint64
			onDisplay(t, s, func() {
				s.clock = clk
				generation = s.permissionGeneration
				s.setOutputHeads(testHead())
			})
			c := protocolClient(t, s, dir)
			output := bindProtocol(t, c, "wl_output")
			registerProtocol(t, c, output)
			powerManager := bindProtocol(t, c, "zwlr_output_power_manager_v1")
			p, e := getOutputPower(t, c, powerManager, output)
			if e[0] != uint32(power.ZwlrOutputPowerV1EventMode) {
				t.Fatalf("initial power event: %v", e)
			}
			g := outputManagementGate
			m := bindGated(t, c, g)
			if got := opcodes(m); !slices.Contains(got, g.announce) {
				t.Fatalf("missing initial head: %v", got)
			}
			policy := grant.Policy()
			if shape == "policy swap" {
				setPermissions(t, s, permStore(t, ""), false)
			}
			onDisplay(t, s, func() {
				if shape == "grant expiry" {
					now = until.Add(time.Minute)
				}
				s.setOutputHeads(domain.OutputHeads{})
				s.setOutputsOff(map[string]bool{testOutputs[0].Info.Name: true})
				if s.permissionGeneration != generation || (shape == "grant expiry" && s.permissions.Policy() != policy) {
					t.Error("did not exercise send-time revocation")
				}
			})
			roundtrip(t, c)
			if got := opcodes(m); !slices.Equal(got, []uint32{g.finished}) {
				t.Errorf("manager events %v, want only finished", got)
			}
			if got := opcodes(p); !slices.Equal(got, []uint32{uint32(power.ZwlrOutputPowerV1EventFailed)}) {
				t.Errorf("power events %v, want only failed", got)
			}
			if listedOn(t, s, g) != 0 || powersOf(t, s) != 0 {
				t.Error("revoked output resources still tracked")
			}
		})
	}
}

func TestOutputConfigurationReportsAdmittedResultAfterRevocation(t *testing.T) {
	for _, result := range []struct {
		name string
		err  error
		want uint32
	}{
		{"success", nil, wlr.ZwlrOutputConfigurationV1EventSucceeded},
		{"failure", errors.New("apply failed"), wlr.ZwlrOutputConfigurationV1EventFailed},
	} {
		t.Run(result.name, func(t *testing.T) {
			s, _, applies, replies, dir := outputTestServer(t)
			onDisplay(t, s, func() { s.setOutputHeads(testHead()) })
			c := protocolClient(t, s, dir)
			g := outputManagementGate
			m := bindGated(t, c, g)
			var head, serial uint32
			for len(m.events) > 0 {
				e := <-m.events
				switch e[0] {
				case wlr.ZwlrOutputManagerV1EventHead:
					head = e[1]
				case wlr.ZwlrOutputManagerV1EventDone:
					serial = e[1]
				}
			}
			if head == 0 || serial == 0 {
				t.Fatal("missing head or serial")
			}
			cfg, p := newEventProxy(c)
			requestProtocol(t, c, m.ID(), wlr.ZwlrOutputManagerV1RequestCreateConfiguration, cfg, serial)
			requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestDisableHead, head)
			requestProtocol(t, c, cfg, wlr.ZwlrOutputConfigurationV1RequestApply)
			roundtrip(t, c)
			var request domain.OutputApply
			select {
			case request = <-applies:
			default:
				t.Fatal("configuration not submitted to core")
			}
			setPermissions(t, s, permStore(t, ""), true)
			roundtrip(t, c)
			if got := opcodes(m); !slices.Equal(got, []uint32{g.finished}) {
				t.Fatalf("manager events %v, want only finished", got)
			}
			p.none(t, c)
			replies <- domain.OutputApplied{ID: request.ID, Err: result.err}
			if got := p.next(t, c)[0]; got != result.want {
				t.Errorf("configuration event %d, want %d", got, result.want)
			}
			p.none(t, c)
		})
	}
}
