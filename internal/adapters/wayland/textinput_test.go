package wayland

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/inputmethod"
	"github.com/bnema/go-wayland-bindings/server/textinput"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/go-wayland-bindings/server/xdgshell"
	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// imeLog records events of one object as "name arg arg" strings, from
// the event signatures: u, i, o (IDs), s (strings) and h (fds, closed).
type imeLog struct {
	wlturbo.BaseProxy
	events []string
	sigs   []struct{ name, args string }
}

func (l *imeLog) Dispatch(e *wlturbo.Event) {
	if int(e.Opcode) >= len(l.sigs) {
		l.events = append(l.events, fmt.Sprint("unknown ", e.Opcode))
		return
	}
	sig := l.sigs[e.Opcode]
	parts := []string{sig.name}
	for _, a := range sig.args {
		switch a {
		case 'u', 'o':
			parts = append(parts, fmt.Sprint(e.Uint32()))
		case 'i':
			parts = append(parts, fmt.Sprint(e.Int32()))
		case 's':
			parts = append(parts, fmt.Sprintf("%q", e.String()))
		case 'h':
			if fd := int(e.Fd()); fd > 0 {
				_ = unix.Close(fd)
			}
			parts = append(parts, "fd")
		}
	}
	l.events = append(l.events, strings.Join(parts, " "))
}

// take returns the recorded events and forgets them.
func (l *imeLog) take() []string {
	ev := l.events
	l.events = nil
	return ev
}

func newIMELog(c *wlturbo.Display, id uint32, sigs ...string) *imeLog {
	l := &imeLog{}
	for _, s := range sigs {
		name, args, _ := strings.Cut(s, ":")
		l.sigs = append(l.sigs, struct{ name, args string }{name, args})
	}
	l.SetID(id)
	registerWireProxy(c, l)
	return l
}

var (
	textInputEvents   = []string{"enter:o", "leave:o", "preedit_string:sii", "commit_string:s", "delete_surrounding_text:uu", "done:u"}
	inputMethodEvents = []string{"activate", "deactivate", "surrounding_text:suu", "text_change_cause:u", "content_type:uu", "done", "unavailable"}
	grabEvents        = []string{"keymap:uhu", "key:uuuu", "modifiers:uuuuu", "repeat_info:ii"}
)

// textApp is a focused client window with a text input.
type textApp struct {
	c        *wlturbo.Display
	ti, surf uint32
	top      uint32
	window   domain.WindowID
	log      *imeLog
	keys     *eventsProxy
}

func newTextApp(t *testing.T, s *Server, events chan ports.ClientEvent, commands chan ports.ClientCommand, dir string) *textApp {
	t.Helper()
	c := protocolClient(t, s, dir)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	keys := &eventsProxy{}
	keys.SetID(c.AllocateID())
	registerWireProxy(c, keys)
	requestProtocol(t, c, seat, wayland.SeatRequestGetKeyboard, keys.ID())
	w, surf, xdg := surfaceMapper(t, c, events)()
	manager := bindProtocol(t, c, "zwp_text_input_manager_v3")
	registerProtocol(t, c, manager)
	ti := c.AllocateID()
	log := newIMELog(c, ti, textInputEvents...)
	requestProtocol(t, c, manager, textinput.ZwpTextInputManagerV3RequestGetTextInput, ti, seat)
	commands <- ports.FocusWindow{ID: w.ID}
	waitFocus(t, s, commands, w.ID)
	roundtrip(t, c)
	// surfaceMapper allocated the toplevel right after the xdg_surface.
	return &textApp{c: c, ti: ti, surf: surf, top: xdg + 1, window: w.ID, log: log, keys: keys}
}

func (a *textApp) request(t *testing.T, op uint32, args ...any) {
	t.Helper()
	requestProtocol(t, a.c, a.ti, op, args...)
}

// enable commits an enabled text input with surrounding text and content type.
func (a *textApp) enable(t *testing.T) {
	t.Helper()
	a.request(t, textinput.ZwpTextInputV3RequestEnable)
	a.request(t, textinput.ZwpTextInputV3RequestSetSurroundingText, "hello", int32(5), int32(5))
	a.request(t, textinput.ZwpTextInputV3RequestSetContentType, uint32(textinput.ZwpTextInputV3ContentHintSpellcheck), uint32(textinput.ZwpTextInputV3ContentPurposeNormal))
	a.request(t, textinput.ZwpTextInputV3RequestCommit)
}

