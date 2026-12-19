package wayland

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/domain"

	"bnema.dev/purego-libwayland/server"
	wlr "github.com/bnema/go-wayland-bindings/server/wlrforeigntoplevelmanagement"
	"github.com/bnema/neferwl/internal/ports"
)

// wlr-foreign-toplevel-management lists mapped toplevels for taskbars and
// notification daemons (Dunst reads the fullscreen state). The global is
// hidden from sandboxed clients; only a client holding CapWindows
// (mayUse, permission.go) gets a live manager: any other one waits, seeing
// nothing, until a grant (deferGrant). A client whose grant goes is finished
// (revalidateToplevelManagers). Requests reuse the messages of xdg-shell
// and xdg-activation.

type toplevelManager struct {
	s       *Server
	res     *wlr.ZwlrForeignToplevelManagerV1
	handles map[domain.WindowID]*toplevelHandle
}

// toplevelHandle is one window seen by one manager, with what it was last
// sent so that only changes go out.
type toplevelHandle struct {
	res          *wlr.ZwlrForeignToplevelHandleV1
	req          *toplevelRequests
	title, appID string
	state        []byte
	outputs      map[*server.Resource]bool // output_enter sent
}

func registerForeignToplevel(d *server.Display, s *Server) error {
	if err := wlr.NewZwlrForeignToplevelManagerV1Global(d, 3, func(c server.Client, v, id uint32) {
		m := &toplevelManager{s: s, handles: map[domain.WindowID]*toplevelHandle{}}
		r, err := wlr.NewZwlrForeignToplevelManagerV1(c, int32(v), id, m)
		if err != nil {
			return
		}
		m.res = r
		activate := func() {
			s.toplevelManagers = append(s.toplevelManagers, m)
			r.OnDestroy = func() { s.toplevelManagers = removeItem(s.toplevelManagers, m) }
			for _, id := range s.mappedToplevels() {
				m.refresh(s.windows[id])
			}
		}
		if !s.mayUse(c, domain.CapWindows) {
			// Refused: silent and unlisted until a grant.
			r.OnDestroy = s.deferGrant(c, domain.CapWindows, activate)
			return
		}
		activate()
	}); err != nil {
		return err
	}
	s.onPermissionWatch(s.revalidateToplevelManagers)
	return nil
}

func (m *toplevelManager) Stop(*wlr.ZwlrForeignToplevelManagerV1) { m.finish() }

// finish ends the manager: finished, then the server destroys it (its
// OnDestroy, once set, drops it from Server.toplevelManagers).
func (m *toplevelManager) finish() {
	for id, h := range m.handles {
		m.retireHandle(id, h)
	}
	m.res.SendFinished()
	m.res.Destroy()
}

// revalidateToplevelManagers finishes the manager of every client that no
// longer holds CapWindows after a policy change, and removes it from the
// list. Its handles become inert at once and hear closed, so nothing it was
// sent still activates, closes or fullscreens a window. Display goroutine
// only (onPermissionWatch).
func (s *Server) revalidateToplevelManagers() {
	s.toplevelManagers = slices.DeleteFunc(s.toplevelManagers, func(m *toplevelManager) bool {
		if !m.res.Alive() {
			return true
		}
		if s.mayUse(m.res.Client(), domain.CapWindows) {
			return false
		}
		// The compaction owns removal; do not mutate the slice on destroy.
		m.res.OnDestroy = nil
		m.finish()
		return true
	})
}

// mayEmit checks the live grant and retires the inventory on denial.
func (m *toplevelManager) mayEmit() bool {
	if !m.res.Alive() {
		return false
	}
	if m.s.mayUseCached(m.res.Client(), domain.CapWindows) {
		return true
	}
	m.finish()
	return false
}

