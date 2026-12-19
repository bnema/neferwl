package wayland

import (
	"slices"
	"strconv"

	"github.com/bnema/neferwl/internal/domain"

	"bnema.dev/purego-libwayland/server"
	ext "github.com/bnema/go-wayland-bindings/server/extforeigntoplevellist"
)

// ext-foreign-toplevel-list lists mapped toplevels, read-only: title, app_id
// and a stable identifier. Screen-sharing portals list the windows they can
// share with it, and ext_foreign_toplevel_image_capture_source_manager_v1
// takes its handles (window capture, imagecopy.go). It follows the same
// window state, session-protection and permission (CapWindows) rules as
// wlr-foreign-toplevel: a refused client's list waits, with no toplevel,
// until a grant (deferGrant); a client whose grant goes is finished
// (revalidateExtToplevelLists).

type extToplevelList struct {
	s       *Server
	res     *ext.ExtForeignToplevelListV1
	stopped bool
	revoked bool
	handles map[domain.WindowID]*extToplevelHandle
	forget  func() // drops the waiting list's pending grant; nil once none
}

// extToplevelHandle is one window seen by one list, with what it was last
// sent so that only changes go out.
type extToplevelHandle struct {
	res          *ext.ExtForeignToplevelHandleV1
	window       domain.WindowID
	gen          uint32 // the window's mapping it was made for
	closed       bool
	title, appID string
}

func (extToplevelHandle) Destroy(*ext.ExtForeignToplevelHandleV1) {}

// toplevelIdentifier is the ext-foreign-toplevel identifier of a window's
// mapping: window IDs are never reused and a remap counts a new mapping, so
// neither is the identifier.
func toplevelIdentifier(id domain.WindowID, gen uint32) string {
	return "neferwl-" + strconv.FormatUint(uint64(id), 10) + "-" + strconv.FormatUint(uint64(gen), 10)
}

func registerExtForeignToplevel(d *server.Display, s *Server) error {
	if err := ext.NewExtForeignToplevelListV1Global(d, 1, func(c server.Client, v, id uint32) {
		l := &extToplevelList{s: s, handles: map[domain.WindowID]*extToplevelHandle{}}
		r, err := ext.NewExtForeignToplevelListV1(c, int32(v), id, l)
		if err != nil {
			return
		}
		l.res = r
		activate := func() {
			l.forget = nil
			if l.stopped {
				return // the client stopped it while it waited
			}
			s.extToplevelLists = append(s.extToplevelLists, l)
			r.OnDestroy = func() { s.extToplevelLists = removeItem(s.extToplevelLists, l) }
			for _, id := range s.mappedToplevels() {
				l.refresh(s.windows[id])
			}
		}
		if !s.mayUse(c, domain.CapWindows) {
			// Refused: silent and unlisted until a grant.
			l.forget = s.deferGrant(c, domain.CapWindows, activate)
			r.OnDestroy = func() { l.dropPending() }
			return
		}
		activate()
	}); err != nil {
		return err
	}
	s.onPermissionWatch(s.revalidateExtToplevelLists)
	return nil
}

// revalidateExtToplevelLists finishes the list of every client that no
// longer holds CapWindows after a policy change and removes it from
// Server.extToplevelLists: its handles hear closed and no longer name a
// window (extHandleWindow), so they make no capture source. Display
// goroutine only (onPermissionWatch).
func (s *Server) revalidateExtToplevelLists() {
	s.extToplevelLists = slices.DeleteFunc(s.extToplevelLists, func(l *extToplevelList) bool {
		if !l.res.Alive() {
			return true
		}
		if s.mayUse(l.res.Client(), domain.CapWindows) {
			return false
		}
		// The compaction owns removal; do not mutate the slice on destroy.
		l.revoke()
		l.res.OnDestroy = nil
		return true
	})
}

func (l *extToplevelList) revoke() {
	l.revoked = true
	for id, h := range l.handles {
		l.retireHandle(id, h)
	}
	l.Stop(l.res)
}

func (l *extToplevelList) mayEmit() bool {
	if l.revoked || !l.res.Alive() {
		return false
	}
	if l.s.mayUseCached(l.res.Client(), domain.CapWindows) {
		return true
	}
	l.revoke()
	l.s.extToplevelLists = removeItem(l.s.extToplevelLists, l)
	return false
}

// Stop ends the list: finished, and no more toplevel events.
func (l *extToplevelList) Stop(*ext.ExtForeignToplevelListV1) {
	if l.stopped {
		return
	}
	l.stopped = true
	l.dropPending() // a stopped list never activates
	l.res.SendFinished()
}

// dropPending forgets the waiting list's pending grant, if any.
func (l *extToplevelList) dropPending() {
	if l.forget != nil {
		l.forget()
		l.forget = nil
	}
}

func (*extToplevelList) Destroy(*ext.ExtForeignToplevelListV1) {}

// mappedToplevels lists the mapped toplevels, by ID.
func (s *Server) mappedToplevels() []domain.WindowID {
	ids := make([]domain.WindowID, 0, len(s.windows))
	for id, w := range s.windows {
		if w.isToplevel() && w.mapped {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// refresh announces w or sends what changed since the last done. After
// stop no new toplevel is announced; the handles already sent stay live.
func (l *extToplevelList) refresh(w *window) {
	if l.s.protected() || !l.mayEmit() {
		return
	}
	h := l.handles[w.id]
	if h != nil && (h.closed || h.gen != w.gen) {
		l.retireHandle(w.id, h)
		h = nil
	}
	fresh := h == nil
	if fresh && l.stopped {
		return
	}
	if fresh {
		h = &extToplevelHandle{window: w.id, gen: w.gen}
		r, err := ext.NewExtForeignToplevelHandleV1(l.res.Client(), l.res.Version(), 0, h)
		if err != nil {
			return
		}
		h.res = r
		l.handles[w.id] = h
		l.res.SendToplevel(r)
		r.SendIdentifier(toplevelIdentifier(w.id, w.gen))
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
	if changed {
		h.res.SendDone()
	}
}

// closed sends closed for a window; like wlr-foreign-toplevel, a close
// during session protection is sent at the unlock.
func (l *extToplevelList) closed(id domain.WindowID) {
	h := l.handles[id]
	if h == nil {
		return
	}
	h.closed = true
	if l.s.protected() || !l.mayEmit() {
		return
	}
	l.retireHandle(id, h)
}

func (l *extToplevelList) retireHandle(id domain.WindowID, h *extToplevelHandle) {
	h.closed = true
	delete(l.handles, id)
	if h.res.Alive() {
		h.res.SendClosed()
	}
}

// extHandleWindow is the window mapping behind an
// ext_foreign_toplevel_handle_v1 of any list, while it is open.
func (s *Server) extHandleWindow(res *server.Resource) (domain.WindowID, uint32, bool) {
	for _, l := range s.extToplevelLists {
		for id, h := range l.handles {
			if h.res.Resource == res && !h.closed {
				return id, h.gen, true
			}
		}
	}
	return 0, 0, false
}
