package wayland

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/virtualkeyboard"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// virtualTyper binds a virtual keyboard on its own connection, as wtype does.
func virtualTyper(t *testing.T, s *Server, dir string) (*wlturbo.Display, uint32) {
	t.Helper()
	c := protocolClient(t, s, dir)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	manager := bindProtocol(t, c, "zwp_virtual_keyboard_manager_v1")
	registerProtocol(t, c, manager)
	kb := c.AllocateID()
	registerProtocol(t, c, kb)
	requestProtocol(t, c, manager, virtualkeyboard.ZwpVirtualKeyboardManagerV1RequestCreateVirtualKeyboard, seat, kb)
	return c, kb
}

func sendVirtualKeymap(t *testing.T, c *wlturbo.Display, kb uint32, keymap string) {
	t.Helper()
	fd, size, err := keymapFile(keymap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := wireRequest(c, kb, uint16(virtualkeyboard.ZwpVirtualKeyboardV1RequestKeymap), []int{fd}, uint32(wayland.KeyboardKeymapFormatXkbV1), size); err != nil {
		t.Fatal(err)
	}
}

// Virtual keys reach the focused client under the virtual keymap; the next
// real key switches it back to the seat keymap.
func TestVirtualKeyboardTypesIntoFocus(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target := protocolClient(t, s, dir)
	seat := bindProtocol(t, target, "wl_seat")
	registerProtocol(t, target, seat)
	proxy := &eventsProxy{}
	proxy.SetID(target.AllocateID())
	registerWireProxy(target, proxy)
	requestProtocol(t, target, seat, wayland.SeatRequestGetKeyboard, proxy.ID())
	w := toplevelMapper(t, target, events)()
	commands <- ports.FocusWindow{ID: w.ID}
	waitFocus(t, s, commands, w.ID)
	if err := target.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	proxy.opcodes, proxy.keymaps = nil, nil

	typer, kb := virtualTyper(t, s, dir)
	virtual := strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap  ", 1)
	sendVirtualKeymap(t, typer, kb, virtual)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(0))
	if err := typer.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	if err := target.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	want := []uint16{uint16(wayland.KeyboardEventKeymap), uint16(wayland.KeyboardEventModifiers), uint16(wayland.KeyboardEventKey), uint16(wayland.KeyboardEventKey)}
	if !slices.Equal(proxy.opcodes, want) {
		t.Fatalf("virtual events %v, want %v", proxy.opcodes, want)
	}
	if len(proxy.keymaps) != 1 || proxy.keymaps[0] != virtual {
		t.Fatal("focused client did not get the virtual keymap")
	}

	proxy.opcodes, proxy.keymaps = nil, nil
	commands <- ports.ForwardKey{ID: w.ID, Key: ports.KeyEvent{Keycode: 30, Pressed: true, Time: 3 * time.Millisecond}}
	dispatchUntil(t, target, func() bool { return slices.Contains(proxy.opcodes, uint16(wayland.KeyboardEventKey)) })
	want = []uint16{uint16(wayland.KeyboardEventKeymap), uint16(wayland.KeyboardEventModifiers), uint16(wayland.KeyboardEventKey)}
	if !slices.Equal(proxy.opcodes, want) {
		t.Fatalf("real key events %v, want %v", proxy.opcodes, want)
	}
	if len(proxy.keymaps) != 1 || proxy.keymaps[0] != keymapText(t) {
		t.Fatal("seat keymap not restored")
	}
}

// focusedTarget maps a focused toplevel with one keyboard and returns its
// connection and recorder, drained of setup events.
func focusedTarget(t *testing.T, s *Server, events chan ports.ClientEvent, commands chan ports.ClientCommand, dir string) (*wlturbo.Display, *eventsProxy) {
	t.Helper()
	target := protocolClient(t, s, dir)
	seat := bindProtocol(t, target, "wl_seat")
	registerProtocol(t, target, seat)
	proxy := &eventsProxy{}
	proxy.SetID(target.AllocateID())
	registerWireProxy(target, proxy)
	requestProtocol(t, target, seat, wayland.SeatRequestGetKeyboard, proxy.ID())
	w := toplevelMapper(t, target, events)()
	commands <- ports.FocusWindow{ID: w.ID}
	waitFocus(t, s, commands, w.ID)
	if err := target.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	proxy.opcodes, proxy.keymaps = nil, nil
	return target, proxy
}