// imeApp is an input method client.
type imeApp struct {
	c   *wlturbo.Display
	im  uint32
	log *imeLog
}

func newIMEApp(t *testing.T, s *Server, dir string) *imeApp {
	t.Helper()
	c := protocolClient(t, s, dir)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	manager := bindProtocol(t, c, "zwp_input_method_manager_v2")
	registerProtocol(t, c, manager)
	im := c.AllocateID()
	log := newIMELog(c, im, inputMethodEvents...)
	requestProtocol(t, c, manager, inputmethod.ZwpInputMethodManagerV2RequestGetInputMethod, seat, im)
	roundtrip(t, c)
	return &imeApp{c: c, im: im, log: log}
}

func (m *imeApp) request(t *testing.T, op uint32, args ...any) {
	t.Helper()
	requestProtocol(t, m.c, m.im, op, args...)
}

func (m *imeApp) grab(t *testing.T) (uint32, *imeLog) {
	t.Helper()
	g := m.c.AllocateID()
	log := newIMELog(m.c, g, grabEvents...)
	m.request(t, inputmethod.ZwpInputMethodV2RequestGrabKeyboard, g)
	return g, log
}

// settle lets the server handle every connection's requests, in order.
func settle(t *testing.T, cs ...*wlturbo.Display) {
	t.Helper()
	roundtrip(t, cs...)
	roundtrip(t, cs...)
}

func expectEvents(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s events:\n got %q\nwant %q", what, got, want)
	}
}

// Text input focus follows keyboard focus across clients and window close.
func TestTextInputFollowsFocus(t *testing.T) {
	s, events, commands, dir := keyboardServer(t)
	a := newTextApp(t, s, events, commands, dir)
	expectEvents(t, "a", a.log.take(), fmt.Sprint("enter ", a.surf))
	b := newTextApp(t, s, events, commands, dir)
	settle(t, a.c, b.c)
	expectEvents(t, "a", a.log.take(), fmt.Sprint("leave ", a.surf))
	expectEvents(t, "b", b.log.take(), fmt.Sprint("enter ", b.surf))

	commands <- ports.FocusWindow{ID: a.window}
	waitFocus(t, s, commands, a.window)
	settle(t, a.c, b.c)
	expectEvents(t, "a", a.log.take(), fmt.Sprint("enter ", a.surf))
	expectEvents(t, "b", b.log.take(), fmt.Sprint("leave ", b.surf))

	// Closing the focused window leaves.
	requestProtocol(t, a.c, a.top, xdgshell.ToplevelRequestDestroy)
	settle(t, a.c)
	waitFocus(t, s, commands, 0)
	settle(t, a.c)
	expectEvents(t, "a", a.log.take(), fmt.Sprint("leave ", a.surf))
}

