package core

import (
	"cmp"
	"slices"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// configureTarget is where a placement is shown, as the configure needs it.
type configureTarget struct {
	output  string
	view    viewport // where the window is seen, to tell whether it is
	focused bool     // activated: focused on the focused output
	// client is the placement minus borders; imposed reports core sized a
	// floating window (native floats pick their own size).
	client  Rect
	imposed bool
	// captureArea is the viewport of the workspace a capture session renders
	// off screen, when this window belongs to it (captureConfigure).
	captureArea Rect
	// realTiled sizes a visible tiled preview from its real client rect.
	realTiled bool
	// captured: a capture session renders this window off screen (window
	// capture), so off screen it is capture-only, not suspended.
	captured bool
	// off: the output is powered off, so it displays nothing.
	off bool
}

// renderDemand is the one decision of who needs a window's frames. shown is
// the geometric truth (viewport.shows); captured means a capture session
// draws the window. protected (session locked) and off (no powered-on output:
// turned off, or the placeholder of no output) leave nobody to draw it: a
// capture of an output that is off fails too.
func renderDemand(protected, off, shown, captured bool) domain.RenderDemand {
	switch {
	case protected || off:
		return domain.RenderSuspended
	case shown:
		return domain.RenderDisplayed
	case captured:
		return domain.RenderCaptureOnly
	}
	return domain.RenderSuspended
}

// configures owns the last configure sent to each window and decides the
// next one. Configures are sent only when they change.
type configures struct {
	serial  uint64
	pending map[domain.WindowID]uint64
	sent    map[WindowID]ports.ConfigureWindow
	seen    map[WindowID]bool
	// answer holds windows whose state request awaits a configure, sent
	// even unchanged: xdg-shell answers every request, a refused one too.
	answer map[WindowID]bool
	// resend holds windows whose last configure the display may have
	// dropped: it was queued under a security epoch that has since changed.
	// Their next configure goes out even unchanged.
	resend map[WindowID]bool
	// cw is the workspace a capture session renders off screen, if any.
	cw captureWorkspace
}

func newConfigures() configures {
	return configures{pending: map[domain.WindowID]uint64{}, sent: map[WindowID]ports.ConfigureWindow{}, seen: map[WindowID]bool{}, answer: map[WindowID]bool{}, resend: map[WindowID]bool{}}
}

// epochChanged marks every configured window for a resend: the display drops
// commands queued under the old epoch, so what sent records may never have
// reached it.
func (s *configures) epochChanged() {
	for id := range s.sent {
		s.resend[id] = true
	}
}

// nextProtected is next under a session lock: the window is configured for
// its place in the layout, so it keeps its size at unlock, but nothing draws
// it. A pending state request is not answered here: it waits for unlock,
// so record the configure with markSuspended.
// It marks nothing seen: the protected publish never prunes, and the next
// normal publish records its own layout.
func (s *configures) nextProtected(p Placement, t configureTarget) (ports.ConfigureWindow, bool) {
	old, ok := s.sent[p.ID]
	v, shown := build(p, t, old, ok)
	v.Activated = false
	v.Demand = renderDemand(true, t.off, shown, t.captured)
	v.Serial, old.Serial = 0, 0
	return v, !ok || v != old || s.resend[p.ID]
}

// suspendAll returns, in window order, the configures that suspend every
// configured window not known to be suspended and deactivated already: a
// locked session draws no window and holds the keyboard. Each keeps its last
// size and state otherwise. The caller stamps, sends and records each with
// markSuspended. It allocates nothing when every window is already
// suspended, as on every protected publish after the first.
func (s *configures) suspendAll() []ports.ConfigureWindow {
	var out []ports.ConfigureWindow
	for id, v := range s.sent {
		if v.Demand.Suspended() && !v.Activated && !s.resend[id] {
			continue
		}
		v.Demand, v.Activated = renderDemand(true, false, false, false), false
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b ports.ConfigureWindow) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// markSuspended records a sent suspending configure. Unlike mark it keeps
// answer: a state request refused under the lock is answered after unlock.
func (s *configures) markSuspended(v ports.ConfigureWindow) {
	delete(s.pending, v.ID)
	delete(s.resend, v.ID)
	s.sent[v.ID] = v
}

// next returns the configure for p at t and whether it must be sent. The
// caller records it with mark once sent.
func (s *configures) next(p Placement, t configureTarget) (ports.ConfigureWindow, bool) {
	s.seen[p.ID] = true
	old, ok := s.sent[p.ID]
	v, shown := build(p, t, old, ok)
	v.Demand = renderDemand(false, t.off, shown, t.captured)
	if t.captured && p.Hidden && t.client.W > 0 && t.client.H > 0 {
		// Hidden but captured: sized for the capture, which follows its real
		// layout.
		v.Width, v.Height = t.client.W, t.client.H
	}
	v.Serial, old.Serial = 0, 0
	return v, !ok || v != old || s.answer[p.ID] || s.resend[p.ID]
}

// nextWithCapture is next for a window of a workspace a capture session
// renders off screen. p is its placement on the physical layout; cp is its
// real placement on its own workspace, laid out in the viewport
// t.captureArea (nil: not captured, exactly next).
//
// A hidden p is sized from cp like a shown window and stays physically
// invisible and deactivated. Any other p (an overview preview) is
// configured as usual, keeping its real size; only when the display does
// not show it is it capture-only, so a capture that draws it does not see
// it suspended. It is capture-only when cp is drawn in the viewport.
func (s *configures) nextWithCapture(p Placement, t configureTarget, cp *Placement) (ports.ConfigureWindow, bool) {
	if cp == nil {
		return s.next(p, t)
	}
	s.seen[p.ID] = true
	old, ok := s.sent[p.ID]
	var v ports.ConfigureWindow
	var shown bool
	if p.Hidden {
		t.focused = false
		v, _ = build(*cp, t, old, ok)
		v.Activated = false
	} else {
		v, shown = build(p, t, old, ok)
	}
	v.Demand = renderDemand(false, t.off, shown, t.captured || !cp.Hidden && cp.Rect.Overlaps(t.captureArea))
	v.Serial, old.Serial = 0, 0
	return v, !ok || v != old || s.answer[p.ID] || s.resend[p.ID]
}

// build is the configure for p at t given the last one sent, if any, and
// whether the viewport shows p. It leaves Demand to the caller
// (renderDemand).
func build(p Placement, t configureTarget, old ports.ConfigureWindow, ok bool) (ports.ConfigureWindow, bool) {
	var v ports.ConfigureWindow
	var shown bool
	switch {
	case p.Hidden:
		// A hidden window keeps its size, state and output; it is only
		// deactivated and marked invisible. One mapped hidden is told so
		// at once, sized by the client.
		v = old
		if !ok {
			v = ports.ConfigureWindow{ID: p.ID, Floating: p.Floating}
			if p.Fullscreen {
				// A held fullscreen member mapped hidden is fullscreen from
				// its first configure, sized by its output-sized placement.
				v.Width, v.Height, v.Fullscreen, v.Floating = p.Rect.W, p.Rect.H, true, false
			}
		}
		v.Activated, v.Output = false, t.output
	case p.Preview > 0:
		// A preview keeps its client's size: only its focus changes.
		v = old
		if !ok {
			v = ports.ConfigureWindow{ID: p.ID, Width: int(float64(p.Rect.W) / p.Preview), Height: int(float64(p.Rect.H) / p.Preview), Floating: p.Floating}
			if p.Floating {
				// A native float picks its own size.
				v.Width, v.Height = 0, 0
			}
		}
		if p.Fullscreen && !v.Fullscreen {
			// A float made fullscreen off screen: its preview row shows
			// it fullscreen, sized for the output, never the preview.
			v.Width, v.Height, v.Fullscreen, v.Floating = t.view.frame.W, t.view.frame.H, true, false
		}
		if t.realTiled {
			v.Width, v.Height = t.client.W, t.client.H
		}
		v.Activated, v.Output = t.focused, t.output
		shown = t.view.shows(p)
	default:
		v = ports.ConfigureWindow{ID: p.ID, Width: t.client.W, Height: t.client.H, Fullscreen: p.Fullscreen, Activated: t.focused, Floating: p.Floating && !p.Fullscreen, Output: t.output}
		shown = t.view.shows(p)
		if v.Floating && !t.imposed {
			v.Width, v.Height = 0, 0
		}
		v.Imposed = v.Floating && t.imposed && v.Width > 0 && v.Height > 0
	}
	return v, shown
}

// stamp assigns v its serial; mark records it once it was sent. A failed
// send records nothing, so the next publish sends the configure again.
func (s *configures) stamp(v ports.ConfigureWindow) ports.ConfigureWindow {
	s.serial++
	v.Serial = s.serial
	return v
}

// mark records a sent v and whether its commit is still awaited.
func (s *configures) mark(v ports.ConfigureWindow) {
	if !v.Demand.Suspended() {
		s.pending[v.ID] = v.Serial
	} else {
		delete(s.pending, v.ID)
	}
	s.sent[v.ID] = v
	delete(s.answer, v.ID)
	delete(s.resend, v.ID)
}

// keep marks id as seen without a configure: a window drawn while it leaves
// keeps what was sent to it. Only for a window the layout still holds (a
// hidden stash window): a destroyed one is forgotten (forget).
func (s *configures) keep(id WindowID) { s.seen[id] = true }

// forget drops what was sent to id: the window is unmapped. A toplevel
// that maps again keeps its ID, so it must start from nothing, or an
// unchanged first configure would be withheld.
func (s *configures) forget(id WindowID) {
	delete(s.sent, id)
	delete(s.pending, id)
	delete(s.answer, id)
	delete(s.resend, id)
	delete(s.seen, id)
}

// prune forgets the windows no next call saw since the last prune: they
// left the layout.
func (s *configures) prune() {
	for id := range s.sent {
		if !s.seen[id] {
			delete(s.sent, id)
			delete(s.pending, id)
			delete(s.resend, id)
		}
	}
	for id := range s.answer {
		if !s.seen[id] {
			delete(s.answer, id)
		}
	}
	clear(s.seen)
}

// pendingConfigures returns windows awaiting an applied configure commit.
// Like the rest of core state, it is read by the owner goroutine only.
func (c *Core) pendingConfigures() []domain.WindowID {
	ids := make([]domain.WindowID, 0, len(c.configures.pending))
	for id := range c.configures.pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