func roundtrip(t *testing.T, cs ...*wlturbo.Display) {
	t.Helper()
	for _, c := range cs {
		if err := c.Roundtrip(); err != nil {
			t.Fatal(err)
		}
	}
}

// A typer dying mid-key releases the key and restores the seat keymap.
func TestVirtualKeyboardDisconnectReleases(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap  ", 1))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestModifiers, uint32(1), uint32(0), uint32(0), uint32(0))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer)
	_ = typer.Close()
	dispatchUntil(t, target, func() bool { return len(proxy.keymaps) >= 2 })
	roundtrip(t, target)
	k, m := uint16(wayland.KeyboardEventKeymap), uint16(wayland.KeyboardEventModifiers)
	key := uint16(wayland.KeyboardEventKey)
	// The Modifiers request comes after the switch's own modifiers event.
	want := []uint16{k, m, m, key, key, k, m}
	if !slices.Equal(proxy.opcodes, want) {
		t.Fatalf("events %v, want %v", proxy.opcodes, want)
	}
	if proxy.keymaps[1] != keymapText(t) {
		t.Fatal("seat keymap not restored")
	}
}

// A keyboard created while a typer owns the keymap starts with it; a
// malformed keymap is ignored and the last good one stays.
func TestVirtualKeymapLateKeyboardAndRejected(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, _ := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	virtual := strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap  ", 1)
	sendVirtualKeymap(t, typer, kb, virtual)
	sendVirtualKeymap(t, typer, kb, "not a keymap")
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer, target)
	seat := bindProtocol(t, target, "wl_seat")
	registerProtocol(t, target, seat)
	late := &eventsProxy{}
	late.SetID(target.AllocateID())
	registerWireProxy(target, late)
	requestProtocol(t, target, seat, wayland.SeatRequestGetKeyboard, late.ID())
	roundtrip(t, target)
	if len(late.keymaps) != 1 || late.keymaps[0] != virtual {
		t.Fatal("late keyboard did not get the virtual keymap")
	}
}

func TestVirtualKeyBeforeKeymap(t *testing.T) {
	s, _, _, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	typer, kb := virtualTyper(t, s, dir)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	expectProtocolError(t, typer, kb, uint32(virtualkeyboard.ZwpVirtualKeyboardV1ErrorNoKeymap))
}

// A virtual keyboard with the seat keymap (dictation tools, wtype) sends
// no keymap to clients: only its keys, then no keymap on the switch back.
func TestVirtualKeyboardSameKeymapNotResent(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	for i := range 2 { // one typer per use, like a dictation app
		typer, kb := virtualTyper(t, s, dir)
		sendVirtualKeymap(t, typer, kb, keymapText(t))
		requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
		requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(0))
		roundtrip(t, typer, target)
		_ = typer.Close()
		// Each typer sends modifiers on switch-in and restores the seat's
		// modifiers on disconnect. Keys are already delivered above, so only
		// the second modifiers event proves this disconnect was processed.
		dispatchUntil(t, target, func() bool {
			modifiers := 0
			for _, op := range proxy.opcodes {
				if op == uint16(wayland.KeyboardEventModifiers) {
					modifiers++
				}
			}
			return modifiers == 2*(i+1)
		})
	}
	roundtrip(t, target)
	if len(proxy.keymaps) != 0 {
		t.Fatalf("%d keymaps sent for a virtual keyboard with the seat keymap", len(proxy.keymaps))
	}
	keys := 0
	for _, o := range proxy.opcodes {
		if o == uint16(wayland.KeyboardEventKey) {
			keys++
		}
	}
	if keys != 4 {
		t.Fatalf("keys %d, want 4 (events %v)", keys, proxy.opcodes)
	}
}