// Enable activates the input method with the client state; its preedit,
// commit and delete reach the client in order with the commit count.
func TestTextInputIMERoundTrip(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.log.take()
	app.enable(t)
	settle(t, app.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), "activate", `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")

	ime.request(t, inputmethod.ZwpInputMethodV2RequestSetPreeditString, "nihon", int32(5), int32(5))
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(1))
	settle(t, ime.c, app.c)
	expectEvents(t, "app", app.log.take(), `preedit_string "nihon" 5 5`, "done 1")

	ime.request(t, inputmethod.ZwpInputMethodV2RequestDeleteSurroundingText, uint32(1), uint32(0))
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "日本")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(1))
	settle(t, ime.c, app.c)
	expectEvents(t, "app", app.log.take(), `commit_string "日本"`, "delete_surrounding_text 1 0", "done 1")

	// State updates reach the input method; done carries the latest
	// client commit count even when the input method is behind.
	app.request(t, textinput.ZwpTextInputV3RequestSetSurroundingText, "hello日本", int32(11), int32(11))
	app.request(t, textinput.ZwpTextInputV3RequestSetTextChangeCause, uint32(textinput.ZwpTextInputV3ChangeCauseOther))
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	settle(t, app.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), `surrounding_text "hello日本" 11 11`, "text_change_cause 1", "content_type 2 0", "done", `surrounding_text "hello日本" 11 11`, "text_change_cause 0", "content_type 2 0", "done")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "x")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(1))
	settle(t, ime.c, app.c)
	expectEvents(t, "app", app.log.take(), `commit_string "x"`, "done 3")

	app.request(t, textinput.ZwpTextInputV3RequestDisable)
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	settle(t, app.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), "deactivate", "done")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "lost")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(4))
	settle(t, ime.c, app.c)
	expectEvents(t, "app", app.log.take())
}

// Focus loss deactivates; a second text input cannot take over; state
// past the spec limit is ignored.
func TestTextInputFocusLossAndLimits(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	settle(t, app.c, ime.c)
	ime.log.take()

	app.request(t, textinput.ZwpTextInputV3RequestSetSurroundingText, strings.Repeat("a", maxIMEText+1), int32(0), int32(0))
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	settle(t, app.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")

	other := newTextApp(t, s, events, commands, dir)
	settle(t, app.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), "deactivate", "done")
	// After leave, app's requests are ignored until the next enter.
	app.enable(t)
	settle(t, app.c, ime.c)
	expectEvents(t, "ime", ime.log.take())
	other.enable(t)
	settle(t, other.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), "activate", `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")
}