// refresh announces w or sends what changed since the last done.
func (m *toplevelManager) refresh(w *window) {
	if m.s.protected() || !m.mayEmit() {
		return
	}
	h := m.handles[w.id]
	if h != nil && h.req.closed {
		m.retireHandle(w.id, h)
		h = nil
	}
	fresh := h == nil
	if fresh {
		req := &toplevelRequests{s: m.s, id: w.id}
		r, err := wlr.NewZwlrForeignToplevelHandleV1(m.res.Client(), m.res.Version(), 0, req)
		if err != nil {
			return
		}
		h = &toplevelHandle{res: r, req: req, outputs: map[*server.Resource]bool{}}
		m.handles[w.id] = h
		m.res.SendToplevel(r)
	}
	if !h.res.Alive() {
		return
	}
	changed := fresh
	if fresh || h.title != w.title {
		h.title = w.title
		h.res.SendTitle(w.title)
		changed = true
	}
	if fresh || h.appID != w.appID {
		h.appID = w.appID
		h.res.SendAppId(w.appID)
		changed = true
	}
	if state := toplevelState(w, h.res.Version()); fresh || !bytes.Equal(h.state, state) {
		h.state = state
		h.res.SendState(state)
		changed = true
	}
	if h.syncOutputs(m.s, m.res.Client(), w) {
		changed = true
	}
	if changed {
		h.res.SendDone()
	}
}

// closed sends closed for w; the client then destroys the handle.
func (m *toplevelManager) closed(id domain.WindowID) {
	h := m.handles[id]
	if h == nil {
		return
	}
	// A remapped window keeps its ID but gets a new handle. Mark requests
	// inert immediately, but defer the wire event to avoid leaking lock-time
	// unmap/disconnect timing. Keep the handle for the unlock refresh.
	h.req.closed = true
	if m.s.protected() || !m.mayEmit() {
		return
	}
	m.retireHandle(id, h)
}

func (m *toplevelManager) retireHandle(id domain.WindowID, h *toplevelHandle) {
	h.req.closed = true
	delete(m.handles, id)
	if h.res.Alive() {
		h.res.SendClosed()
	}
}

// syncOutputs sends output_enter for every wl_output the client bound for
// the window's output and output_leave for the others.
func (h *toplevelHandle) syncOutputs(s *Server, c server.Client, w *window) bool {
	want := map[*server.Resource]bool{}
	if o := s.outputByNameExact(w.last.Output); o != nil && w.hasLast {
		for _, r := range o.resources {
			if r.Client() == c && r.Alive() {
				want[r.Resource] = true
			}
		}
	}
	changed := false
	for r := range h.outputs {
		if !want[r] {
			delete(h.outputs, r)
			if r.Alive() {
				h.res.SendOutputLeave(wayland.WrapOutput(r))
				changed = true
			}
		}
	}
	for r := range want {
		if !h.outputs[r] {
			h.outputs[r] = true
			h.res.SendOutputEnter(wayland.WrapOutput(r))
			changed = true
		}
	}
	return changed
}

// toplevelState is the taskbar view of the last configure: a tile shows as
// maximized (the xdg states may say only tiled). Fullscreen exists since
// version 2.
func toplevelState(w *window, version int32) []byte {
	if !w.hasLast {
		return []byte{}
	}
	c := w.last
	var states []byte
	add := func(st wlr.ZwlrForeignToplevelHandleV1State) {
		states = binary.NativeEndian.AppendUint32(states, uint32(st))
	}
	if !c.Fullscreen && !c.Floating {
		add(wlr.ZwlrForeignToplevelHandleV1StateMaximized)
	}
	if c.Activated {
		add(wlr.ZwlrForeignToplevelHandleV1StateActivated)
	}
	if c.Fullscreen && version >= 2 {
		add(wlr.ZwlrForeignToplevelHandleV1StateFullscreen)
	}
	if states == nil {
		return []byte{}
	}
	return states
}

// toplevelChanged updates every manager after w mapped or changed.
func (s *Server) toplevelChanged(w *window) {
	if !w.isToplevel() || !w.mapped {
		return
	}
	for i := len(s.toplevelManagers) - 1; i >= 0; i-- {
		m := s.toplevelManagers[i]
		m.refresh(w)
	}
	for i := len(s.extToplevelLists) - 1; i >= 0; i-- {
		l := s.extToplevelLists[i]
		l.refresh(w)
	}
}

