package wayland

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/go-wayland-bindings/server/xdgshell"
	"github.com/bnema/neferwl/internal/domain"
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

// maximizedRig is a toplevel on a 4×4 output that draws 4×4 (output-sized)
// or 2×2 buffers.
type maximizedRig struct {
	s          *Server
	c          *wlturbo.Display
	p          *maximizedConfigure
	surf, xdg  uint32
	big, small uint32
	serials    chan uint32
	id         domain.WindowID
}

func newMaximizedRig(t *testing.T, xdgVersion uint32) *maximizedRig {
	t.Helper()
	s, events, dir := outputSizedServer(t, 4, 4)
	c := protocolClient(t, s, dir)
	comp := bindProtocol(t, c, "wl_compositor")
	wm := bindVersion(t, c, "xdg_wm_base", xdgVersion)
	r := &maximizedRig{s: s, c: c, p: &maximizedConfigure{}, big: shmBufferSized(t, c, 4, 4), small: shmBufferSized(t, c, 2, 2)}
	r.surf, r.xdg, r.serials = xdgWindow(t, c, comp, wm, r.big, func(xdg uint32) {
		top := c.AllocateID()
		r.p.SetID(top)
		registerWireProxy(c, r.p)
		requestProtocol(t, c, xdg, xdgshell.SurfaceRequestGetToplevel, top)
	})
	ackAndAttach(t, c, r.surf, r.xdg, r.big, r.serials)
	r.id = mapped(t, events, 2*time.Second).ID
	r.p.maximized = nil
	return r
}

func (r *maximizedRig) sync(t *testing.T) {
	t.Helper()
	if !r.s.display.Do(func() {}) {
		t.Fatal("server stopped")
	}
	if err := r.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
}

// configure applies a core configure of the stash size (2×2).
func (r *maximizedRig) configure(t *testing.T, serial uint64) {
	t.Helper()
	if !r.s.display.Do(func() {
		r.s.apply(ports.ConfigureWindow{ID: r.id, Serial: serial, Width: 2, Height: 2, Floating: true, Imposed: true, Output: "HEADLESS-1", Visible: true})
	}) {
		t.Fatal("server stopped")
	}
	r.sync(t)
}

// commit acks every configure and commits buffer (0: the same one).
func (r *maximizedRig) commit(t *testing.T, buffer uint32) {
	t.Helper()
	for len(r.serials) > 0 {
		requestProtocol(t, r.c, r.xdg, xdgshell.SurfaceRequestAckConfigure, <-r.serials)
	}
	if buffer != 0 {
		requestProtocol(t, r.c, r.surf, wayland.SurfaceRequestAttach, buffer, int32(0), int32(0))
	}
	requestProtocol(t, r.c, r.surf, wayland.SurfaceRequestCommit)
	r.sync(t)
}

func (r *maximizedRig) want(t *testing.T, step string, want ...bool) {
	t.Helper()
	if !slices.Equal(r.p.maximized, want) {
		t.Fatalf("%s: maximized %v, want %v", step, r.p.maximized, want)
	}
}

// A strict-size window drawn at its output's size is told maximized (Wine
// ignores tiled-only sizes then); once it commits a smaller size, the
// configure is sent once more without it, and not again.
func TestMaximizedFollowsScreenSizedCommit(t *testing.T) {
	r := newMaximizedRig(t, 2)
	r.configure(t, 1)
	r.want(t, "screen-sized", true)
	r.commit(t, r.small)
	r.want(t, "shrunk", true, false)
	r.commit(t, 0)
	r.want(t, "same size", true, false)
}

// A client that grows back to its output's size whenever the maximized state
// drops gets it back once and keeps it for that core configure, whichever
// size it was drawn at when the configure came: no configure loop.
func TestMaximizedHeldForFlippingClient(t *testing.T) {
	t.Run("configured screen-sized", func(t *testing.T) {
		r := newMaximizedRig(t, 2)
		r.configure(t, 1)
		r.commit(t, r.small) // honours maximized at 2×2
		r.commit(t, r.big)   // grows back once tiled-only
		r.commit(t, r.small)
		r.commit(t, r.big)
		r.want(t, "flipping", true, false, true)
	})
	t.Run("configured small", func(t *testing.T) {
		r := newMaximizedRig(t, 2)
		r.commit(t, r.small)
		r.p.maximized = nil
		r.configure(t, 1)
		r.commit(t, r.big)
		r.commit(t, r.small)
		r.commit(t, r.big)
		r.want(t, "flipping", false, true)
	})
	t.Run("new core configure", func(t *testing.T) {
		r := newMaximizedRig(t, 2)
		r.configure(t, 1)
		r.commit(t, r.small)
		r.commit(t, r.big)
		r.commit(t, r.small)
		r.configure(t, 2) // the hold ends with its core configure
		r.want(t, "next", true, false, true, false)
	})
}

// A v1 client has no tiled states: it is always told maximized, and a size
// crossing resends nothing.
func TestMaximizedV1NoRestate(t *testing.T) {
	r := newMaximizedRig(t, 1)
	r.configure(t, 1)
	r.commit(t, r.small)
	r.commit(t, r.big)
	r.want(t, "v1", true)
}

// A remapped toplevel is never sent the previous mapping's configure
// before core configures it again.
func TestRemapDoesNotReplayLastConfigure(t *testing.T) {
	r := newMaximizedRig(t, 2)
	r.configure(t, 1)
	r.commit(t, r.small)
	r.want(t, "mapped", true, false)
	requestProtocol(t, r.c, r.surf, wayland.SurfaceRequestAttach, uint32(0), int32(0), int32(0))
	r.commit(t, 0) // unmapped
	r.p.maximized = nil
	requestProtocol(t, r.c, r.surf, wayland.SurfaceRequestCommit)
	r.sync(t)
	r.commit(t, r.big) // remapped at the output's size
	r.commit(t, r.small)
	r.want(t, "remap", false) // the bootstrap configure only
}

// When an output shrinks under a window that keeps its size, the window
// covers it now and is told maximized once.
func TestMaximizedFollowsOutputResize(t *testing.T) {
	r := newMaximizedRig(t, 2)
	r.configure(t, 1)
	r.commit(t, r.small)
	r.want(t, "shrunk", true, false)
	if !r.s.display.Do(func() {
		r.s.setOutputs(ports.SetOutputs{Outputs: domain.Layout{{Info: domain.OutputInfo{Name: "HEADLESS-1", Width: 2, Height: 2}, Width: 2, Height: 2, Scale: 1}}, Focused: "HEADLESS-1"})
	}) {
		t.Fatal("server stopped")
	}
	r.sync(t)
	r.want(t, "output shrunk", true, false, true)
}