// Only one input method at a time; the slot frees when it disconnects,
// and the next one is activated for the enabled text input.
func TestInputMethodSingleSlot(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	first := newIMEApp(t, s, dir)
	second := newIMEApp(t, s, dir)
	expectEvents(t, "second", second.log.take(), "unavailable")
	// An inert input method's requests do nothing.
	second.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "x")
	second.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(0))
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	settle(t, second.c, app.c, first.c)
	app.log.take()
	_ = first.c.Close()
	dispatchUntil(t, app.c, func() bool { return len(app.log.events) > 0 })
	roundtrip(t, app.c)
	// The preedit is cleared by an empty done.
	expectEvents(t, "app", app.log.take(), "done 1")
	third := newIMEApp(t, s, dir)
	expectEvents(t, "third", third.log.take(), "activate", `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")
}

// until roundtrips cs until ok holds: commands reach the display
// goroutine on their own channel, not in order with requests.
func until(t *testing.T, what string, ok func() bool, cs ...*wlturbo.Display) {
	t.Helper()
	if len(cs) != 1 {
		t.Fatalf("%s: expected one event connection", what)
	}
	dispatchUntil(t, cs[0], ok)
}

// A keyboard grab takes the focused client's keys until released; a key
// the client saw pressed is released to the client.
func TestInputMethodKeyboardGrab(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	app := newTextApp(t, s, events, commands, dir)
	ime := newIMEApp(t, s, dir)
	app.keys.opcodes = nil
	key := func(code uint32, pressed bool) {
		commands <- ports.ForwardKey{ID: app.window, Key: ports.KeyEvent{Keycode: code, Pressed: pressed, Time: 7 * time.Millisecond}}
	}
	k := uint16(wayland.KeyboardEventKey)
	key(31, true) // held by the client before the grab
	until(t, "client did not get the key before the grab", func() bool { return len(app.keys.opcodes) == 1 }, app.c)
	g, grab := ime.grab(t)
	settle(t, ime.c)
	got := grab.take()
	if len(got) != 3 || got[0] != "keymap 1 fd "+fmt.Sprint(len(keymapText(t))+1) || got[1] != "repeat_info 25 600" || !strings.HasPrefix(got[2], "modifiers ") {
		t.Fatalf("grab setup %q", got)
	}
	key(30, true)
	key(30, false)
	key(31, false)
	until(t, "client did not get the release of 31", func() bool { return len(app.keys.opcodes) == 2 }, app.c)
	settle(t, ime.c)
	if len(grab.events) != 2 || !strings.HasSuffix(grab.events[0], " 7 30 1") || !strings.HasSuffix(grab.events[1], " 7 30 0") {
		t.Fatalf("grab keys %q", grab.events)
	}
	if !slices.Equal(app.keys.opcodes, []uint16{k, k}) {
		t.Fatalf("client keys %v, want the press and release of 31", app.keys.opcodes)
	}
	// 33 is pressed through the grab and released after it ends: the
	// client never sees it.
	key(33, true)
	until(t, "grab did not get 33", func() bool { return len(grab.events) == 3 }, ime.c)
	requestProtocol(t, ime.c, g, inputmethod.ZwpInputMethodKeyboardGrabV2RequestRelease)
	settle(t, ime.c)
	app.keys.opcodes = nil
	key(33, false)
	key(32, true)
	until(t, "key after release did not reach the client", func() bool { return slices.Contains(app.keys.opcodes, k) }, app.c)
	settle(t, ime.c)
	if len(grab.events) != 3 {
		t.Fatalf("released grab got %q", grab.events)
	}
	keys := 0
	for _, op := range app.keys.opcodes {
		if op == k {
			keys++
		}
	}
	if keys != 1 {
		t.Fatalf("client keys %v, want only the press of 32", app.keys.opcodes)
	}
}

// Disconnects and destroyed surfaces in active states do not break the
// seat: keys return to the client, the input method is deactivated.
//
//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestTextInputTeardown(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	ime.grab(t)
	settle(t, app.c, ime.c)
	ime.log.take()

	// The focused surface dies with an active text input.
	requestProtocol(t, app.c, app.top, xdgshell.ToplevelRequestDestroy)
	requestProtocol(t, app.c, app.surf, wayland.SurfaceRequestDestroy)
	settle(t, app.c, ime.c)
	unmapped(t, events, app.window)
	clientEvent[ports.WindowDestroyed](t, events)
	waitFocus(t, s, commands, 0)
	settle(t, ime.c)
	expectEvents(t, "ime", ime.log.take(), "deactivate", "done")

	other := newTextApp(t, s, events, commands, dir)
	other.enable(t)
	settle(t, other.c, ime.c)
	ime.log.take()
	_ = other.c.Close()
	dispatchUntil(t, ime.c, func() bool { return len(ime.log.events) > 0 })
	roundtrip(t, ime.c)
	expectEvents(t, "ime", ime.log.take(), "deactivate", "done")
	unmapped(t, events, other.window)
	clientEvent[ports.WindowDestroyed](t, events)

	// With the grabbing input method gone, keys reach the client again.
	last := newTextApp(t, s, events, commands, dir)
	gone := make(chan struct{})
	onDisplay(t, s, func() {
		r := s.inputMethod.res
		old := r.OnDestroy
		r.OnDestroy = func() { old(); close(gone) }
	})
	_ = ime.c.Close()
	select {
	case <-gone:
	case <-waylandDeadline(2 * time.Second):
		t.Fatal("input method disconnect not processed")
	}
	last.keys.opcodes = nil
	commands <- ports.ForwardKey{ID: last.window, Key: ports.KeyEvent{Keycode: 30, Pressed: true}}
	commands <- ports.ForwardKey{ID: last.window, Key: ports.KeyEvent{Keycode: 30}}
	dispatchUntil(t, last.c, func() bool { return slices.Contains(last.keys.opcodes, uint16(wayland.KeyboardEventKey)) })
	if !slices.Contains(last.keys.opcodes, uint16(wayland.KeyboardEventKey)) {
		t.Fatal("keys did not return to the client")
	}
}

// An input popup gets the text cursor rectangle; a surface with a role
// cannot become one.
func TestInputPopupSurface(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	comp := bindProtocol(t, ime.c, "wl_compositor")
	surf, popup := ime.c.AllocateID(), ime.c.AllocateID()
	registerProtocol(t, ime.c, surf)
	requestProtocol(t, ime.c, comp, wayland.CompositorRequestCreateSurface, surf)
	rects := newIMELog(ime.c, popup, "text_input_rectangle:iiii")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestGetInputPopupSurface, popup, surf)
	app.request(t, textinput.ZwpTextInputV3RequestEnable)
	app.request(t, textinput.ZwpTextInputV3RequestSetCursorRectangle, int32(10), int32(20), int32(2), int32(16))
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	settle(t, ime.c, app.c, ime.c)
	expectEvents(t, "popup", rects.take(), "text_input_rectangle 10 20 2 16")

	again := ime.c.AllocateID()
	registerProtocol(t, ime.c, again)
	ime.request(t, inputmethod.ZwpInputMethodV2RequestGetInputPopupSurface, again, surf)
	expectProtocolError(t, ime.c, ime.im, uint32(inputmethod.ZwpInputMethodV2ErrorRole))
}

// tagged forwards a text input's events to a shared log, prefixed, so
// the order across objects shows.
type tagged struct {
	wlturbo.BaseProxy
	tag  string
	into *imeLog
}

func (p *tagged) Dispatch(e *wlturbo.Event) {
	p.into.Dispatch(e)
	last := &p.into.events[len(p.into.events)-1]
	*last = p.tag + " " + *last
}

// On a focus change every leave comes before any enter, whatever the
// order the text inputs were created in.
func TestTextInputLeaveBeforeEnter(t *testing.T) {
	s, events, commands, dir := keyboardServer(t)
	c := protocolClient(t, s, dir)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	mapWindow := surfaceMapper(t, c, events)
	a, aSurf, _ := mapWindow()
	b, bSurf, _ := mapWindow()
	manager := bindProtocol(t, c, "zwp_text_input_manager_v3")
	registerProtocol(t, c, manager)
	log := newIMELog(c, 0, textInputEvents...)
	for _, tag := range []string{"t1", "t2"} {
		p := &tagged{tag: tag, into: log}
		p.SetID(c.AllocateID())
		registerWireProxy(c, p)
		requestProtocol(t, c, manager, textinput.ZwpTextInputManagerV3RequestGetTextInput, p.ID(), seat)
	}
	commands <- ports.FocusWindow{ID: a.ID}
	waitFocus(t, s, commands, a.ID)
	settle(t, c)
	log.take()
	commands <- ports.FocusWindow{ID: b.ID}
	waitFocus(t, s, commands, b.ID)
	settle(t, c)
	expectEvents(t, "focus", log.take(), fmt.Sprint("t1 leave ", aSurf), fmt.Sprint("t2 leave ", aSurf), fmt.Sprint("t1 enter ", bSurf), fmt.Sprint("t2 enter ", bSurf))
}

// A commit sent for a previous activation does not reach the next text
// input; one for the current activation does.
func TestInputMethodCommitBeforeActivationDropped(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	ime := newIMEApp(t, s, dir)
	first := newTextApp(t, s, events, commands, dir)
	first.enable(t)
	settle(t, first.c, ime.c)
	expectEvents(t, "ime", ime.log.take(), "activate", `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")
	second := newTextApp(t, s, events, commands, dir)
	second.log.take()
	second.enable(t)
	settle(t, second.c, ime.c)
	if got := ime.log.take(); len(got) != 7 || got[0] != "deactivate" || got[2] != "activate" {
		t.Fatalf("ime events %q", got)
	}
	// Serial 1 is first's activation; second's is 3.
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "late")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(1))
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "ok")
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(3))
	settle(t, ime.c, second.c)
	expectEvents(t, "second", second.log.take(), `commit_string "ok"`, "done 1")
}

