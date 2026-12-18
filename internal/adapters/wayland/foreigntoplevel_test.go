package wayland

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	wlr "github.com/bnema/go-wayland-bindings/server/wlrforeigntoplevelmanagement"
	"github.com/bnema/go-wayland-bindings/server/xdgshell"
	"github.com/bnema/neferwl/internal/ports"
)

// toplevelManagerEvents registers a handle proxy for each announced toplevel.
type toplevelManagerEvents struct {
	wlturbo.BaseProxy
	client  *wlturbo.Display
	handles chan uint32
	events  chan string
}

func (p *toplevelManagerEvents) Dispatch(e *wlturbo.Event) {
	if e.Opcode != uint16(wlr.ZwlrForeignToplevelManagerV1EventToplevel) {
		return
	}
	id := e.Uint32()
	h := &toplevelHandleEvents{events: p.events}
	h.SetID(id)
	registerWireProxy(p.client, h)
	p.handles <- id
}

// toplevelHandleEvents records handle events as text.
type toplevelHandleEvents struct {
	wlturbo.BaseProxy
	events chan string
}

func (p *toplevelHandleEvents) Dispatch(e *wlturbo.Event) {
	switch uint32(e.Opcode) {
	case wlr.ZwlrForeignToplevelHandleV1EventTitle:
		p.events <- "title " + e.String()
	case wlr.ZwlrForeignToplevelHandleV1EventAppId:
		p.events <- "app_id " + e.String()
	case wlr.ZwlrForeignToplevelHandleV1EventOutputEnter:
		p.events <- "output_enter"
	case wlr.ZwlrForeignToplevelHandleV1EventOutputLeave:
		p.events <- "output_leave"
	case wlr.ZwlrForeignToplevelHandleV1EventState:
		var states []uint32
		for b := e.Array(); len(b) >= 4; b = b[4:] {
			states = append(states, binary.NativeEndian.Uint32(b))
		}
		p.events <- fmt.Sprint("state ", states)
	case wlr.ZwlrForeignToplevelHandleV1EventDone:
		p.events <- "done"
	case wlr.ZwlrForeignToplevelHandleV1EventClosed:
		p.events <- "closed"
	}
}

// takeEvents returns the handle events received up to the next done or
// closed, after a roundtrip.
func takeEvents(t *testing.T, c *wlturbo.Display, events chan string) []string {
	t.Helper()
	var got []string
	dispatchUntil(t, c, func() bool {
		for len(events) > 0 {
			ev := <-events
			got = append(got, ev)
			if ev == "done" || ev == "closed" {
				return true
			}
		}
		return false
	})
	return got
}

