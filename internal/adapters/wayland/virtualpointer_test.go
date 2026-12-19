package wayland

import (
	"testing"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/go-wayland-bindings/server/wlrvirtualpointer"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// virtualMover binds a virtual pointer on its own connection, as wlrctl
// does; withOutput uses create_virtual_pointer_with_output on wl_output.
func virtualMover(t *testing.T, s *Server, dir string, withOutput bool) (*wlturbo.Display, uint32) {
	t.Helper()
	c := protocolClient(t, s, dir)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	manager := bindVersion(t, c, virtualPointerInterface, 2)
	registerProtocol(t, c, manager)
	if withOutput {
		out := bindVersion(t, c, "wl_output", 4)
		registerProtocol(t, c, out)
		p := c.AllocateID()
		registerProtocol(t, c, p)
		requestProtocol(t, c, manager, wlrvirtualpointer.ZwlrVirtualPointerManagerV1RequestCreateVirtualPointerWithOutput, seat, out, p)
		return c, p
	}
	p := c.AllocateID()
	registerProtocol(t, c, p)
	requestProtocol(t, c, manager, wlrvirtualpointer.ZwlrVirtualPointerManagerV1RequestCreateVirtualPointer, seat, p)
	return c, p
}

func fixed(v float64) wlturbo.Fixed { return wlturbo.Fixed(int32(v * 256)) }

// virtualEvents checks the exact count after joining event forwarding.
func virtualEvents(t *testing.T, s *Server, c *wlturbo.Display, events chan ports.ClientEvent, n int) []ports.VirtualPointerInput {
	t.Helper()
	roundtrip(t, c)
	out := eventsThroughBarrier[ports.VirtualPointerInput](t, s, events)
	if len(out) != n {
		t.Fatalf("virtual events = %+v (count %d), want %d", out, len(out), n)
	}
	return out
}

// Requests are held until frame and reach core in one batch: motion, then
// buttons, then scroll, under the virtual device identity.
func TestVirtualPointerFrameBatch(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion, uint32(5), fixed(10), fixed(-4))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion, uint32(6), fixed(2.5), fixed(1))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(7), uint32(0x110), uint32(1))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestAxisSource, uint32(0))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestAxisDiscrete, uint32(8), uint32(0), fixed(15), int32(1))
	virtualEvents(t, s, c, events, 0)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
	got := virtualEvents(t, s, c, events, 3)
	m, ok := got[0].Event.(ports.PointerMotion)
	if !ok || got[0].Absolute || m.DX != 12.5 || m.DY != -3 || m.Device < virtualPointerDevices {
		t.Fatalf("motion %+v", got[0])
	}
	b, ok := got[1].Event.(ports.PointerButton)
	if !ok || b.Button != 0x110 || !b.Pressed || b.Device != m.Device {
		t.Fatalf("button %+v", got[1])
	}
	a, ok := got[2].Event.(ports.PointerAxis)
	if !ok || a.Source != domain.AxisWheel || !a.Vertical.Set || a.Vertical.Value != 15 || a.Vertical.V120 != 120 || a.Horizontal.Set {
		t.Fatalf("axis %+v", got[2])
	}
}

// Absolute motion becomes a fraction of the layout, or of the bound output.
func TestVirtualPointerAbsolute(t *testing.T) {
	for _, withOutput := range []bool{false, true} {
		t.Run(map[bool]string{false: "layout", true: "with-output"}[withOutput], func(t *testing.T) {
			s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
			c, p := virtualMover(t, s, dir, withOutput)
			requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotionAbsolute, uint32(1), uint32(480), uint32(270), uint32(1920), uint32(1080))
			requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
			got := virtualEvents(t, s, c, events, 1)[0]
			want := ""
			if withOutput {
				want = "HEADLESS-1"
			}
			if !got.Absolute || got.FX != 0.25 || got.FY != 0.25 || got.Output != want {
				t.Fatalf("absolute %+v", got)
			}
			requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion, uint32(2), fixed(5), fixed(3))
			requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(2), uint32(0x110), uint32(1))
			requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
			for _, event := range virtualEvents(t, s, c, events, 2) {
				if event.Output != want {
					t.Fatalf("lost output association: %+v", event)
				}
			}
		})
	}
}