// An unavailable input method's popup request has no effect: the surface
// keeps no role.
func TestInertInputMethodPopupIgnored(t *testing.T) {
	s, _, _, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	newIMEApp(t, s, dir)
	inert := newIMEApp(t, s, dir)
	inert.log.take()
	comp := bindProtocol(t, inert.c, "wl_compositor")
	surf := inert.c.AllocateID()
	registerProtocol(t, inert.c, surf)
	requestProtocol(t, inert.c, comp, wayland.CompositorRequestCreateSurface, surf)
	for range 2 {
		popup := inert.c.AllocateID()
		registerProtocol(t, inert.c, popup)
		inert.request(t, inputmethod.ZwpInputMethodV2RequestGetInputPopupSurface, popup, surf)
	}
	settle(t, inert.c)
	expectEvents(t, "inert", inert.log.take())
}

// A reset releases the keys an input-method grab holds and sends it the kept
// modifier state, so the grab does not keep a modifier held through it.
func TestKeyboardResetReleasesInputMethodGrab(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	app := newTextApp(t, s, events, commands, dir)
	ime := newIMEApp(t, s, dir)
	_, grab := ime.grab(t)
	settle(t, ime.c)
	grab.take()
	const superDepressed = 64
	commands <- ports.ForwardKey{ID: app.window, Key: ports.KeyEvent{Keycode: 125, Pressed: true, Time: 7 * time.Millisecond, State: domain.ModState{Depressed: superDepressed}}}
	until(t, "grab did not get Super", func() bool { return len(grab.events) == 2 }, ime.c)
	grab.take()
	commands <- ports.KeyboardReset{State: domain.ModState{Locked: 2, Group: 1}}
	until(t, "grab did not get the reset", func() bool { return len(grab.events) == 2 }, ime.c)
	if !strings.HasSuffix(grab.events[0], " 0 125 0") {
		t.Fatalf("grab key %q, want a release of 125", grab.events[0])
	}
	if !strings.HasPrefix(grab.events[1], "modifiers ") || !strings.HasSuffix(grab.events[1], " 0 0 2 1") {
		t.Fatalf("grab modifiers %q, want 0 0 2 1", grab.events[1])
	}
	var held int
	onDisplay(t, s, func() { held = len(s.seat.grabKeys) })
	if held != 0 {
		t.Fatalf("%d grab keys still tracked", held)
	}
}

