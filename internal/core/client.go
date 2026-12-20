package core

import (
	"context"
	"errors"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// clientEvent applies one client event. publish asks for a new scene;
// stop ends Run (a command could not be delivered).
func (c *Core) clientEvent(ctx context.Context, ev ports.ClientEvent) (publish, stop bool) {
	// A commit report changes no focus: skip the lineage observer, it is
	// on the per-configure path.
	if v, ok := ev.(ports.WindowCommitted); ok {
		if serial, ok := c.configures.pending[v.ID]; ok && v.Serial >= serial {
			delete(c.configures.pending, v.ID)
		}
		return false, false
	}
	if v, ok := ev.(ports.OutputsApplied); ok {
		return c.outputsApplied(v), false
	}
	defer c.observeLineageFocus()
	switch v := ev.(type) {
	case ports.WindowStats:
		if !c.osd.shown || v.Window == 0 || v.Window != c.osd.window {
			return false, false
		}
		c.osd.stats = v
		c.osdPanel(v)
		return true, false
	case ports.SessionLockChanged:
		if !c.applyLockChanged(v) {
			return false, false
		}
	case ports.CaptureSessionOpen:
		c.captureOpen(v)
	case ports.CaptureSessionClose:
		c.captureClose(v.ID)
	case ports.CaptureFrameTaken:
		// Nothing new to show (the target flashes already): no scene.
		if !c.captureFrame(v) {
			return false, false
		}
	case ports.CaptureExclusionBegin:
		c.captureExclusionBegin(v)
	case ports.CaptureExclusionLayer:
		c.captureExclusionLayer(v)
	case ports.CaptureExclusionEnd:
		c.captureExclusionEnd(v.Session)
	case ports.LayerChanged:
		c.layerChanged = true
		c.setLayers(v.Layers)
	case ports.InputRegionChanged:
		c.windows.setRegion(v)
	case ports.WindowMapped:
		before := c.windowFocus()
		seat := c.keyboardFocus()
		cover := c.cur().mon.Current().Cover()
		if c.mapWindow(v) && c.activate(ctx, v.ID) != nil {
			return false, true
		}
		if !v.Remap {
			c.tracePlacement(v, before, seat, cover)
		}
	case ports.WindowResized:
		c.resizeFloating(v)
	case ports.PopupRequest:
		if err := c.placePopup(ctx, v); err != nil {
			return false, true
		}
	case ports.PopupMapped:
		if p := c.popups[v.ID]; p != nil {
			p.mapped = true
		}
	case ports.ShortcutsInhibit:
		c.windows.setInhibitShortcuts(v.Window, v.Active)
		if err := c.updateInhibit(ctx); err != nil {
			return false, true
		}
		c.publishState()
		if c.keyboard.inhibited(c.keyboardFocus()) {
			return c.osdCancel(), false
		}
		return false, false
	case ports.OutputPower:
		if i := c.screenIndex(v.Output); i >= 0 && c.screens[i].off == v.On {
			c.screens[i].off = !v.On
			// A stranded workspace waited for this home to power on.
			if v.On && c.workspaceVisible(ctx, false) != nil {
				return false, true
			}
		}
	case ports.IdleInhibit:
		c.windows.setIdleInhibit(v.Window, v.Active)
		c.publishState()
		return false, false
	case ports.WindowColorDescription:
		c.windows.setColorDescription(v.ID, v.PlainSDR)
		c.publishState()
	case ports.WindowContentType:
		c.windows.setContentType(v.ID, v.Type)
		c.publishState()
	case ports.WindowTitle:
		if c.windowTitle(ctx, v) != nil {
			return false, true
		}
	case ports.WindowAppID:
		c.windows.setAppID(v.ID, v.AppID)
		c.matchWindowExpansion(v.ID)
	case ports.WindowParent:
		if _, w := c.screenOf(v.ID); w != nil {
			w.SetDialogParent(v.ID, v.Parent)
		}
	case ports.WindowModal:
		if _, w := c.screenOf(v.ID); w != nil {
			w.SetModal(v.ID, v.Modal)
		}
	case ports.UnmanagedMapped, ports.UnmanagedMoved, ports.UnmanagedUnmapped:
		changed, err := c.unmanagedEvent(ctx, v)
		if err != nil {
			return false, true
		}
		if !changed {
			return false, false
		}
	case ports.WindowDestroyed:
		c.removeLineage(v.ID, true)
		delete(c.titleHistories, v.ID)
	case ports.WindowUnmapped:
		if v.ID == c.osd.window {
			c.osd.window = 0
			c.osd.shown, c.osd.pinned = false, false
			c.osdReset()
		}
		if c.unmapClient(ctx, v) != nil {
			return false, true
		}
	case ports.PointerConstrained:
		c.constrained = v
		c.publishState()
	case ports.PointerWarp:
		if c.warpPointer(ctx, v) != nil {
			return false, true
		}
	case ports.VirtualKeyInput:
		c.signalUserInput(domain.UserInput{Virtual: true})
		return false, false
	case ports.InputMethodCommit:
		c.signalUserInput(domain.UserInput{})
		return false, false
	case ports.VirtualPointerInput:
		if err := c.virtualPointer(ctx, v); err != nil && !errors.Is(err, errSecurityChanged) {
			return false, true
		}
		return false, false
	case ports.WindowMoveRequest:
		if c.clientDrag(ctx, v) != nil {
			return false, true
		}
	case ports.DataDragStarted:
		if c.startDataDrag(ctx, v) != nil {
			return false, true
		}
		return false, false
	case ports.DataDragIcon:
		if !c.setDataDragIcon(v) {
			return false, false
		}
	case ports.DataDragEnded:
		if c.dataDrag == nil {
			return false, false
		}
		c.abortDataDrag()
		if c.finishDataDrag(ctx) != nil {
			return false, true
		}
		return false, false
	case ports.WindowFullscreenRequest:
		if c.fullscreenRequest(ctx, v) != nil {
			return false, true
		}
	case ports.WorkspaceActivate:
		if c.activateWorkspaces(ctx, v) != nil {
			return false, true
		}
	case ports.WindowActivate:
		if c.activate(ctx, v.ID) != nil {
			return false, true
		}
	}
	return true, false
}

// unmapClient drops a window or popup the client unmapped.
func (c *Core) unmapClient(ctx context.Context, v ports.WindowUnmapped) error {
	if c.popups[v.ID] != nil {
		if err := c.dropPopup(ctx, v.ID); err != nil {
			return err
		}
	}
	if err := c.closePopupsOf(ctx, v.ID); err != nil {
		return err
	}
	c.removeLineage(v.ID, false)
	c.windows.drop(v.ID)
	if c.drag != nil && c.drag.id == v.ID {
		c.abortDrag()
	}
	if err := c.dataDragGone(ctx, v.ID); err != nil {
		return err
	}
	c.unmapWindow(v)
	if c.pgrab != nil && !c.pgrab.valid() {
		if err := c.abortPointerGrab(ctx); err != nil {
			return err
		}
	}
	c.releaseSlots()
	if c.pointer == v.ID {
		c.pointer = 0
		if err := c.pointerFocus(ctx, ports.PointerFocus{}); err != nil {
			return err
		}
	}
	return nil
}

// fullscreenRequest answers xdg_toplevel set/unset_fullscreen, from the
// window itself or a taskbar (External).
func (c *Core) fullscreenRequest(ctx context.Context, v ports.WindowFullscreenRequest) error {
	c.configures.answer[v.ID] = true
	// A taskbar request is a user action on that window, as an
	// activation: it comes on screen with the focus, leaving
	// another window's fullscreen.
	if v.External && v.Fullscreen {
		if _, w := c.screenOf(v.ID); w != nil {
			w.ReleaseStashContain(v.ID)
		}
		if err := c.activate(ctx, v.ID); err != nil {
			return err
		}
	}
	if s, _ := c.screenOf(v.ID); s != nil {
		s.mon.SetFullscreen(v.ID, v.Fullscreen)
		if w := s.mon.Current(); v.Fullscreen && w.Fullscreen == v.ID {
			// An honoured fullscreen request drops the entrance so
			// the window keeps the direct scanout path.
			delete(s.rects, v.ID)
		}
	}
	return nil
}

// activateWorkspaces shows the workspaces of v by stable ID, in order.
func (c *Core) activateWorkspaces(ctx context.Context, v ports.WorkspaceActivate) error {
	before := c.cur().mon.Current()
	for _, id := range v.IDs {
		for i, sc := range c.screens {
			if sc.name() == "" {
				continue
			}
			for w := range sc.mon.all() {
				if w.ID == id {
					c.focusScreen = i
					sc.mon.show(w)
					break
				}
			}
		}
	}
	return c.workspaceVisible(ctx, c.cur().mon.Current() != before)
}
