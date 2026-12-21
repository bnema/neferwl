package wayland

import (
	"encoding/binary"
	"slices"

	"bnema.dev/purego-libwayland/server"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/go-wayland-bindings/server/xdgshell"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

func registerXDG(d *server.Display, s *Server) error {
	return xdgshell.NewWmBaseGlobal(d, 6, func(c server.Client, v, id uint32) {
		if _, err := xdgshell.NewWmBase(c, int32(v), id, wm{s}); err != nil {
			s.log.Warn().Err(err).Msg("create xdg_wm_base")
		}
	})
}

type wm struct{ server *Server }

func (wm) Destroy(*xdgshell.WmBase)      {}
func (wm) Pong(*xdgshell.WmBase, uint32) {}
func (m wm) CreatePositioner(r *xdgshell.WmBase, id uint32) {
	p := &positioner{}
	if res, err := xdgshell.NewPositioner(r.Client(), r.Version(), id, p); err == nil {
		m.server.positioners[res.Resource] = p
		res.OnDestroy = func() { delete(m.server.positioners, res.Resource) }
	}
}
func (m wm) GetXdgSurface(r *xdgshell.WmBase, id uint32, w *wayland.Surface) {
	if w == nil {
		return
	}
	state := m.server.surfaces[w.Resource]
	if state == nil {
		return
	}
	if state.kind != roleNone && state.kind != roleXDG || state.xdg != nil {
		r.PostError(uint32(xdgshell.WmBaseErrorRole), "surface already has role")
		return
	}
	x := &xdgSurface{wm: r, server: m.server, surface: state}
	resource, err := xdgshell.NewSurface(r.Client(), r.Version(), id, x)
	if err == nil {
		x.resource = resource
		state.kind = roleXDG
		state.xdg = x
		resource.OnDestroy = func() { state.xdg = nil; state.role = nil }
	}

}

// positioner is an xdg_positioner: popups copy it when they use it.
type positioner struct {
	p                  domain.Positioner
	sizeSet, anchorSet bool
}

func (*positioner) Destroy(*xdgshell.Positioner) {}
func (p *positioner) SetSize(r *xdgshell.Positioner, w, h int32) {
	if w <= 0 || h <= 0 {
		r.PostError(uint32(xdgshell.PositionerErrorInvalidInput), "size must be positive")
		return
	}
	p.p.Width, p.p.Height, p.sizeSet = int(w), int(h), true
}
func (p *positioner) SetAnchorRect(r *xdgshell.Positioner, x, y, w, h int32) {
	if w < 0 || h < 0 {
		r.PostError(uint32(xdgshell.PositionerErrorInvalidInput), "anchor rect size must not be negative")
		return
	}
	p.p.AnchorRect, p.anchorSet = domain.Rect{X: int(x), Y: int(y), W: int(w), H: int(h)}, true
}
func (p *positioner) SetAnchor(r *xdgshell.Positioner, v uint32) {
	if v > ports.EdgeBottomRight {
		r.PostError(uint32(xdgshell.PositionerErrorInvalidInput), "invalid anchor")
		return
	}
	p.p.Anchor = v
}
func (p *positioner) SetGravity(r *xdgshell.Positioner, v uint32) {
	if v > ports.EdgeBottomRight {
		r.PostError(uint32(xdgshell.PositionerErrorInvalidInput), "invalid gravity")
		return
	}
	p.p.Gravity = v
}
func (p *positioner) SetConstraintAdjustment(_ *xdgshell.Positioner, v uint32) { p.p.Adjust = v }
func (p *positioner) SetOffset(_ *xdgshell.Positioner, x, y int32) {
	p.p.OffsetX, p.p.OffsetY = int(x), int(y)
}

// Reactive popups, parent size and parent configure hints are not used:
// core places popups when they are created or repositioned.
func (*positioner) SetReactive(*xdgshell.Positioner)                 {}
func (*positioner) SetParentSize(*xdgshell.Positioner, int32, int32) {}
func (*positioner) SetParentConfigure(*xdgshell.Positioner, uint32)  {}

// positionerOf returns a complete positioner, or posts invalid_positioner.
func (s *Server) positionerOf(wm *xdgshell.WmBase, p *xdgshell.Positioner) (domain.Positioner, bool) {
	if p != nil && p.Resource != nil {
		if state := s.positioners[p.Resource]; state != nil && state.sizeSet && state.anchorSet {
			return state.p, true
		}
	}
	if wm != nil {
		wm.PostError(uint32(xdgshell.WmBaseErrorInvalidPositioner), "incomplete positioner")
	}
	return domain.Positioner{}, false
}

type configureSerial struct {
	wire uint32
	core uint64
}

type xdgSurface struct {
	wm         *xdgshell.WmBase
	resource   *xdgshell.Surface
	server     *Server
	surface    *surface
	configured bool
	acked      bool
	window     *window
	serials    []configureSerial
	ackedCore  uint64
	// geometry is the committed window geometry: the visible window inside
	// client shadows. Empty means the whole surface.
	geometry, pendingGeometry domain.Rect
}

func (x *xdgSurface) Destroy(r *xdgshell.Surface) {
	if x.window != nil {
		r.PostError(uint32(xdgshell.SurfaceErrorDefunctRoleObject), "role object still exists")
	}
}

// window is an xdg_toplevel, or an xdg_popup when popup is set.
type window struct {
	id       domain.WindowID
	toplevel *xdgshell.Toplevel
	popup    *popup
	xdg      *xdgSurface
	// x11 is set for the window of an X11 client (x11window.go).
	x11          *x11Window
	appID, title string
	mapped       bool
	// closed is set once the window is being destroyed (closeWindow);
	// life marks its client's teardown (client_disconnected).
	closed bool
	life   *clientLife
	// initialFullscreen keeps the last request until the first map.
	initialFullscreen bool
	// gen counts the mappings: an unmap and a remap is a new toplevel to
	// ext-foreign-toplevel-list (identifier) and to its capture sources.
	gen uint32
	// parent is set_parent (dialogs); min and max are the size hints.
	parent *window
	// dialog is set while an xdg_dialog_v1 object exists for the
	// toplevel; modal is its state.
	dialog, modal  bool
	minW, minH     int32
	maxW, maxH     int32
	floating       bool
	floatW, floatH int  // size last sent to core
	sized          bool // the first committed size after a map was sent
	// last is the most recent core configure, resent when decoration mode changes.
	last                  ports.ConfigureWindow
	hasLast               bool
	lastCommittedReported uint64
	// sentMaximized is set while the last configure carried the maximized
	// state; drawnW and drawnH are the committed size it was decided on.
	// heldFor is the core configure whose maximized state a resend put
	// back: it is held until the next one, so a client that flips its
	// size with the state cannot loop.
	sentMaximized  bool
	drawnW, drawnH int
	heldFor        uint64
	// lastGen is the mapping (gen) last was sent for: core configures a
	// new mapping from scratch, so an older last is never replayed.
	lastGen uint32
}

// currentLast reports whether last belongs to the current mapping: an
// unmapped window has none until core configures its next one.
func (w *window) currentLast() bool { return w.mapped && w.hasLast && w.lastGen == w.gen }

// sendXDGConfigure sends w.last as xdg_toplevel + xdg_surface configure.
func (w *window) sendXDGConfigure() {
	c := w.last
	w.drawnW, w.drawnH = w.size()
	w.sentMaximized = w.wantsMaximized(w.drawnW, w.drawnH) || w.held() && w.sentMaximized
	w.toplevel.SendConfigure(int32(c.Width), int32(c.Height), toplevelStates(c, w.toplevel.Version(), w.sentMaximized))
	s := w.xdg.server
	s.serial++
	w.xdg.resource.SendConfigure(s.serial)
	w.xdg.serials = append(w.xdg.serials, configureSerial{wire: s.serial, core: c.Serial})
}

// strictSize reports whether configure c imposes its size: a tile or a
// core-sized float, not fullscreen.
func strictSize(c ports.ConfigureWindow) bool {
	return !c.Fullscreen && (!c.Floating || c.Imposed)
}

// wantsMaximized reports whether the last configure goes with the maximized
// state for a client drawn fw×fh: a strict size, and a client drawn at its
// output's size (Wine then ignores a size without it) or one too old for
// tiled states.
func (w *window) wantsMaximized(fw, fh int) bool {
	return strictSize(w.last) && (w.toplevel.Version() < 2 || w.screenSized(fw, fh))
}

// held reports whether a resend put the maximized state back for the last
// core configure (restateMaximized).
func (w *window) held() bool { return w.heldFor != 0 && w.heldFor == w.last.Serial }

// restateMaximized resends the last configure of an xdg toplevel when its
// committed size changed what wantsMaximized answers since it was sent.
// With hold, a maximized state a resend put back is kept for that core
// configure (heldFor): a client that grows back once the state drops is
// left maximized. An output resize restates without hold: the client did
// not flip, the output changed.
func (w *window) restateMaximized(hold bool) {
	if w.xdg == nil || w.toplevel == nil || !w.currentLast() || !w.toplevelAlive() || !w.alive() {
		return
	}
	fw, fh := w.size()
	if fw == w.drawnW && fh == w.drawnH {
		return
	}
	w.drawnW, w.drawnH = fw, fh
	want := w.wantsMaximized(fw, fh)
	if want == w.sentMaximized || !want && w.held() {
		return
	}
	if want && hold {
		w.heldFor = w.last.Serial
	}
	w.sendXDGConfigure()
}

// toplevelStates encodes the xdg_toplevel states of configure c; maximize
// adds the maximized state to a strict size (strictSize).
func toplevelStates(c ports.ConfigureWindow, version int32, maximize bool) []byte {
	var states []byte
	add := func(st xdgshell.ToplevelState) {
		states = binary.LittleEndian.AppendUint32(states, uint32(st))
	}
	if c.Fullscreen {
		add(xdgshell.ToplevelStateFullscreen)
	}
	if c.Activated {
		add(xdgshell.ToplevelStateActivated)
	}
	if c.Demand.Suspended() && version >= 6 {
		add(xdgshell.ToplevelStateSuspended)
	}
	if !strictSize(c) {
		return states
	}
	// Core owns the size of tiles and core-sized floats. The tiled states
	// tell clients to keep to it: Wine ignores a size without any state, and
	// one with only tiled states on a window drawn at a screen's size, so
	// maximized is added then (maximize). Not always: Wine apps draw their
	// Win32 resize frame while maximized. v1 clients have no tiled states.
	if maximize || version < 2 {
		add(xdgshell.ToplevelStateMaximized)
	}
	if version >= 2 {
		for _, st := range []xdgshell.ToplevelState{xdgshell.ToplevelStateTiledLeft, xdgshell.ToplevelStateTiledRight, xdgshell.ToplevelStateTiledTop, xdgshell.ToplevelStateTiledBottom} {
			add(st)
		}
	}
	return states
}

func (w *window) unmap() {
	s := w.srv()
	if s.seat.pointerFocus == w.id {
		s.changePointerFocus(0, 0, 0)
	}
	if s.seat.focused == w.id {
		s.changeFocus(0)
	}
	if !w.mapped {
		return
	}
	w.mapped = false
	if w.popup == nil && !w.closed {
		s.log.Info().Uint64("id", uint64(w.id)).Str("app_id", w.appID).Msg("window unmapped")
	}
	s.toplevelClosed(w.id)
	if surf := w.surf(); surf != nil {
		surf.resetInputEmission()
	}
	if x := w.xdg; x != nil {
		x.configured = false
		x.acked = false
		x.ackedCore = 0
		x.serials = nil
	}
	s.emit(ports.WindowUnmapped{ID: w.id})
	s.syncInhibitors()
	s.emitContent(domain.SurfaceContent{ID: w.id}, damage{full: true})
}
func (x *xdgSurface) GetToplevel(r *xdgshell.Surface, id uint32) {
	if x.window != nil {
		r.PostError(uint32(xdgshell.SurfaceErrorAlreadyConstructed), "role object already constructed")
		return
	}
	w := &window{id: x.server.nextWindow, xdg: x, life: x.server.clientLife(r.Client())}
	t, err := xdgshell.NewToplevel(r.Client(), r.Version(), id, &top{w})
	if err != nil {
		return
	}
	w.toplevel = t
	x.window = w
	x.server.nextWindow++
	x.server.windows[w.id] = w
	x.surface.role = func(buffer bool) {
		if x.surface.destroyed {
			// The surface is gone for good: the window cannot map again.
			w.closeWindow()
			return
		}
		if !buffer && !w.mapped && !x.configured {
			x.configured = true
			x.server.serial++
			t.SendConfigure(0, 0, nil)
			r.SendConfigure(x.server.serial)
			x.serials = append(x.serials, configureSerial{wire: x.server.serial})
		} else if buffer && !w.mapped && x.acked {
			w.mapped = true
			w.sized = false
			w.gen++
			// Placement claims are for a new toplevel, not later remaps.
			// Ordinary commits, popups and remaps need no /proc lookup.
			var slot string
			if w.gen == 1 {
				slot = x.server.slotToken(r.Client())
			}
			// Its size comes with the commit, in WindowResized (afterCommit).
			w.floating = w.floats()
			var parent domain.WindowID
			if w.parent != nil && w.parent.mapped {
				parent = w.parent.id
			}
			var sandbox string
			if ctx := x.server.sandboxed[r.Client()]; ctx != nil {
				sandbox = ctx.appID
				if sandbox == "" {
					sandbox = ctx.engine
				}
			}
			pid := r.Client().PID()
			x11 := x.server.x11Client != nil && x.server.x11Client.Owns(pid)
			var proc []domain.ProcNode
			if !x11 {
				proc = x.server.windowProc(w.id, pid, w.gen > 1)
			}
			x.server.emit(ports.WindowMapped{Proc: proc, ID: w.id, AppID: w.appID, Title: w.title, Slot: slot, Sandbox: sandbox, ContentType: windowContentType(x.surface.contentKind), ColorDescription: x.surface.mappedColor(), Xwayland: x11, PIDShared: x11, PID: pid, Floating: w.floating, Width: w.floatW, Height: w.floatH, Parent: parent, Modal: w.modal, Remap: w.gen > 1, Fullscreen: w.gen == 1 && w.initialFullscreen})
			x.server.syncInhibitors()
			x.server.toplevelChanged(w)
			x.server.castInventoryChanged()
			x.server.log.Info().Uint64("id", uint64(w.id)).Str("app_id", w.appID).Str("slot", slot).Bool("floating", w.floating).Msg("window mapped")
		} else if !buffer && w.mapped {
			w.unmap()
		}
	}
	t.OnDestroy = func() {
		w.closeWindow()
		if w.gen > 0 {
			x.server.emit(ports.WindowDestroyed{ID: w.id})
		}
		x.server.foreignToplevelGone(w)
		x.surface.dropQueue()
		x.surface.current, x.surface.next.buffer = nil, nil
		x.surface.next.attached = false
		delete(x.server.windows, w.id)
		x.server.router.forget(w.id)
		x.window = nil
		x.surface.role = nil
		x.configured = false
		x.acked = false
		x.ackedCore = 0
		x.serials = nil
		x.geometry, x.pendingGeometry = domain.Rect{}, domain.Rect{}
	}
}
func (x *xdgSurface) GetPopup(r *xdgshell.Surface, id uint32, parent *xdgshell.Surface, pos *xdgshell.Positioner) {
	if x.window != nil {
		r.PostError(uint32(xdgshell.SurfaceErrorAlreadyConstructed), "role object already constructed")
		return
	}
	x.server.newPopup(x, r, id, parent, pos)
}

// SetWindowGeometry sets the visible window inside the surface; it
// applies on the next commit.
func (x *xdgSurface) SetWindowGeometry(r *xdgshell.Surface, gx, gy, gw, gh int32) {
	if gw <= 0 || gh <= 0 {
		r.PostError(uint32(xdgshell.SurfaceErrorInvalidSize), "invalid window geometry")
		return
	}
	x.pendingGeometry = domain.Rect{X: int(gx), Y: int(gy), W: int(gw), H: int(gh)}
	id := uint64(0)
	if x.window != nil {
		id = uint64(x.window.id)
	}
	x.server.log.Debug().Uint64("id", id).Int32("x", gx).Int32("y", gy).Int32("w", gw).Int32("h", gh).Msg("window geometry")
}
func (x *xdgSurface) AckConfigure(r *xdgshell.Surface, serial uint32) {
	for i, issued := range x.serials {
		if issued.wire == serial {
			x.serials = x.serials[:copy(x.serials, x.serials[i+1:])]
			x.acked = true
			x.ackedCore = issued.core
			return
		}
	}
	r.PostError(uint32(xdgshell.SurfaceErrorInvalidSerial), "unknown configure serial")
}

type top struct{ w *window }

func (top) Destroy(*xdgshell.Toplevel) {}
func (t top) SetParent(_ *xdgshell.Toplevel, parent *xdgshell.Toplevel) {
	var p *window
	if parent != nil {
		for _, w := range t.w.xdg.server.windows {
			if w.toplevel != nil && w.toplevel.Resource == parent.Resource && w != t.w {
				p = w
			}
		}
	}
	t.w.setParent(p)
}

// setParent changes the dialog parent; core follows it once mapped (the
// map carries the parent of the first frame).
func (w *window) setParent(p *window) {
	if w.parent == p {
		return
	}
	w.parent = p
	if !w.mapped {
		return
	}
	var id domain.WindowID
	if p != nil && p.mapped {
		id = p.id
	}
	w.srv().emit(ports.WindowParent{ID: w.id, Parent: id})
}
func (t top) SetTitle(_ *xdgshell.Toplevel, title string) {
	if title == t.w.title {
		return
	}
	t.w.title = title
	t.w.xdg.server.toplevelChanged(t.w)
	if t.w.mapped {
		t.w.xdg.server.emit(ports.WindowTitle{ID: t.w.id, Title: title})
		t.w.xdg.server.castInventoryChanged()
	}
}
func (t top) SetAppId(_ *xdgshell.Toplevel, appID string) {
	if appID == t.w.appID {
		return
	}
	t.w.appID = appID
	if t.w.mapped {
		t.w.xdg.server.emit(ports.WindowAppID{ID: t.w.id, AppID: appID})
		t.w.xdg.server.toplevelChanged(t.w)
		t.w.xdg.server.castInventoryChanged()
	}
}
func (top) ShowWindowMenu(*xdgshell.Toplevel, *wayland.Seat, uint32, int32, int32) {}

// Move and Resize start a pointer drag in core when they answer the
// client's current press; stale serials are ignored.
func (t top) Move(r *xdgshell.Toplevel, _ *wayland.Seat, serial uint32) {
	t.moveRequest(r, serial, false, 0)
}
func (t top) Resize(r *xdgshell.Toplevel, _ *wayland.Seat, serial, edges uint32) {
	if edges > uint32(xdgshell.ToplevelResizeEdgeBottomRight) || edges&3 == 3 || edges&12 == 12 {
		r.PostError(uint32(xdgshell.ToplevelErrorInvalidResizeEdge), "invalid resize edge")
		return
	}
	t.moveRequest(r, serial, true, domain.ResizeEdges(edges))
}
func (t top) moveRequest(r *xdgshell.Toplevel, serial uint32, resize bool, edges domain.ResizeEdges) {
	s := t.w.xdg.server
	if !t.w.mapped || serial != s.seat.press || s.seat.pressClient != r.Client() {
		return
	}
	s.emit(ports.WindowMoveRequest{ID: t.w.id, Resize: resize, Edges: edges})
}
func (t top) SetMaxSize(r *xdgshell.Toplevel, w, h int32) {
	if w < 0 || h < 0 {
		r.PostError(uint32(xdgshell.ToplevelErrorInvalidSize), "negative max size")
		return
	}
	t.w.maxW, t.w.maxH = w, h
}
func (t top) SetMinSize(r *xdgshell.Toplevel, w, h int32) {
	if w < 0 || h < 0 {
		r.PostError(uint32(xdgshell.ToplevelErrorInvalidSize), "negative min size")
		return
	}
	t.w.minW, t.w.minH = w, h
}
func (top) SetMaximized(*xdgshell.Toplevel)   {}
func (top) UnsetMaximized(*xdgshell.Toplevel) {}
func (t top) SetFullscreen(*xdgshell.Toplevel, *wayland.Output) {
	t.w.xdg.server.log.Info().Uint64("id", uint64(t.w.id)).Bool("on", true).Msg("client fullscreen request")
	if t.w.mapped {
		t.w.xdg.server.emit(ports.WindowFullscreenRequest{ID: t.w.id, Fullscreen: true})
	} else if t.w.gen == 0 {
		t.w.initialFullscreen = true
	}
}
func (t top) UnsetFullscreen(*xdgshell.Toplevel) {
	t.w.xdg.server.log.Info().Uint64("id", uint64(t.w.id)).Bool("on", false).Msg("client fullscreen request")
	if t.w.mapped {
		t.w.xdg.server.emit(ports.WindowFullscreenRequest{ID: t.w.id})
	} else if t.w.gen == 0 {
		t.w.initialFullscreen = false
	}
}
func (top) SetMinimized(*xdgshell.Toplevel) {}

// afterCommit runs once the commit applied content and geometry: a
// floating window keeps the size it draws.
func (w *window) afterCommit(ackedCore uint64) {
	if !w.mapped {
		return
	}
	// Only the first applied commit for a new configure enters the reporting
	// path. Other commits only compare the committed size with the one the
	// last configure was decided on (restateMaximized); they do not allocate.
	if w.xdg != nil {
		if ackedCore > w.lastCommittedReported {
			w.reportCommitted(ackedCore)
		}
		w.restateMaximized(true)
	} else if w.x11 != nil && w.last.Serial > w.lastCommittedReported {
		// A zero dimension leaves the size to the client (an unsized
		// float): any drawn size answers it.
		if width, height := w.size(); x11SizeMatches(width, w.last.Width) && x11SizeMatches(height, w.last.Height) {
			w.reportCommitted(w.last.Serial)
		}
	}
	if !w.floating {
		// Core reads a tile's first size once, to spot a window that maps
		// at its output's size without asking for fullscreen. This
		// prefilter accepts any output size; core compares with the output
		// the window is on.
		if fw, fh := w.size(); !w.sized && fw > 0 && fh > 0 {
			w.sized = true
			if !w.srv().outputSized(fw, fh) {
				return
			}
			w.srv().emit(ports.WindowResized{ID: w.id, Width: fw, Height: fh})
		}
		return
	}
	if fw, fh := w.size(); fw > 0 && fh > 0 && (fw != w.floatW || fh != w.floatH) {
		w.floatW, w.floatH = fw, fh
		w.srv().emit(ports.WindowResized{ID: w.id, Width: fw, Height: fh})
	}
}

// x11SizeMatches reports whether a committed dimension answers a requested
// one; 0 requests nothing in particular, but the window must have drawn.
func x11SizeMatches(got, want int) bool {
	if want == 0 {
		return got > 0
	}
	return got == want
}

// reportCommitted is deliberately cold: boxing the event only happens once
// per configure, never on the steady-state commit path.
func (w *window) reportCommitted(serial uint64) {
	width, height := w.size()
	w.lastCommittedReported = serial
	w.srv().emit(ports.WindowCommitted{ID: w.id, Serial: serial, Width: width, Height: height})
}

// floats reports whether the toplevel should float over the columns, as
// on niri: dialogs (a parent) and fixed-size windows such as splash
// screens.
func (w *window) floats() bool {
	fixed := w.minW > 0 && w.minH > 0 && w.minW == w.maxW && w.minH == w.maxH
	return w.parent != nil || fixed
}

// size is the window geometry size, else the surface size, in logical pixels.
func (w *window) size() (int, int) {
	if w.xdg == nil {
		c := w.surf().content
		return c.LogicalW, c.LogicalH
	}
	if g := w.xdg.geometry; g.W > 0 && g.H > 0 {
		return g.W, g.H
	}
	c := w.xdg.surface.content
	return c.LogicalW, c.LogicalH
}

// surfacePoint turns window coordinates (core's, from the geometry origin)
// into surface coordinates.
func (w *window) surfacePoint(x, y float64) (float64, float64) {
	g := w.geometry()
	return x + float64(g.X), y + float64(g.Y)
}

// screenSized reports whether fw×fh covers the logical size of the output
// the window is on, w.last.Output: Wine takes such a window for a
// fullscreen one on that monitor. Without an output, any output counts.
func (w *window) screenSized(fw, fh int) bool {
	covers := func(o *output) bool {
		return o.place.Width > 0 && fw >= o.place.Width && fh >= o.place.Height
	}
	s := w.srv()
	if o := s.outputByNameExact(w.last.Output); o != nil {
		return covers(o)
	}
	return slices.ContainsFunc(s.outputs, covers)
}

// outputSized reports whether an output has the logical size w×h.
func (s *Server) outputSized(w, h int) bool {
	for _, o := range s.outputs {
		if o.place.Width == w && o.place.Height == h {
			return true
		}
	}
	return false
}

// Reasons of the "window closed" log.
const (
	closeClosed       = "closed"
	closeDisconnected = "client_disconnected"
)

// clientLife marks a client whose teardown has started; its windows read
// it through a pointer since the Client handle may be reused afterwards.
// client_disconnected relies on libwayland's wl_client_destroy order:
// Client.OnDestroy listeners run before the client's resources are
// destroyed, so the mark is set when its windows are torn down.
type clientLife struct{ gone bool }

// clientLife returns the client's mark, registering one teardown
// listener per client.
func (s *Server) clientLife(c server.Client) *clientLife {
	if l := s.clientLives[c]; l != nil {
		return l
	}
	l := &clientLife{}
	s.clientLives[c] = l
	c.OnDestroy(func() {
		l.gone = true
		delete(s.clientLives, c)
	})
	return l
}

// closeWindow unmaps a toplevel that is being destroyed (its surface,
// its role or its X11 window). The first call logs "window closed" once
// for a window that was ever mapped; the unmap then logs nothing.
func (w *window) closeWindow() {
	if !w.closed && w.popup == nil && w.gen > 0 {
		reason := closeClosed
		if w.life != nil && w.life.gone {
			reason = closeDisconnected
		}
		w.srv().log.Info().Uint64("id", uint64(w.id)).Str("app_id", w.appID).Str("reason", reason).Msg("window closed")
	}
	w.closed = true
	w.unmap()
}