// A delivered, non-empty commit_string without a keyboard grab reports
// user input; preedit, empty, grabbed, undelivered and protected commits
// do not.
func TestInputMethodCommitStringInputSignal(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	security := installSecurity(t, s)
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	settle(t, app.c, ime.c)
	commit := func(what string, want int, requests ...func()) {
		t.Helper()
		for _, r := range requests {
			r()
		}
		ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(1))
		settle(t, ime.c, app.c)
		if got := len(eventsThroughBarrier[ports.InputMethodCommit](t, s, events)); got != want {
			t.Fatalf("%s: got %d input events, want %d", what, got, want)
		}
	}
	preedit := func() {
		ime.request(t, inputmethod.ZwpInputMethodV2RequestSetPreeditString, "nihon", int32(5), int32(5))
	}
	commitString := func() { ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "日本") }
	commit("preedit", 0, preedit)
	commit("commit string", 1, commitString)
	commit("preedit and commit string", 1, preedit, commitString)
	commit("empty commit string", 0, func() { ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "") })
	// Under a keyboard grab, text follows seat keys, e.g. a control
	// injected key core forwards to the grab: no signal of its own.
	g, grab := ime.grab(t)
	settle(t, ime.c)
	grab.take()
	commands <- ports.ForwardKey{ID: app.window, Key: ports.KeyEvent{Keycode: 30, Pressed: true}}
	until(t, "grab did not get the injected key", func() bool { return len(grab.events) == 1 }, ime.c)
	commit("commit under grab", 0, commitString)
	commands <- ports.ForwardKey{ID: app.window, Key: ports.KeyEvent{Keycode: 30}}
	requestProtocol(t, ime.c, g, inputmethod.ZwpInputMethodKeyboardGrabV2RequestRelease)
	settle(t, ime.c)
	commit("commit after grab release", 1, commitString)
	protect(t, s, security, 1, true)
	commit("protected", 0, commitString)
	protect(t, s, security, 1, false)
	app.request(t, textinput.ZwpTextInputV3RequestDisable)
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	settle(t, app.c, ime.c)
	commit("no active text input", 0, commitString)
}

// again asks for another input method on the same connection.
func (m *imeApp) again(t *testing.T) *imeApp {
	t.Helper()
	seat := bindProtocol(t, m.c, "wl_seat")
	registerProtocol(t, m.c, seat)
	manager := bindProtocol(t, m.c, "zwp_input_method_manager_v2")
	registerProtocol(t, m.c, manager)
	im := m.c.AllocateID()
	log := newIMELog(m.c, im, inputMethodEvents...)
	requestProtocol(t, m.c, manager, inputmethod.ZwpInputMethodManagerV2RequestGetInputMethod, seat, im)
	roundtrip(t, m.c)
	return &imeApp{c: m.c, im: im, log: log}
}