//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestForeignToplevel(t *testing.T) {
	s, events, commands, dir := lifecycleServer(t)
	c := protocolClient(t, s, dir)
	out := bindVersion(t, c, "wl_output", 4)
	registerProtocol(t, c, out)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	mapWindow := surfaceMapper(t, c, events)
	w, surf, xdg := mapWindow()
	// Core configures below are not acked: drop them.
	registerProtocol(t, c, xdg)
	// surfaceMapper allocates the wl_surface, xdg_surface and xdg_toplevel in order.
	top := xdg + 1
	requestProtocol(t, c, top, xdgshell.ToplevelRequestSetTitle, "editor")
	requestProtocol(t, c, top, xdgshell.ToplevelRequestSetAppId, "app.editor")

	// A window mapped before the bind is announced.
	manager := bindVersion(t, c, "zwlr_foreign_toplevel_manager_v1", 3)
	p := &toplevelManagerEvents{client: c, handles: make(chan uint32, 4), events: make(chan string, 64)}
	p.SetID(manager)
	registerWireProxy(c, p)
	if got, want := takeEvents(t, c, p.events), []string{"title editor", "app_id app.editor", "state []", "done"}; !slices.Equal(got, want) {
		t.Fatalf("announce = %q, want %q", got, want)
	}
	handle := <-p.handles

	// Core configures it fullscreen and focused on the output.
	commands <- ports.ConfigureWindow{ID: w.ID, Width: 1920, Height: 1080, Fullscreen: true, Activated: true, Output: "HEADLESS-1"}
	want := []string{fmt.Sprint("state ", []uint32{uint32(wlr.ZwlrForeignToplevelHandleV1StateActivated), uint32(wlr.ZwlrForeignToplevelHandleV1StateFullscreen)}), "output_enter", "done"}
	if got := takeEvents(t, c, p.events); !slices.Equal(got, want) {
		t.Fatalf("fullscreen = %q, want %q", got, want)
	}
	commands <- ports.ConfigureWindow{ID: w.ID, Width: 960, Height: 1080, Output: "HEADLESS-1"}
	want = []string{fmt.Sprint("state ", []uint32{uint32(wlr.ZwlrForeignToplevelHandleV1StateMaximized)}), "done"}
	if got := takeEvents(t, c, p.events); !slices.Equal(got, want) {
		t.Fatalf("tiled = %q, want %q", got, want)
	}
	requestProtocol(t, c, top, xdgshell.ToplevelRequestSetTitle, "editor - file")
	if title := clientEvent[ports.WindowTitle](t, events); title.ID != w.ID || title.Title != "editor" {
		t.Fatal(title)
	}
	if title := clientEvent[ports.WindowTitle](t, events); title.ID != w.ID || title.Title != "editor - file" {
		t.Fatal(title)
	}
	if got, want := takeEvents(t, c, p.events), []string{"title editor - file", "done"}; !slices.Equal(got, want) {
		t.Fatalf("title = %q, want %q", got, want)
	}

	// Requests reach core as the xdg-shell and xdg-activation messages.
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestSetFullscreen, uint32(0))
	if ev := clientEvent[ports.WindowFullscreenRequest](t, events); ev != (ports.WindowFullscreenRequest{ID: w.ID, Fullscreen: true, External: true}) {
		t.Fatalf("set_fullscreen = %#v", ev)
	}
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestUnsetFullscreen)
	if ev := clientEvent[ports.WindowFullscreenRequest](t, events); ev != (ports.WindowFullscreenRequest{ID: w.ID, External: true}) {
		t.Fatalf("unset_fullscreen = %#v", ev)
	}
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestActivate, seat)
	if ev := clientEvent[ports.WindowActivate](t, events); ev.ID != w.ID {
		t.Fatalf("activate = %#v", ev)
	}

	// Unmapping closes the handle; requests on it are then ignored.
	requestProtocol(t, c, surf, wayland.SurfaceRequestAttach, uint32(0), int32(0), int32(0))
	requestProtocol(t, c, surf, wayland.SurfaceRequestCommit)
	if got, want := takeEvents(t, c, p.events), []string{"closed"}; !slices.Equal(got, want) {
		t.Fatalf("unmap = %q, want %q", got, want)
	}
	unmapped(t, events, w.ID)

	// Remapping the same toplevel announces a new handle; the closed one
	// stays inert although the window ID is the same.
	serials := make(chan uint32, 8)
	xp := &configureProxy{serial: serials}
	xp.SetID(xdg)
	registerWireProxy(c, xp)
	requestProtocol(t, c, surf, wayland.SurfaceRequestCommit)
	ackAndAttach(t, c, surf, xdg, shmBuffer(t, c), serials)
	// Core learns it is a remap: window rules only place a first map.
	if w.Remap {
		t.Fatal("first map flagged as a remap")
	}
	if again := mapped(t, events, 2*time.Second); again.ID != w.ID || !again.Remap {
		t.Fatalf("remapped as %+v, want ID %d and Remap", again, w.ID)
	}
	if got := takeEvents(t, c, p.events); len(got) == 0 || got[len(got)-1] != "done" {
		t.Fatalf("remap = %q", got)
	}
	remapped := <-p.handles
	if remapped == handle {
		t.Fatal("remap reused the closed handle")
	}
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestActivate, seat)
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestClose)
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestSetRectangle, surf, int32(0), int32(0), int32(-1), int32(1))
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestDestroy)
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Fatalf("event from a closed handle: %#v", ev)
	case <-waylandDeadline(100 * time.Millisecond):
	}
	requestProtocol(t, c, remapped, wlr.ZwlrForeignToplevelHandleV1RequestActivate, seat)
	if ev := clientEvent[ports.WindowActivate](t, events); ev.ID != w.ID {
		t.Fatalf("activate remapped = %#v", ev)
	}

	// A window mapped after the bind is announced too.
	mapWindow()
	if got := takeEvents(t, c, p.events); len(got) == 0 || got[len(got)-1] != "done" {
		t.Fatalf("new window = %q", got)
	}
}