// A virtual keyboard with the seat keymap types without the seat's
// modifiers: its switch sends its own (none), and the seat's come back
// with the next real key.
func TestVirtualKeyboardSameKeymapOwnModifiers(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	const capsLocked = 2
	set := make(chan struct{})
	s.display.Do(func() { s.seat.modState = domain.ModState{Locked: capsLocked}; close(set) })
	<-set
	proxy.locked = nil
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, keymapText(t))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer, target)
	m, key := uint16(wayland.KeyboardEventModifiers), uint16(wayland.KeyboardEventKey)
	if !slices.Equal(proxy.opcodes, []uint16{m, key}) || !slices.Equal(proxy.locked, []uint32{0}) {
		t.Fatalf("events %v locked %v, want modifiers with nothing locked, then the key", proxy.opcodes, proxy.locked)
	}
}

// A virtual keymap that differs from the seat's is sent on switch, on
// update while it owns the keyboards, and the seat's again on switch back.
func TestVirtualKeyboardOtherKeymapSent(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	first := strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap  ", 1)
	second := strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap   ", 1)
	sendVirtualKeymap(t, typer, kb, first)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	sendVirtualKeymap(t, typer, kb, second)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(0))
	roundtrip(t, typer, target)
	_ = typer.Close()
	dispatchUntil(t, target, func() bool { return len(proxy.keymaps) >= 3 })
	roundtrip(t, target)
	if !slices.Equal(proxy.keymaps, []string{first, second, keymapText(t)}) {
		t.Fatalf("keymaps %d, want virtual, updated virtual, seat", len(proxy.keymaps))
	}
}

// smallKeymap is a dictation tool keymap: only the keys it types.
const smallKeymap = `xkb_keymap {
xkb_keycodes "(unnamed)" {
minimum = 8;
maximum = 26;
<K1> = 9;
};
xkb_types "(unnamed)" { include "complete" };
xkb_compatibility "(unnamed)" { include "complete" };
xkb_symbols "(unnamed)" {
key <K1> {[D]};
};
};
`

func TestWidenKeycodes(t *testing.T) {
	const tail = "\nxkb_symbols { key <K1> {[D]}; };\n};\n"
	cases := []struct {
		name, in, want string
		from           int
	}{
		{"small maximum", smallKeymap, strings.Replace(smallKeymap, "maximum = 26;", "maximum = 255;", 1), 26},
		{"maximum 127..254", "xkb_keymap {\nxkb_keycodes { minimum = 8; maximum = 200; <K1> = 9; };" + tail,
			"xkb_keymap {\nxkb_keycodes { minimum = 8; maximum = 255; <K1> = 9; };" + tail, 200},
		{"no maximum", "xkb_keymap {\nxkb_keycodes \"x\" { minimum = 8; <K1> = 9; <K2> = 25; };" + tail,
			"xkb_keymap {\nxkb_keycodes \"x\" { maximum = 255; minimum = 8; <K1> = 9; <K2> = 25; };" + tail, 25},
		{"mixed case", "XKB_Keymap {\nXkb_KeyCodes { MINIMUM = 8; Maximum = 26; <K1> = 9; };" + tail,
			"XKB_Keymap {\nXkb_KeyCodes { MINIMUM = 8; Maximum = 255; <K1> = 9; };" + tail, 26},
		{"brace in comment", "xkb_keymap {\nxkb_keycodes {\n// ends here }\n# and } here\nminimum = 8;\nmaximum = 26;\n<K1> = 9;\n};" + tail,
			"xkb_keymap {\nxkb_keycodes {\n// ends here }\n# and } here\nminimum = 8;\nmaximum = 255;\n<K1> = 9;\n};" + tail, 26},
		{"commented maximum", "xkb_keymap {\nxkb_keycodes {\n// maximum = 26;\nminimum = 8;\n<K1> = 9;\n};" + tail,
			"xkb_keymap {\nxkb_keycodes { maximum = 255;\n// maximum = 26;\nminimum = 8;\n<K1> = 9;\n};" + tail, 9},
		{"maximum after comment", "xkb_keymap {\nxkb_keycodes {\nminimum = 8;\nmaximum = // why\n 26;\n<K1> = 9;\n};" + tail,
			"xkb_keymap {\nxkb_keycodes {\nminimum = 8;\nmaximum = // why\n 255;\n<K1> = 9;\n};" + tail, 26},
	}
	for _, c := range cases {
		got, from := widenKeycodes(c.in)
		if got != c.want || from != c.from {
			t.Errorf("%s: from %d want %d\n%s", c.name, from, c.from, got)
		}
	}
	for name, keep := range map[string]string{
		"seat keymap":       keymapText(t),
		"maximum 255":       "xkb_keymap { xkb_keycodes { maximum = 255; <K1> = 9; }; };",
		"maximum above 255": "xkb_keymap { xkb_keycodes { minimum = 8; maximum = 708; <K1> = 9; }; };",
		"no keycodes":       "xkb_keymap { xkb_symbols { }; };",
		"includes":          "xkb_keymap { xkb_keycodes { include \"evdev+aliases(qwerty)\" }; };",
		"maximum in string": "xkb_keymap { xkb_keycodes \"maximum = 26;\" { minimum = 8; <K1> = 300; }; };",
	} {
		if got, from := widenKeycodes(keep); from != 0 || got != keep {
			t.Errorf("%s changed:\n%s", name, got)
		}
	}
}

