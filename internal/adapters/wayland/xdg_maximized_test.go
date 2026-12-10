package wayland

import (
	"encoding/binary"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/go-wayland-bindings/server/xdgshell"
	"github.com/bnema/neferwl/internal/ports"
)

// maximizedConfigure records whether each xdg_toplevel configure carries
// the maximized state.
type maximizedConfigure struct {
	wlturbo.BaseProxy
	maximized []bool
}

func (p *maximizedConfigure) Dispatch(e *wlturbo.Event) {
	if e.Opcode != uint16(xdgshell.ToplevelEventConfigure) {
		return
	}
	e.Int32()
	e.Int32()
	states, on := e.Array(), false
	for ; len(states) >= 4; states = states[4:] {
		on = on || binary.LittleEndian.Uint32(states[:4]) == uint32(xdgshell.ToplevelStateMaximized)
	}
	p.maximized = append(p.maximized, on)
}

// A strict-size window drawn at its output's size is told maximized (Wine
// ignores tiled-only sizes then); once it commits a smaller size, the
// configure is sent once more without it, and not again.
func TestMaximizedFollowsScreenSizedCommit(t *testing.T) {
	s, events, dir := outputSizedServer(t, 4, 4)
	c := protocolClient(t, s, dir)
	comp := bindProtocol(t, c, "wl_compositor")
	wm := bindVersion(t, c, "xdg_wm_base", 2)
	big := shmBufferSized(t, c, 4, 4)
	small := shmBufferSized(t, c, 2, 2)
	p := &maximizedConfigure{}
	surf, xdg, serials := xdgWindow(t, c, comp, wm, big, func(xdg uint32) {
		top := c.AllocateID()
		p.SetID(top)
		registerWireProxy(c, p)
		requestProtocol(t, c, xdg, xdgshell.SurfaceRequestGetToplevel, top)
	})
	ackAndAttach(t, c, surf, xdg, big, serials)
	w := mapped(t, events, 2*time.Second)
	sync := func() {
		t.Helper()
		if !s.display.Do(func() {}) {
			t.Fatal("server stopped")
		}
		if err := c.Roundtrip(); err != nil {
			t.Fatal(err)
		}
	}
	p.maximized = nil
	if !s.display.Do(func() {
		s.apply(ports.ConfigureWindow{ID: w.ID, Serial: 1, Width: 2, Height: 2, Floating: true, Imposed: true, Output: "HEADLESS-1", Visible: true})
	}) {
		t.Fatal("server stopped")
	}
	sync()
	if len(p.maximized) != 1 || !p.maximized[0] {
		t.Fatalf("screen-sized configure maximized %v, want [true]", p.maximized)
	}
	requestProtocol(t, c, xdg, xdgshell.SurfaceRequestAckConfigure, <-serials)
	requestProtocol(t, c, surf, wayland.SurfaceRequestAttach, small, int32(0), int32(0))
	requestProtocol(t, c, surf, wayland.SurfaceRequestCommit)
	sync()
	if len(p.maximized) != 2 || p.maximized[1] {
		t.Fatalf("after shrinking maximized %v, want [true false]", p.maximized)
	}
	requestProtocol(t, c, xdg, xdgshell.SurfaceRequestAckConfigure, <-serials)
	requestProtocol(t, c, surf, wayland.SurfaceRequestCommit)
	sync()
	if len(p.maximized) != 2 {
		t.Fatalf("restated again: %v", p.maximized)
	}
}
