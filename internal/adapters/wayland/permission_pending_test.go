package wayland

import (
	"slices"
	"testing"
	"time"

	"bnema.dev/purego-libwayland/server"
	extlist "github.com/bnema/go-wayland-bindings/server/extforeigntoplevellist"
	"github.com/bnema/go-wayland-bindings/server/virtualkeyboard"
	power "github.com/bnema/go-wayland-bindings/server/wlroutputpowermanagement"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

func pendingOn(t *testing.T, s *Server) int {
	t.Helper()
	n := -1
	if !s.display.Do(func() { n = len(s.pendingGrants) }) {
		t.Fatal("display stopped")
	}
	return n
}

// A pass reuses one check per client, but not across a policy change: a
// grant withdrawn during the pass is not used.
func TestPermissionPassRechecksChangedPolicy(t *testing.T) {
	self := selfExe(t)
	g := gatedManagers[1] // ext_foreign_toplevel_list_v1
	s, c := gateServer(t, g, permLine(self, domain.CapCapture))
	bindGated(t, c, g)
	granted, withdrawn := permStore(t, permLine(self, g.cap)), permStore(t, permLine(self, domain.CapCapture))
	var first, second bool
	if !s.display.Do(func() {
		var client server.Client
		for p := range s.pendingGrants {
			client = p.client
		}
		s.permissionPass = ^uint64(0)
		s.permissions = granted
		first = s.mayUse(client, g.cap)
		s.permissions = withdrawn
		second = s.mayUse(client, g.cap)
		s.permissionPass = 0
	}) {
		t.Fatal("display stopped")
	}
	if !first || second {
		t.Fatalf("granted %v then withdrawn %v, want true then false", first, second)
	}
}

// A list stopped while it waits leaves the pending set and never
// activates.
func TestStoppedWaitingListForgotten(t *testing.T) {
	self := selfExe(t)
	g := gatedManagers[1]
	s, c := gateServer(t, g, permLine(self, domain.CapCapture))
	p := bindGated(t, c, g)
	if n := pendingOn(t, s); n != 1 {
		t.Fatalf("pending %d, want 1", n)
	}
	requestProtocol(t, c, p.ID(), extlist.ExtForeignToplevelListV1RequestStop)
	roundtripWithin(t, c, 2*time.Second)
	if got := opcodes(p); !slices.Equal(got, []uint32{g.finished}) {
		t.Fatalf("stopped list got %v, want finished", got)
	}
	if n := pendingOn(t, s); n != 0 {
		t.Fatalf("stopped list still pending: %d", n)
	}
	setPermissions(t, s, permStore(t, permLine(self, g.cap)), true)
	roundtripWithin(t, c, 2*time.Second)
	if got := opcodes(p); len(got) != 0 || listedOn(t, s, g) != 0 {
		t.Fatalf("stopped list activated: %v", got)
	}
}

// A power object waiting for a grant fails if its output went, even when
// another output of that name came back.
func TestWaitingOutputPowerReplugFails(t *testing.T) {
	self := selfExe(t)
	s, _, _, dir := lifecycleServer(t)
	setPermissions(t, s, permStore(t, permLine(self, domain.CapCapture)), false)
	c := protocolClient(t, s, dir)
	output := bindProtocol(t, c, "wl_output")
	registerProtocol(t, c, output)
	mgr := bindProtocol(t, c, "zwlr_output_power_manager_v1")
	registerProtocol(t, c, mgr)
	id, p := newEventProxy(c)
	requestProtocol(t, c, mgr, power.ZwlrOutputPowerManagerV1RequestGetOutputPower, id, output)
	p.none(t, c)
	if !s.display.Do(func() {
		s.setOutputs(ports.SetOutputs{})
		s.setOutputs(ports.SetOutputs{Outputs: testOutputs, Focused: testOutputs[0].Info.Name})
	}) {
		t.Fatal("display stopped")
	}
	setPermissions(t, s, permStore(t, permLine(self, domain.CapOutputs)), true)
	if e := p.next(t, c); e[0] != uint32(power.ZwlrOutputPowerV1EventFailed) {
		t.Fatalf("replugged output's waiting object got %v, want failed", e)
	}
	if n := powersOf(t, s); n != 0 {
		t.Fatalf("failed object tracked: %d", n)
	}
}

// Waiting keyboards hold keymap text within the client budget, give it back
// when they die, and a release whose press came while waiting is dropped.
func TestWaitingKeyboardKeymapBudget(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapCapture))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	keymap := keymapText(t)
	sendVirtualKeymap(t, typer, kb, keymap)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer, target)
	held := func() (client, all int) {
		t.Helper()
		if !s.display.Do(func() {
			all = s.heldKeymaps
			for _, n := range s.heldKeymap {
				client += n
			}
		}) {
			t.Fatal("display stopped")
		}
		return client, all
	}
	if client, all := held(); client == 0 || client != all || client > maxHeldKeymapClient {
		t.Fatalf("held %d for the client, %d in all", client, all)
	}

	// More keyboards of the same client go over its budget: dropped.
	manager := bindProtocol(t, typer, "zwp_virtual_keyboard_manager_v1")
	registerProtocol(t, typer, manager)
	seat := bindProtocol(t, typer, "wl_seat")
	registerProtocol(t, typer, seat)
	big := keymap
	for len(big) < maxHeldKeymapClient/2 {
		big += "\n" + keymap
	}
	for range 3 {
		extra := typer.AllocateID()
		registerProtocol(t, typer, extra)
		requestProtocol(t, typer, manager, virtualkeyboard.ZwpVirtualKeyboardManagerV1RequestCreateVirtualKeyboard, seat, extra)
		sendVirtualKeymap(t, typer, extra, big)
	}
	roundtrip(t, typer, target)
	if client, _ := held(); client > maxHeldKeymapClient {
		t.Fatalf("client holds %d, over its budget %d", client, maxHeldKeymapClient)
	}

	swapPolicy(t, s, domain.CapKeyboard)
	if client, all := held(); client != 0 || all != 0 {
		t.Fatalf("activation kept %d/%d held bytes", client, all)
	}
	// The release of the press sent while waiting is dropped; a new press
	// and its release go through.
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(0))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(3), uint32(31), uint32(1))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(4), uint32(31), uint32(0))
	roundtrip(t, typer, target)
	if want := [][2]uint32{{31, 1}, {31, 0}}; !slices.Equal(proxy.keys, want) {
		t.Fatalf("keys %v, want %v", proxy.keys, want)
	}
	if n := pendingOn(t, s); n != 0 {
		t.Fatalf("pending after the grant: %d", n)
	}
}