// Fullscreen is a version 2 state: version 1 clients never see it.
func TestForeignToplevelV1HidesFullscreen(t *testing.T) {
	s, events, commands, dir := lifecycleServer(t)
	c := protocolClient(t, s, dir)
	w, _, xdg := surfaceMapper(t, c, events)()
	registerProtocol(t, c, xdg)
	manager := bindVersion(t, c, "zwlr_foreign_toplevel_manager_v1", 1)
	p := &toplevelManagerEvents{client: c, handles: make(chan uint32, 4), events: make(chan string, 64)}
	p.SetID(manager)
	registerWireProxy(c, p)
	takeEvents(t, c, p.events)
	commands <- ports.ConfigureWindow{ID: w.ID, Width: 1920, Height: 1080, Fullscreen: true, Activated: true}
	want := []string{fmt.Sprint("state ", []uint32{uint32(wlr.ZwlrForeignToplevelHandleV1StateActivated)}), "done"}
	if got := takeEvents(t, c, p.events); !slices.Equal(got, want) {
		t.Fatalf("v1 fullscreen = %q, want %q", got, want)
	}
}

func TestForeignToplevelInvalidRectangle(t *testing.T) {
	s, events, _, dir := lifecycleServer(t)
	c := protocolClient(t, s, dir)
	_, surf, _ := surfaceMapper(t, c, events)()
	manager := bindVersion(t, c, "zwlr_foreign_toplevel_manager_v1", 3)
	p := &toplevelManagerEvents{client: c, handles: make(chan uint32, 4), events: make(chan string, 64)}
	p.SetID(manager)
	registerWireProxy(c, p)
	takeEvents(t, c, p.events)
	handle := <-p.handles
	requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestSetRectangle, surf, int32(0), int32(0), int32(-1), int32(1))
	expectProtocolError(t, c, handle, uint32(wlr.ZwlrForeignToplevelHandleV1ErrorInvalidRectangle))
}

func TestForeignToplevelRetainedHandlePermission(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "policy swap before watcher"
		if stop {
			name = "stop then revoke"
		}
		t.Run(name, func(t *testing.T) {
			s, events, _, dir := lifecycleServer(t)
			c := protocolClient(t, s, dir)
			seat := bindProtocol(t, c, "wl_seat")
			registerProtocol(t, c, seat)
			surfaceMapper(t, c, events)()
			manager := bindVersion(t, c, "zwlr_foreign_toplevel_manager_v1", 3)
			p := &toplevelManagerEvents{client: c, handles: make(chan uint32, 4), events: make(chan string, 64)}
			p.SetID(manager)
			registerWireProxy(c, p)
			takeEvents(t, c, p.events)
			handle := <-p.handles
			if stop {
				requestProtocol(t, c, manager, wlr.ZwlrForeignToplevelManagerV1RequestStop)
				if got := takeEvents(t, c, p.events); !slices.Equal(got, []string{"closed"}) {
					t.Fatalf("stop sent %q, want closed", got)
				}
			}
			setPermissions(t, s, permStore(t, ""), stop)
			requestProtocol(t, c, handle, wlr.ZwlrForeignToplevelHandleV1RequestActivate, seat)
			roundtrip(t, c)
			for len(events) != 0 {
				if ev, ok := (<-events).(ports.WindowActivate); ok {
					t.Fatalf("retained handle activated window %v", ev.ID)
				}
			}
		})
	}
}