// Xwayland overflows its key maps on a keymap whose maximum keycode is
// small: clients get the virtual keymap with the full keycode range.
func TestVirtualKeymapWidenedForClients(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, smallKeymap)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(1), uint32(1))
	roundtrip(t, typer, target)
	dispatchUntil(t, target, func() bool { return len(proxy.keymaps) >= 1 })
	roundtrip(t, target)
	if n := len(proxy.keymaps); n == 0 || !strings.Contains(proxy.keymaps[n-1], "maximum = 255;") || strings.Contains(proxy.keymaps[n-1], "maximum = 26;") {
		t.Fatalf("keymaps %q", proxy.keymaps)
	}
}

func TestVirtualKeyboardInputSignal(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	security := installSecurity(t, s)
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, keymapText(t))
	key := func(state uint32, want int) {
		t.Helper()
		requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), state)
		roundtrip(t, typer)
		if got := len(eventsThroughBarrier[ports.VirtualKeyInput](t, s, events)); got != want {
			t.Fatalf("key state %d: got %d input events, want %d", state, got, want)
		}
	}
	key(1, 0) // No focused keyboard to receive the press.
	focusedTarget(t, s, events, commands, dir)
	key(1, 1)
	key(0, 0)
	protect(t, s, security, 1, true)
	key(1, 0)
}

func TestVirtualKeyboardInputEmitAllocations(t *testing.T) {
	s := Server{
		channels:   Channels{Events: make(chan ports.ClientEvent, 1)},
		events:     make([]ports.ClientEvent, 0, 1),
		eventReady: make(chan struct{}, 1),
	}
	if got := testing.AllocsPerRun(1000, func() {
		s.emit(ports.VirtualKeyInput{})
		// Reuse the queue slot so this measures emission, not queue growth.
		s.events[0] = nil
		s.events = s.events[:0]
		<-s.eventReady
	}); got != 0 {
		t.Fatalf("virtual key input emit: got %g allocations, want 0", got)
	}
}

