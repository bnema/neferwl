package core

import (
	"context"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// publishFrame publishes the scenes. only is the screen whose page flip
// moved the springs (nil: any, or none moved): only a flip's own screen gets
// a fresh Seq for its animation, so another output keeps its Seq while it draws the same.
func (c *Core) publishFrame(ctx context.Context, only *screen) error {
	defer c.observeLineageFocus()
	if c.inputEpochChanged() {
		return errSecurityChanged
	}
	c.lendStashes()
	c.syncSecurity()
	c.updatePositionHints(only)
	c.hintValidate()
	if c.security.Protected {
		if err := c.osdWatch(ctx); err != nil {
			return err
		}
		return c.publishProtected(ctx)
	}
	capture, err := c.preparePublishViews(ctx)
	if err != nil {
		return err
	}
	if err := c.preparePublishOutputs(ctx); err != nil {
		return err
	}
	scenes, err := c.assembleFrame(ctx, only, capture)
	if err != nil {
		return err
	}
	if c.inputEpochChanged() {
		return errSecurityChanged
	}
	if c.syncSecurity() {
		return c.publishFrame(ctx, only)
	}
	return c.dispatchFrame(ctx, scenes)
}

func (c *Core) preparePublishViews(ctx context.Context) (*capView, error) {
	if c.switching() && c.switcherStale() {
		// Another workspace came on screen under the switcher: it is over.
		c.cancelSwitcher()
	}
	for _, sc := range c.screens {
		// The overview's selection is provisional: it focuses nothing yet.
		if !sc.mon.ov.open {
			// A switcher's selection is provisional too.
			sc.mon.Current().Settle(!sc.mon.previewing())
		}
	}
	if c.pgrab != nil && !c.pgrab.valid() {
		if err := c.abortPointerGrab(ctx); err != nil {
			return nil, err
		}
	}
	c.refreshShown()
	c.captureExpire()
	capture, err := c.captureEvaluate(ctx)
	if err != nil {
		return nil, err
	}
	// The workspace a session renders off screen keeps its real layout for
	// the configures, popups and CaptureScene of this publish.
	c.captureTrack(capture)
	if err := c.closeHiddenPopups(ctx); err != nil {
		return nil, err
	}
	return capture, nil
}

func (c *Core) preparePublishOutputs(ctx context.Context) error {
	// Clients learn outputs and scales before the configures sized for them.
	if err := c.syncOutputs(ctx); err != nil {
		return err
	}
	// Output layout must be known before an automatic terminal can map.
	return c.spawnEmpty(ctx)
}

func (c *Core) assembleFrame(ctx context.Context, only *screen, capture *capView) ([]domain.Scene, error) {
	focus := c.keyboardFocus()
	// Before the scenes: the held window's configure is Activated.
	x11 := c.decideX11Active(focus)
	if err := c.osdWatch(ctx); err != nil {
		return nil, err
	}
	c.advanceFlash(only)
	// Like the flash: a flip of another output leaves the preview as it is.
	if c.drag != nil && (only == nil || only == c.drag.target.screen || only == c.drag.anim.screen) {
		c.advanceDropPreview(c.now())
	}
	scenes := make([]domain.Scene, 0, len(c.screens))
	// Before the first output (and after the last is unplugged) the
	// placeholder's scene has no output name: no renderer draws it.
	for i, sc := range c.screens {
		scene, err := c.sceneFor(ctx, i, sc, only, capture)
		if err != nil {
			return nil, err
		}
		scenes = append(scenes, scene)
	}
	c.configures.prune()
	// A workspace switch can hide the window under the pointer; it must not get
	// clicks. The next motion re-runs hit-testing.
	if c.pointer != 0 && !c.visible(c.pointer) {
		c.pointer = 0
		if c.grab == 0 {
			if err := c.pointerFocus(ctx, ports.PointerFocus{}); err != nil {
				return nil, err
			}
		}
	}
	if err := c.syncFocus(ctx, focus); err != nil {
		return nil, err
	}
	if err := c.syncX11Active(ctx, x11); err != nil {
		return nil, err
	}
	if err := c.updateInhibit(ctx); err != nil {
		return nil, err
	}
	c.resolveConstraint()
	return scenes, nil
}

func (c *Core) dispatchFrame(ctx context.Context, scenes []domain.Scene) error {
	if err := c.syncRoutes(ctx, scenes); err != nil {
		return err
	}
	for i, sc := range c.screens {
		sc.last = scenes[i]
	}
	latest(c.ch.Scenes, scenes)
	c.publishState()
	c.publishWorkspaces()
	stashChanged := false
	for _, sc := range c.screens {
		shown := sc.mon.Current().StashShown()
		stashChanged = stashChanged || shown != sc.publishedStashShown
		sc.publishedStashShown = shown
	}
	if stashChanged {
		// Stash modality changes immediately, even under a stationary
		// cursor. rehit preserves active grabs and drags.
		if err := c.rehit(ctx); err != nil {
			return err
		}
	}
	c.armCaptureTimer()
	// A running slide moves on the next flip, or on the fallback timer.
	if c.animating() {
		if c.frameC == nil {
			c.armFrame()
		}
	} else {
		c.stopFrame()
	}
	return nil
}