// A client without CapInputMethod gets unavailable and never takes the slot;
// its requests do nothing. A grant given later applies to its next input
// method, which takes the slot.
func TestInputMethodDenied(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 4)
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapCapture), func(s *Server) { s.denials = denials })
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	settle(t, app.c)
	app.log.take()
	denied := newIMEApp(t, s, dir)
	expectEvents(t, "denied", denied.log.take(), "unavailable")
	if d := drainDenials(denials); len(d) != 1 || d[0] != selfDenial(t, domain.CapInputMethod) {
		t.Fatalf("denials = %+v", d)
	}
	denied.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "x")
	denied.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(0))
	settle(t, denied.c, app.c)
	expectEvents(t, "app", app.log.take())
	onDisplay(t, s, func() {
		if s.inputMethod != nil {
			t.Error("denied input method took the slot")
		}
	})

	setPermissions(t, s, allowAllForTest(t, domain.CapInputMethod), true)
	expectEvents(t, "denied after the grant", denied.log.take())
	allowed := denied.again(t)
	expectEvents(t, "allowed", allowed.log.take(), "activate", `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")
}

// Revoking CapInputMethod, by a policy change or an expired grant, makes the
// live input method unavailable and frees the slot for an allowed one.
func TestInputMethodRevocationFreesSlot(t *testing.T) {
	for name, revoke := range map[string]func(t *testing.T, s *Server){
		"policy change": func(t *testing.T, s *Server) {
			setPermissions(t, s, allowAllForTest(t, domain.CapCapture), true)
		},
		"grant expired": func(t *testing.T, s *Server) {
			until := time.Now().Add(time.Hour)
			clk := portsmocks.NewMockClock(t)
			clk.EXPECT().Now().Return(until.Add(time.Minute)).Maybe()
			store := permStore(t, selfExe(t)+" input-method until="+until.UTC().Format(time.RFC3339)+"\n")
			onDisplay(t, s, func() {
				s.permissions = store
				s.clock = clk
				s.onPermissionsChanged()
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
			ime := newIMEApp(t, s, dir)
			app := newTextApp(t, s, events, commands, dir)
			app.enable(t)
			_, grab := ime.grab(t)
			settle(t, app.c, ime.c)
			app.log.take()
			ime.log.take()
			grab.take()

			revoke(t, s)
			settle(t, ime.c, app.c)
			expectEvents(t, "revoked", ime.log.take(), "unavailable")
			// The preedit is cleared by an empty done, as when it goes.
			expectEvents(t, "app", app.log.take(), "done 1")
			onDisplay(t, s, func() {
				if s.inputMethod != nil || s.grab() != nil {
					t.Error("revoked input method kept the slot or its grab")
				}
			})
			// The revoked one's requests do nothing.
			ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "x")
			ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(1))
			settle(t, ime.c, app.c)
			expectEvents(t, "app", app.log.take())
			// Seat keys go to the client again.
			app.keys.opcodes = nil
			commands <- ports.ForwardKey{ID: app.window, Key: ports.KeyEvent{Keycode: 30, Pressed: true}}
			dispatchUntil(t, app.c, func() bool { return slices.Contains(app.keys.opcodes, uint16(wayland.KeyboardEventKey)) })
			expectEvents(t, "grab", grab.take())

			store := allowAllForTest(t, domain.CapInputMethod)
			onDisplay(t, s, func() { s.clock, s.permissions = clock.System{}, store })
			next := newIMEApp(t, s, dir)
			expectEvents(t, "next", next.log.take(), "activate", `surrounding_text "hello" 5 5`, "text_change_cause 0", "content_type 2 0", "done")
		})
	}
}

func TestInputMethodRequestsCheckCurrentPermission(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod))
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	settle(t, app.c, ime.c)
	app.log.take()
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommitString, "queued")
	settle(t, ime.c)
	setPermissions(t, s, permStore(t, ""), false)
	ime.request(t, inputmethod.ZwpInputMethodV2RequestCommit, uint32(2))
	settle(t, ime.c, app.c)
	expectEvents(t, "text input", app.log.take())
	_, grab := ime.grab(t)
	settle(t, ime.c)
	expectEvents(t, "grab", grab.take())
}

func TestInputMethodSendsCheckCurrentPermission(t *testing.T) {
	for _, shape := range []string{"policy swap", "grant expiry"} {
		t.Run(shape, func(t *testing.T) {
			for _, first := range []string{"text state", "grab key"} {
				t.Run(first, func(t *testing.T) {
					testInputMethodSendRevocation(t, shape == "grant expiry", first == "grab key")
				})
			}
		})
	}
}

func testInputMethodSendRevocation(t *testing.T, expire, keyFirst bool) {
	t.Helper()
	s, events, commands, dir := keyboardServer(t)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	grant := permStore(t, selfExe(t)+" input-method until="+until.Format(time.RFC3339)+"\n")
	setPermissions(t, s, grant, false)
	pol := grant.Policy()
	clk := portsmocks.NewMockClock(t)
	now := until.Add(-time.Minute)
	clk.EXPECT().Now().RunAndReturn(func() time.Time { return now }).Maybe()
	var generation uint64
	onDisplay(t, s, func() {
		s.clock = clk
		generation = s.permissionGeneration
	})
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	_, grab := ime.grab(t)
	settle(t, app.c, ime.c)
	if len(ime.log.take()) == 0 || len(grab.take()) == 0 {
		t.Fatal("IM state or grab not established before revocation")
	}

	if expire {
		onDisplay(t, s, func() { now = until.Add(time.Minute) })
	} else {
		setPermissions(t, s, permStore(t, ""), false)
	}
	key := func() {
		onDisplay(t, s, func() {
			if s.grabKey(ports.ForwardKey{ID: app.window, Key: ports.KeyEvent{Keycode: 30, Pressed: true}}) {
				t.Error("revoked grab consumed key")
			}
			s.sendGrabKeymap(true)
		})
	}
	if keyFirst {
		key()
	}
	app.request(t, textinput.ZwpTextInputV3RequestSetSurroundingText, "revoked-secret", int32(14), int32(14))
	app.request(t, textinput.ZwpTextInputV3RequestCommit)
	settle(t, app.c, ime.c)
	if !keyFirst {
		key()
	}
	settle(t, ime.c)
	expectEvents(t, "revoked IM", ime.log.take(), "unavailable")
	expectEvents(t, "revoked grab", grab.take())
	onDisplay(t, s, func() {
		if s.inputMethod != nil {
			t.Error("revoked IM still owns the slot")
		}
		if s.permissionGeneration != generation || (expire && s.permissions.Policy() != pol) {
			t.Error("test did not exercise revocation before the watcher")
		}
	})
}

func TestSetModifiersOverridesRevokedGrabResetBeforeClick(t *testing.T) {
	s, events, commands, dir := keyboardServer(t)
	setPermissions(t, s, permStore(t, selfExe(t)+" input-method\n"), false)
	ime := newIMEApp(t, s, dir)
	app := newTextApp(t, s, events, commands, dir)
	app.enable(t)
	_, grab := ime.grab(t)
	seat := bindVersion(t, app.c, "wl_seat", 8)
	registerProtocol(t, app.c, seat)
	pointer := &pressSerials{serials: make(chan uint32, 1)}
	pointer.SetID(app.c.AllocateID())
	registerWireProxy(app.c, pointer)
	requestProtocol(t, app.c, seat, wayland.SeatRequestGetPointer, pointer.ID())
	settle(t, app.c, ime.c)
	if len(grab.take()) == 0 {
		t.Fatal("IM did not establish a grab")
	}

	ime.log.take()

	// Swap the policy without running the watcher, so SetModifiers is the
	// first operation to revalidate the grab and restore the real mask.
	setPermissions(t, s, permStore(t, ""), false)
	app.keys.depress = nil
	commands <- ports.PointerFocus{ID: app.window, X: 0.5, Y: 0.5}
	commands <- ports.SetModifiers{ID: app.window, Mods: domain.ModCtrl}
	commands <- ports.PointerButtonTo{ID: app.window, Button: 0x110, Pressed: true}
	dispatchUntil(t, app.c, func() bool {
		select {
		case <-pointer.serials:
			return true
		default:
			return false
		}
	})
	if got := app.keys.depress; !slices.Equal(got, []uint32{0, xkbControl}) {
		t.Fatalf("depressed modifiers at click: %v, want real mask followed by Ctrl override", got)
	}
	settle(t, ime.c)
	expectEvents(t, "revoked IM", ime.log.take(), "unavailable")
}