// A client without CapKeyboard gets an inert keyboard: no key reaches the
// focused client and no request is a protocol error, not even a key before
// any keymap. A listed client types.
func TestVirtualKeyboardPermission(t *testing.T) {
	for name, tc := range map[string]struct {
		setup []func(*Server)
		types bool
	}{
		"no store":     {nil, false},
		"other cap":    {[]func(*Server){withCaps(t, domain.CapPointer)}, false},
		"listed":       {[]func(*Server){withCaps(t, domain.CapKeyboard)}, true},
		"listed+other": {[]func(*Server){withCaps(t, domain.CapKeyboard|domain.CapPointer)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			denials := make(chan domain.PermissionDenial, 4)
			setup := append(tc.setup, func(s *Server) { s.denials = denials })
			s, events, commands, dir := keyboardServer(t, setup...)
			target, proxy := focusedTarget(t, s, events, commands, dir)
			typer, kb := virtualTyper(t, s, dir)
			roundtrip(t, typer)
			checkCreateDenial(t, denials, domain.CapKeyboard, !tc.types)
			if !tc.types {
				// Inert: no no_keymap error.
				requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
				roundtrip(t, typer)
			}
			sendVirtualKeymap(t, typer, kb, strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap  ", 1))
			requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestModifiers, uint32(1), uint32(0), uint32(0), uint32(0))
			requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(1))
			requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(3), uint32(30), uint32(0))
			roundtrip(t, typer, target)
			keys := 0
			for _, op := range proxy.opcodes {
				if op == uint16(wayland.KeyboardEventKey) {
					keys++
				}
			}
			if tc.types && keys != 2 {
				t.Fatalf("listed client: events %v, want its two keys", proxy.opcodes)
			}
			if !tc.types && len(proxy.opcodes) != 0 {
				t.Fatalf("denied client reached the focus: events %v", proxy.opcodes)
			}
			if got := eventsThroughBarrier[ports.VirtualKeyInput](t, s, events); len(got) != keys/2 {
				t.Fatalf("%d virtual key inputs, want %d", len(got), keys/2)
			}
		})
	}
}

// checkCreateDenial checks the denials reported once the device was created,
// before any request on it: the full check runs at create time.
func checkCreateDenial(t *testing.T, denials chan domain.PermissionDenial, want domain.Caps, denied bool) {
	t.Helper()
	got := drainDenials(denials)
	if denied && (len(got) != 1 || got[0].Cap != want || got[0].Exe != selfExe(t)) {
		t.Fatalf("denials at create %+v, want one for %v", got, want.Names())
	}
	if !denied && len(got) != 0 {
		t.Fatalf("denials at create %+v, want none", got)
	}
}

// Revoking CapKeyboard mid-press releases the held key, restores the seat
// keymap, and leaves the keyboard inert for the rest of its life: granting
// again does not revive it, and its destruction sends no second release.
func TestVirtualKeyboardRevokeReleases(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	virtual := strings.Replace(keymapText(t), "xkb_keymap", "xkb_keymap  ", 1)
	sendVirtualKeymap(t, typer, kb, virtual)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer, target)
	k, m, key := uint16(wayland.KeyboardEventKeymap), uint16(wayland.KeyboardEventModifiers), uint16(wayland.KeyboardEventKey)
	if !slices.Equal(proxy.opcodes, []uint16{k, m, key}) {
		t.Fatalf("press events %v", proxy.opcodes)
	}
	if want := [][2]uint32{{30, 1}}; !slices.Equal(proxy.keys, want) {
		t.Fatalf("press keys %v, want %v", proxy.keys, want)
	}
	if got := eventsThroughBarrier[ports.VirtualKeyInput](t, s, events); len(got) != 1 {
		t.Fatalf("press reported %d virtual key inputs, want 1", len(got))
	}
	proxy.opcodes, proxy.keymaps, proxy.keys = nil, nil, nil

	swapPolicy(t, s, domain.CapPointer)
	roundtrip(t, target)
	if want := []uint16{key, k, m}; !slices.Equal(proxy.opcodes, want) {
		t.Fatalf("revoke events %v, want release then seat keymap %v", proxy.opcodes, want)
	}
	if want := [][2]uint32{{30, uint32(wayland.KeyboardKeyStateReleased)}}; !slices.Equal(proxy.keys, want) {
		t.Fatalf("revoke keys %v, want the held key released %v", proxy.keys, want)
	}
	if len(proxy.keymaps) != 1 || proxy.keymaps[0] != keymapText(t) {
		t.Fatal("seat keymap not restored on revoke")
	}
	proxy.opcodes, proxy.keymaps, proxy.keys = nil, nil, nil

	// Granting again while the revoked resource lives does not revive it:
	// the client must create a new one.
	swapPolicy(t, s, domain.CapKeyboard)
	sendVirtualKeymap(t, typer, kb, virtual)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestModifiers, uint32(1), uint32(0), uint32(0), uint32(0))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(0))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(3), uint32(31), uint32(1))
	roundtrip(t, typer, target)
	if len(proxy.opcodes) != 0 {
		t.Fatalf("revoked keyboard typed after the regrant: %v", proxy.opcodes)
	}
	if got := eventsThroughBarrier[ports.VirtualKeyInput](t, s, events); len(got) != 0 {
		t.Fatalf("revoked keyboard reported %d virtual key inputs", len(got))
	}

	// Key 30 was released at revoke and the press of 31 was dropped, so
	// destruction releases nothing: no duplicate release, no release of 31.
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestDestroy)
	roundtrip(t, typer, target)
	if len(proxy.opcodes) != 0 {
		t.Fatalf("destroying the revoked keyboard sent %v (keys %v)", proxy.opcodes, proxy.keys)
	}
}