// Losing the pointer mid-click releases its buttons; an unpaired release
// never goes out.
func TestVirtualPointerDisconnectReleases(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(1), uint32(0x111), uint32(0))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(1), uint32(0x110), uint32(1))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
	if b := virtualEvents(t, s, c, events, 1)[0].Event.(ports.PointerButton); b.Button != 0x110 || !b.Pressed {
		t.Fatalf("press %+v", b)
	}
	_ = c.Close()
	b, ok := nextEvent[ports.VirtualPointerInput](t, events).Event.(ports.PointerButton)
	if !ok || b.Button != 0x110 || b.Pressed {
		t.Fatalf("release on disconnect %+v", b)
	}
}

// Bad axis values are protocol errors.
func TestVirtualPointerInvalidAxis(t *testing.T) {
	s, _, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestAxis, uint32(1), uint32(7), fixed(1))
	expectProtocolError(t, c, p, uint32(wlrvirtualpointer.ZwlrVirtualPointerV1ErrorInvalidAxis))
}

// While protected nothing is injected, the frame in progress is dropped and
// a press from before the lock is not released into the locked session.
func TestProtectedVirtualPointer(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	state := installSecurity(t, s)
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(1), uint32(0x110), uint32(1))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
	virtualEvents(t, s, c, events, 1)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion, uint32(2), fixed(5), fixed(5))
	roundtrip(t, c)
	protect(t, s, state, 1, true)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion, uint32(3), fixed(5), fixed(5))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(3), uint32(0x110), uint32(0))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
	virtualEvents(t, s, c, events, 0)
	protect(t, s, state, 2, false)
	// The old press died with the epoch: its release is not paired.
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton, uint32(4), uint32(0x110), uint32(0))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
	virtualEvents(t, s, c, events, 0)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion, uint32(5), fixed(1), fixed(0))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame)
	if got := virtualEvents(t, s, c, events, 1)[0]; got.State.Generation != 2 || got.State.Protected {
		t.Fatalf("post-unlock state %+v", got.State)
	}
}

const (
	vpMotion    = wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotion
	vpAbsolute  = wlrvirtualpointer.ZwlrVirtualPointerV1RequestMotionAbsolute
	vpButton    = wlrvirtualpointer.ZwlrVirtualPointerV1RequestButton
	vpFrame     = wlrvirtualpointer.ZwlrVirtualPointerV1RequestFrame
	btnLeftCode = uint32(0x110)
)

// An unframed release is discarded on disconnect: the forwarded press is
// still released exactly once.
func TestVirtualPointerUnframedReleaseThenDisconnect(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, vpButton, uint32(1), btnLeftCode, uint32(1))
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 1)
	requestProtocol(t, c, p, vpButton, uint32(2), btnLeftCode, uint32(0))
	virtualEvents(t, s, c, events, 0)
	_ = c.Close()
	b := nextEvent[ports.VirtualPointerInput](t, events).Event.(ports.PointerButton)
	if b.Button != btnLeftCode || b.Pressed {
		t.Fatalf("release %+v", b)
	}
	if got := eventsThroughBarrier[ports.VirtualPointerInput](t, s, events); len(got) != 0 {
		t.Fatalf("extra events %+v", got)
	}
}

// Every forwarded held button is released at destroy; a button pressed
// only in an unframed request is not.
func TestVirtualPointerReleasesAllHeld(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	for _, b := range []uint32{0x110, 0x111, 0x112} {
		requestProtocol(t, c, p, vpButton, uint32(1), b, uint32(1))
	}
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 3)
	requestProtocol(t, c, p, vpButton, uint32(2), uint32(0x113), uint32(1))
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestDestroy)
	got := map[uint32]bool{}
	for _, v := range virtualEvents(t, s, c, events, 3) {
		b := v.Event.(ports.PointerButton)
		if b.Pressed {
			t.Fatalf("press on destroy %+v", b)
		}
		got[b.Button] = true
	}
	if !got[0x110] || !got[0x111] || !got[0x112] {
		t.Fatalf("released %v", got)
	}
}

// Repeated presses in one frame forward once; a frame over the limit is a
// wl_display implementation error (object 1, code 3) and forwards nothing.
func TestVirtualPointerFrameLimit(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	for i := 0; i < 10; i++ {
		requestProtocol(t, c, p, vpButton, uint32(i), btnLeftCode, uint32(1))
	}
	requestProtocol(t, c, p, vpFrame)
	if got := virtualEvents(t, s, c, events, 1); len(got) != 1 {
		t.Fatalf("repeated presses %v", got)
	}
	c2, p2 := virtualMover(t, s, dir, false)
	for i := 0; i <= maxVirtualFrame; i++ {
		requestProtocol(t, c2, p2, vpButton, uint32(i), btnLeftCode, uint32(i%2))
	}
	expectProtocolError(t, c2, 1, uint32(wayland.DisplayErrorImplementation))
	if got := eventsThroughBarrier[ports.VirtualPointerInput](t, s, events); len(got) != 0 {
		t.Fatalf("oversized frame forwarded %+v", got)
	}
}