// toplevelClosed tells every manager that w unmapped.
func (s *Server) toplevelClosed(id domain.WindowID) {
	for i := len(s.toplevelManagers) - 1; i >= 0; i-- {
		m := s.toplevelManagers[i]
		m.closed(id)
	}
	for i := len(s.extToplevelLists) - 1; i >= 0; i-- {
		l := s.extToplevelLists[i]
		l.closed(id)
	}
	s.windowCaptureGone(id)
	s.castInventoryChanged()
}

// refreshToplevels reconciles inventory after output changes or unlock:
// retire handles closed during protection, then announce current windows,
// including those mapped (or managers bound) while inventory was suppressed.
func (s *Server) refreshToplevels() {
	if s.protected() {
		return
	}
	ids := s.mappedToplevels()
	for i := len(s.extToplevelLists) - 1; i >= 0; i-- {
		l := s.extToplevelLists[i]
		for id, h := range l.handles {
			w := s.windows[id]
			if h.closed || w == nil || !w.isToplevel() || !w.mapped {
				l.closed(id)
			}
		}
		for _, id := range ids {
			l.refresh(s.windows[id])
		}
	}
	for i := len(s.toplevelManagers) - 1; i >= 0; i-- {
		m := s.toplevelManagers[i]
		for id, h := range m.handles {
			w := s.windows[id]
			if h.req.closed || w == nil || !w.isToplevel() || !w.mapped {
				m.closed(id)
			}
		}
		for _, id := range ids {
			m.refresh(s.windows[id])
		}
	}
}

// toplevelRequests handles requests on one handle. Requests on a closed
// handle are ignored.
type toplevelRequests struct {
	s      *Server
	id     domain.WindowID
	closed bool
}

func (t *toplevelRequests) allowed(r *wlr.ZwlrForeignToplevelHandleV1) bool {
	return !t.closed && !t.s.protected() && t.s.mayUseCached(r.Client(), domain.CapWindows)
}

func (t *toplevelRequests) window(r *wlr.ZwlrForeignToplevelHandleV1) *window {
	if !t.allowed(r) {
		return nil
	}
	if w := t.s.windows[t.id]; w != nil && w.toplevelAlive() && w.mapped {
		return w
	}
	return nil
}

// Tiled windows are always maximized and nothing minimizes: these are no-ops.
func (*toplevelRequests) SetMaximized(*wlr.ZwlrForeignToplevelHandleV1)   {}
func (*toplevelRequests) UnsetMaximized(*wlr.ZwlrForeignToplevelHandleV1) {}
func (*toplevelRequests) SetMinimized(*wlr.ZwlrForeignToplevelHandleV1)   {}
func (*toplevelRequests) UnsetMinimized(*wlr.ZwlrForeignToplevelHandleV1) {}
func (*toplevelRequests) Destroy(*wlr.ZwlrForeignToplevelHandleV1)        {}

func (t *toplevelRequests) Activate(r *wlr.ZwlrForeignToplevelHandleV1, _ *wayland.Seat) {
	if w := t.window(r); w != nil {
		t.s.log.Info().Uint64("id", uint64(w.id)).Msg("foreign toplevel activation")
		t.s.emit(ports.WindowActivate{ID: w.id})
	}
}
func (t *toplevelRequests) Close(r *wlr.ZwlrForeignToplevelHandleV1) {
	if w := t.window(r); w != nil {
		w.sendClose()
	}
}
func (t *toplevelRequests) SetRectangle(r *wlr.ZwlrForeignToplevelHandleV1, _ *wayland.Surface, _, _, w, h int32) {
	if t.allowed(r) && (w < 0 || h < 0) {
		r.PostError(uint32(wlr.ZwlrForeignToplevelHandleV1ErrorInvalidRectangle), "negative rectangle size")
	}
}
func (t *toplevelRequests) SetFullscreen(r *wlr.ZwlrForeignToplevelHandleV1, _ *wayland.Output) {
	if w := t.window(r); w != nil {
		t.s.emit(ports.WindowFullscreenRequest{ID: w.id, Fullscreen: true, External: true})
	}
}
func (t *toplevelRequests) UnsetFullscreen(r *wlr.ZwlrForeignToplevelHandleV1) {
	if w := t.window(r); w != nil {
		t.s.emit(ports.WindowFullscreenRequest{ID: w.id, External: true})
	}
}