// A balanced press and release on a cached verdict allocates nothing: the
// per-request check reuses the client's verdict (mayUseCached), the press
// queues its VirtualKeyInput on a preallocated queue drained every cycle, and
// both keys reach the focused client. No stat is proven here: that would need
// a seam over the cached path.
func TestVirtualKeyboardPermissionAllocations(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, keymapText(t))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(30), uint32(0))
	roundtrip(t, typer, target)
	eventsThroughBarrier[ports.VirtualKeyInput](t, s, events)
	proxy.opcodes, proxy.keymaps, proxy.keys = nil, nil, nil
	const runs = 100
	queue := make([]ports.ClientEvent, 0, 4)
	var n float64
	var allowed bool
	onDisplay(t, s, func() {
		k := s.seat.keymapOwner
		if k == nil {
			t.Error("virtual keyboard does not own the keymap")
			return
		}
		allowed = true
		n = testing.AllocsPerRun(runs, func() {
			allowed = allowed && k.allowed()
			k.Key(nil, 3, 30, 1)
			k.Key(nil, 4, 30, 0)
			// Drain the queue into its preallocated slot so this measures
			// the cycle, not queue growth; forward may have taken it already.
			s.eventMu.Lock()
			clear(s.events)
			s.events = queue[:0]
			s.eventMu.Unlock()
		})
	})
	if !allowed {
		t.Fatal("cached verdict refused the granted keyboard")
	}
	if n != 0 {
		t.Fatalf("%v allocations per virtual press and release", n)
	}
	roundtrip(t, target)
	// AllocsPerRun runs the cycle once more as a warm-up.
	if len(proxy.keys) != 2*(runs+1) {
		t.Fatalf("focused client got %d keys, want %d", len(proxy.keys), 2*(runs+1))
	}
	for i, key := range proxy.keys {
		if want := [2]uint32{30, uint32(1 - i%2)}; key != want {
			t.Fatalf("key %d = %v, want %v", i, key, want)
		}
	}
	eventsThroughBarrier[ports.VirtualKeyInput](t, s, events)
}

func TestVirtualKeyboardRevokeDropsKeymapState(t *testing.T) {
	s := &Server{log: logging.For(context.Background(), "wayland")}
	k := &virtualKeyboard{server: s, fd: -1, text: "keymap", size: 6, pressed: map[uint32]bool{30: true}}
	k.revoke()
	if k.text != "" || k.size != 0 || k.pressed != nil {
		t.Fatal("revoked keyboard retained keymap or pressed state")
	}
}

// A keyboard created without CapKeyboard waits: it types nothing, keeps the
// keymap it was sent, and types once a grant arrives, without reconnecting.
func TestVirtualKeyboardWaitsForGrant(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapCapture))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, keymapText(t))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer, target)
	if len(proxy.keys) != 0 {
		t.Fatalf("waiting keyboard typed %v", proxy.keys)
	}
	swapPolicy(t, s, domain.CapKeyboard)
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(2), uint32(31), uint32(1))
	roundtrip(t, typer, target)
	if want := [][2]uint32{{31, 1}}; !slices.Equal(proxy.keys, want) {
		t.Fatalf("granted keyboard keys %v, want %v", proxy.keys, want)
	}
}