// An oversized frame buffer is not kept after the frame.
func TestVirtualPointerResetDropsLargeBuffer(t *testing.T) {
	p := &virtualPointer{pending: make([]ports.VirtualPointerInput, 100)}
	p.reset()
	if p.pending != nil {
		t.Fatalf("kept cap %d", cap(p.pending))
	}
	p.pending = make([]ports.VirtualPointerInput, 3, virtualFrameKeep)
	p.reset()
	if len(p.pending) != 0 || cap(p.pending) != virtualFrameKeep {
		t.Fatalf("small buffer len %d cap %d", len(p.pending), cap(p.pending))
	}
}

// x == extent and an extent of 1 normalize into [0, 1].
func TestVirtualPointerAbsoluteEdges(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	for _, tc := range []struct {
		x, ext uint32
		want   float64
	}{{1, 1, 1}, {0, 1, 0}, {1920, 1920, 1}, {5000, 1920, 1}} {
		requestProtocol(t, c, p, vpAbsolute, uint32(1), tc.x, tc.x, tc.ext, tc.ext)
		requestProtocol(t, c, p, vpFrame)
		if got := virtualEvents(t, s, c, events, 1)[0]; got.FX != tc.want || got.FY != tc.want {
			t.Fatalf("x %d extent %d: %v,%v want %v", tc.x, tc.ext, got.FX, got.FY, tc.want)
		}
	}
}

// Mixed absolute and relative motion keeps its order and goes out only at
// frame, in both directions.
func TestVirtualPointerMixedMotionWaitsForFrame(t *testing.T) {
	for _, absFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "abs-rel", false: "rel-abs"}[absFirst], func(t *testing.T) {
			s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
			c, p := virtualMover(t, s, dir, false)
			abs := func() { requestProtocol(t, c, p, vpAbsolute, uint32(1), uint32(1), uint32(1), uint32(4), uint32(4)) }
			rel := func() { requestProtocol(t, c, p, vpMotion, uint32(1), fixed(3), fixed(4)) }
			if absFirst {
				abs()
				rel()
				rel()
			} else {
				rel()
				abs()
			}
			virtualEvents(t, s, c, events, 0)
			requestProtocol(t, c, p, vpFrame)
			got := virtualEvents(t, s, c, events, 2)
			if got[0].Absolute != absFirst || got[1].Absolute == absFirst {
				t.Fatalf("order %+v", got)
			}
			rv := got[1]
			if !absFirst {
				rv = got[0]
			}
			m := rv.Event.(ports.PointerMotion)
			want := 3.0
			if absFirst {
				want = 6
			}
			if m.DX != want {
				t.Fatalf("relative %+v want dx %v", m, want)
			}
		})
	}
}

// Held buttons are bounded across valid frames: presses past the limit and
// codes outside the evdev button range are dropped, the pointer stays usable.
func TestVirtualPointerHeldLimit(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	for i := uint32(0); i < maxVirtualHeld+4; i++ {
		requestProtocol(t, c, p, vpButton, i, 0x100+i, uint32(1))
		requestProtocol(t, c, p, vpFrame)
	}
	if got := virtualEvents(t, s, c, events, maxVirtualHeld); len(got) != maxVirtualHeld {
		t.Fatalf("forwarded %d presses", len(got))
	}
	for _, b := range []uint32{0, 0xff, 0x152, 0xffffffff} {
		requestProtocol(t, c, p, vpButton, uint32(1), b, uint32(1))
	}
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 0)
	// A release frees a slot for a new press.
	requestProtocol(t, c, p, vpButton, uint32(2), uint32(0x100), uint32(0))
	requestProtocol(t, c, p, vpButton, uint32(2), uint32(0x151), uint32(1))
	requestProtocol(t, c, p, vpFrame)
	got := virtualEvents(t, s, c, events, 2)
	if b := got[1].Event.(ports.PointerButton); b.Button != 0x151 || !b.Pressed {
		t.Fatalf("press after release %+v", b)
	}
}

// A client without CapPointer gets an inert pointer, on both create
// requests: nothing reaches core and no request is a protocol error, not
// even an invalid axis. A listed client drives the seat.
func TestVirtualPointerPermission(t *testing.T) {
	for _, withOutput := range []bool{false, true} {
		for name, tc := range map[string]struct {
			setup []func(*Server)
			moves bool
		}{
			"no store":  {nil, false},
			"other cap": {[]func(*Server){withCaps(t, domain.CapKeyboard)}, false},
			"listed":    {[]func(*Server){withCaps(t, domain.CapPointer)}, true},
		} {
			t.Run(map[bool]string{false: "layout/", true: "with-output/"}[withOutput]+name, func(t *testing.T) {
				denials := make(chan domain.PermissionDenial, 4)
				setup := append(tc.setup, func(s *Server) { s.denials = denials })
				s, events, _, dir := keyboardServer(t, setup...)
				c, p := virtualMover(t, s, dir, withOutput)
				roundtrip(t, c)
				checkCreateDenial(t, denials, domain.CapPointer, !tc.moves)
				if !tc.moves {
					requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestAxis, uint32(1), uint32(7), fixed(1))
					requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestAxisSource, uint32(99))
				}
				requestProtocol(t, c, p, vpMotion, uint32(1), fixed(3), fixed(4))
				requestProtocol(t, c, p, vpButton, uint32(1), btnLeftCode, uint32(1))
				requestProtocol(t, c, p, vpFrame)
				want := 0
				if tc.moves {
					want = 2
				}
				virtualEvents(t, s, c, events, want)
				_ = c.Close()
				if tc.moves {
					if b := nextEvent[ports.VirtualPointerInput](t, events).Event.(ports.PointerButton); b.Pressed {
						t.Fatalf("release on disconnect %+v", b)
					}
				}
				if got := eventsThroughBarrier[ports.VirtualPointerInput](t, s, events); len(got) != 0 {
					t.Fatalf("events after disconnect %+v", got)
				}
			})
		}
	}
}

// Revoking CapPointer mid-press releases the held button at once; the
// pointer is inert from then on, and its destruction releases nothing more.
func TestVirtualPointerRevokeReleases(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, vpButton, uint32(1), btnLeftCode, uint32(1))
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 1)
	requestProtocol(t, c, p, vpMotion, uint32(2), fixed(1), fixed(1)) // unframed: discarded
	roundtrip(t, c)

	swapPolicy(t, s, domain.CapKeyboard)
	got := eventsThroughBarrier[ports.VirtualPointerInput](t, s, events)
	if len(got) != 1 {
		t.Fatalf("revoke events %+v, want one release", got)
	}
	if b, ok := got[0].Event.(ports.PointerButton); !ok || b.Button != btnLeftCode || b.Pressed {
		t.Fatalf("revoke event %+v", got[0])
	}

	requestProtocol(t, c, p, vpButton, uint32(3), uint32(0x111), uint32(1))
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 0)
	swapPolicy(t, s, domain.CapPointer) // granting again does not revive it
	requestProtocol(t, c, p, vpButton, uint32(4), uint32(0x111), uint32(1))
	requestProtocol(t, c, p, vpFrame)
	requestProtocol(t, c, p, wlrvirtualpointer.ZwlrVirtualPointerV1RequestDestroy)
	virtualEvents(t, s, c, events, 0)
}

// A request on a revoked verdict revokes too: a policy swapped in without
// running the revalidators still stops the pointer at its next request and
// releases what it held.
func TestVirtualPointerRequestRechecks(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapPointer))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, vpButton, uint32(1), btnLeftCode, uint32(1))
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 1)
	store := permStore(t, "")
	if !s.display.Do(func() { s.permissions = store }) {
		t.Fatal("display stopped")
	}
	requestProtocol(t, c, p, vpMotion, uint32(2), fixed(1), fixed(1))
	requestProtocol(t, c, p, vpFrame)
	got := virtualEvents(t, s, c, events, 1)
	if b, ok := got[0].Event.(ports.PointerButton); !ok || b.Pressed {
		t.Fatalf("event %+v, want only the release", got[0])
	}
}

// A pointer created without CapPointer waits, then drives the seat once a
// grant arrives, without reconnecting.
func TestVirtualPointerWaitsForGrant(t *testing.T) {
	s, events, _, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard))
	c, p := virtualMover(t, s, dir, false)
	requestProtocol(t, c, p, vpButton, uint32(1), btnLeftCode, uint32(1))
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 0)
	swapPolicy(t, s, domain.CapPointer)
	requestProtocol(t, c, p, vpButton, uint32(2), btnLeftCode, uint32(1))
	requestProtocol(t, c, p, vpFrame)
	virtualEvents(t, s, c, events, 1)
}
