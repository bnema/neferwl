package core

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
	"github.com/stretchr/testify/require"
)

// flipSceneCacheB publishes for a flip on A and returns B, the cache candidate.
func flipSceneCacheB(t *testing.T, c *Core) domain.Scene {
	t.Helper()
	return publishReuseScenes(t, c, c.screens[0])[1]
}

func requireSceneCacheHit(t *testing.T, prev, next domain.Scene) {
	t.Helper()
	require.True(t, next.SameAs(prev), "visual scene changed")
	require.Equal(t, prev.Seq, next.Seq)
	require.Equal(t, prev.Animating, next.Animating)
	require.Equal(t, prev.Routes, next.Routes)
	// The older window-only optimization also shares Windows and Seq.
	// Separator storage distinguishes a whole-scene hit from a rebuild.
	require.NotEmpty(t, prev.Separators)
	require.NotEmpty(t, next.Separators)
	require.Same(t, &prev.Separators[0], &next.Separators[0])
}

func TestSceneCacheWarmHit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		warm := flipSceneCacheB(t, c)
		requireSceneCacheHit(t, warm, flipSceneCacheB(t, c))

		for _, only := range []*screen{c.screens[1], nil} {
			rebuilt := publishReuseScenes(t, c, only)[1]
			require.True(t, rebuilt.SameAs(warm))
			require.Equal(t, warm.Seq, rebuilt.Seq)
			require.NotSame(t, &warm.Separators[0], &rebuilt.Separators[0])
			// A hit uses the most recently published scene's storage, even
			// when a full or B-scoped build kept the sequence.
			requireSceneCacheHit(t, rebuilt, flipSceneCacheB(t, c))
		}
	})
}

func TestSceneCacheInvalidatesAndRecoversAfterFullPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		c.cfg.Background.Color = "#123456"
		warm := flipSceneCacheB(t, c)

		c.cfg.Background.Color = "#abcdef"
		changed := flipSceneCacheB(t, c)
		require.Equal(t, "#abcdef", changed.Background)
		require.Greater(t, changed.Seq, warm.Seq)
		requireSceneCacheHit(t, changed, flipSceneCacheB(t, c))

		c.cfg.Background.Color = "#fedcba"
		full := publishReuseScenes(t, c, nil)[1]
		require.Greater(t, full.Seq, changed.Seq)
		require.Equal(t, "#fedcba", full.Background)

		// The old key matches again, but its Seq is no longer published.
		c.cfg.Background.Color = changed.Background
		recovered := flipSceneCacheB(t, c)
		require.Greater(t, recovered.Seq, full.Seq)
		require.True(t, recovered.SameAs(changed))
		requireSceneCacheHit(t, recovered, flipSceneCacheB(t, c))
	})
}

func TestSceneCacheFocusAndGeometry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		b := c.screens[1]
		ws := b.mon.Current()
		b.mon.SetGaps(4) // Keep a border even if the smaller viewport shows only one tile.
		warm := flipSceneCacheB(t, c)
		windows, separators := slices.Clone(warm.Windows), slices.Clone(warm.Separators)
		id, _ := b.mon.Focused()
		require.NotZero(t, id)
		require.False(t, sceneCacheWindow(t, warm, id).Focused)

		c.focusScreen = 1
		focused := flipSceneCacheB(t, c)
		require.Greater(t, focused.Seq, warm.Seq)
		require.True(t, sceneCacheWindow(t, focused, id).Focused)
		requireSceneCacheHit(t, focused, flipSceneCacheB(t, c))

		// Reorder tiles without changing output geometry or the focused ID.
		ws.MoveColumn(-1)
		moved := flipSceneCacheB(t, c)
		require.Greater(t, moved.Seq, focused.Seq)
		require.Equal(t, focused.WorkspaceClip, moved.WorkspaceClip)
		require.Equal(t, focused.TileInset, moved.TileInset)
		require.True(t, sceneCacheWindow(t, moved, id).Focused)
		require.NotEqual(t, sceneCacheWindow(t, focused, id).Rect, sceneCacheWindow(t, moved, id).Rect)
		requireSceneCacheHit(t, moved, flipSceneCacheB(t, c))

		ws.SetSize(240, 160)
		resized := flipSceneCacheB(t, c)
		require.Greater(t, resized.Seq, moved.Seq)
		require.Equal(t, Rect{X: 30, Y: 20, W: 240, H: 160}, resized.WorkspaceClip)
		require.NotEqual(t, sceneCacheWindow(t, moved, id).Rect, sceneCacheWindow(t, resized, id).Rect)
		requireSceneCacheHit(t, resized, flipSceneCacheB(t, c))
		require.Equal(t, windows, warm.Windows, "published windows mutated")
		require.Equal(t, separators, warm.Separators, "published separators mutated")
	})
}

func TestSceneCacheProtectedPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		var state domain.SecurityState
		gate := portsmocks.NewMockSessionSecurity(t)
		gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState { return state })
		c.opts.Security = gate
		warm := flipSceneCacheB(t, c)

		state = domain.SecurityState{Generation: 1, Protected: true}
		locked := flipSceneCacheB(t, c)
		require.Equal(t, state, locked.Security)
		require.Greater(t, locked.Seq, warm.Seq)
		require.Empty(t, locked.Windows)
		require.Empty(t, locked.Separators)
		require.Equal(t, "#000000", locked.Background)

		state = domain.SecurityState{Generation: 2}
		unlocked := flipSceneCacheB(t, c)
		require.Equal(t, state, unlocked.Security)
		require.Greater(t, unlocked.Seq, locked.Seq)
		require.Equal(t, warm.Windows, unlocked.Windows)
		requireSceneCacheHit(t, unlocked, flipSceneCacheB(t, c))

		// If an epoch changes without a protected scene in between, the
		// old Seq is still published but its security key must not match.
		state.Generation += 2
		next := flipSceneCacheB(t, c)
		require.Equal(t, state, next.Security)
		require.Greater(t, next.Seq, unlocked.Seq)
	})
}

func TestSceneCacheBypassesCaptureAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		warm := flipSceneCacheB(t, c)
		id, _ := c.screens[1].mon.Focused()
		require.NotZero(t, id)
		c.captureOpen(ports.CaptureSessionOpen{ID: 1, Window: id})
		require.True(t, c.captureFrame(ports.CaptureFrameTaken{Session: 1, Window: id}))

		first := flipSceneCacheB(t, c)
		next := flipSceneCacheB(t, c)
		for _, scene := range []domain.Scene{first, next} {
			require.NotNil(t, scene.Capture)
			require.Equal(t, id, scene.Capture.Window)
			require.NotNil(t, scene.CaptureScene)
			require.Equal(t, scene.Seq, scene.CaptureScene.Seq)
			require.NotEmpty(t, scene.CaptureIndicators)
		}
		require.Greater(t, first.Seq, warm.Seq)
		require.Greater(t, next.Seq, first.Seq, "capture child needs a fresh sequence")

		c.captureClose(1)
		marked := flipSceneCacheB(t, c)
		require.Nil(t, marked.Capture)
		require.Nil(t, marked.CaptureScene)
		require.NotEmpty(t, marked.CaptureIndicators, "the last capture's flash outlives the session")
		require.NotNil(t, c.capt.timerC)
		<-c.capt.timerC
		recovered := flipSceneCacheB(t, c)
		require.Greater(t, recovered.Seq, marked.Seq)
		require.True(t, recovered.SameAs(warm), "capture visuals survived removal")
		requireSceneCacheHit(t, recovered, flipSceneCacheB(t, c))
	})
}

func TestSceneCacheBypassesHelpAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		c.focusScreen = 1
		c.cfg.Help.Enable = true
		warm := flipSceneCacheB(t, c)

		c.helpToggle()
		shown := flipSceneCacheB(t, c)
		require.Greater(t, shown.Seq, warm.Seq)
		require.Len(t, shown.Overlays, 1)
		require.Equal(t, domain.OverlayHelp, shown.Overlays[0].Kind)
		require.NotNil(t, shown.Overlays[0].Help)

		c.helpToggle()
		recovered := flipSceneCacheB(t, c)
		require.Greater(t, recovered.Seq, shown.Seq)
		require.True(t, recovered.SameAs(warm), "help overlay survived removal")
		requireSceneCacheHit(t, recovered, flipSceneCacheB(t, c))
	})
}

func TestSceneCacheBypassesFlashAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		defer c.stopFrame()
		c.focusScreen = 1
		c.cfg.Focus.Flash = true
		c.cfg.Focus.FlashWidth = 2
		c.cfg.Focus.FlashOpacity = 0.6
		c.cfg.Focus.FlashDuration = flashSettle
		warm := flipSceneCacheB(t, c)

		id, _ := c.screens[1].mon.Focused()
		c.windows.mapped(ports.WindowMapped{ID: id}, c.now())
		c.requestFlash(flashWindow, id)
		require.NotNil(t, c.flash.timerC)
		<-c.flash.timerC
		require.True(t, c.flashTick())
		shown := flipSceneCacheB(t, c)
		require.NotNil(t, shown.Flash)
		require.True(t, shown.Animating)
		require.Greater(t, shown.Seq, warm.Seq)

		c.stopFlash()
		recovered := flipSceneCacheB(t, c)
		require.Greater(t, recovered.Seq, shown.Seq)
		require.False(t, recovered.Animating)
		require.True(t, recovered.SameAs(warm), "focus flash survived removal")
		requireSceneCacheHit(t, recovered, flipSceneCacheB(t, c))
	})
}

func sceneCacheWindow(t *testing.T, scene domain.Scene, id WindowID) domain.SceneWindow {
	t.Helper()
	for _, w := range scene.Windows {
		if w.ID == id {
			return w
		}
	}
	t.Fatalf("window %d missing from output %s", id, scene.Output)
	return domain.SceneWindow{}
}

func sceneCacheHDRRig(t *testing.T) (*Core, WindowID, domain.OutputHDRCaps) {
	t.Helper()
	c := publishRig(t, 2)
	c.cfg.Outputs = []domain.OutputConfig{{Name: "B", SDRExpand: domain.SDRExpandAlways, SDRExpandIntensity: 0.5, SDRBrightness: 200}}
	caps := domain.OutputHDRCaps{Output: "B", Active: true, Caps: domain.HDRCaps{Tier: domain.HDRFull, PeakNits: 800}}
	c.hdrCaps = map[string]domain.OutputHDRCaps{"B": caps}
	id, _ := c.screens[1].mon.Focused()
	require.NotZero(t, id)
	return c, id, caps
}

func requireSceneCacheSDRChange(t *testing.T, c *Core, before domain.Scene, id WindowID, want domain.SDRExpansionCurve) domain.Scene {
	t.Helper()
	next := flipSceneCacheB(t, c)
	require.Greater(t, next.Seq, before.Seq)
	require.Equal(t, want, sceneCacheWindow(t, next, id).SDRExpansion)
	requireSceneCacheHit(t, next, flipSceneCacheB(t, c))
	return next
}

func TestSceneCacheSDROutputInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, id, caps := sceneCacheHDRRig(t)
		want := domain.SDRExpansion{Intensity: 0.5, PeakNits: 800, SDRWhiteNits: 200}
		warm := flipSceneCacheB(t, c)
		require.Equal(t, want.Curve(), sceneCacheWindow(t, warm, id).SDRExpansion)
		requireSceneCacheHit(t, warm, flipSceneCacheB(t, c))

		caps.Active = false
		c.hdrCaps["B"] = caps
		inactive := requireSceneCacheSDRChange(t, c, warm, id, domain.SDRExpansionCurve{})

		caps.Active, caps.Caps.PeakNits = true, 600
		c.hdrCaps["B"] = caps
		want.PeakNits = 600
		changed := requireSceneCacheSDRChange(t, c, inactive, id, want.Curve())

		caps.Caps.PeakNits = 1000
		c.hdrCaps["B"] = caps
		want.PeakNits = 1000
		changed = requireSceneCacheSDRChange(t, c, changed, id, want.Curve())

		c.cfg.Outputs[0].SDRDecode = domain.SDRDecodeSRGB
		want.Decode = domain.SDRDecodeSRGB
		changed = requireSceneCacheSDRChange(t, c, changed, id, want.Curve())

		c.cfg.Outputs[0].SDRExpandIntensity = 0.25
		want.Intensity = 0.25
		requireSceneCacheSDRChange(t, c, changed, id, want.Curve())
	})
}

func TestSceneCacheSDRWindowInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, id, _ := sceneCacheHDRRig(t)
		c.cfg.Outputs[0].SDRExpand = domain.SDRExpandAuto
		r := c.windows.at(id)
		mode, intensity := domain.SDRExpandOn, 0.5
		r.expansionRule.sdrExpand, r.expansionRule.sdrExpandIntensity = &mode, &intensity
		want := domain.SDRExpansion{Intensity: 0.5, PeakNits: 800, SDRWhiteNits: 200}
		warm := flipSceneCacheB(t, c)
		require.Equal(t, want.Curve(), sceneCacheWindow(t, warm, id).SDRExpansion)
		requireSceneCacheHit(t, warm, flipSceneCacheB(t, c))

		// In-place edits must not retroactively change the cached values.
		intensity, want.Intensity = 0.25, 0.25
		changed := requireSceneCacheSDRChange(t, c, warm, id, want.Curve())

		r.client.ColorDescription = true
		managed := requireSceneCacheSDRChange(t, c, changed, id, domain.SDRExpansionCurve{})
		r.client.ColorDescription = false
		restored := requireSceneCacheSDRChange(t, c, managed, id, want.Curve())

		mode = domain.SDRExpandForceOff
		requireSceneCacheSDRChange(t, c, restored, id, domain.SDRExpansionCurve{})
	})
}

// Force a command failure after visual assembly but before dispatch. The
// fixture is already settled, so only the stale X11 activation sends anew.
func failSceneCachePublish(t *testing.T, c *Core, prev domain.Scene) {
	t.Helper()
	c.x11.stale = true
	seq := c.seq
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, c.publishFrame(ctx, c.screens[0]), context.Canceled)
	require.Greater(t, c.seq, seq, "publish failed before building the changed scene")
	require.Empty(t, c.ch.Scenes, "failed publish dispatched a scene")
	require.Equal(t, prev.Seq, c.screens[1].last.Seq)
}

func TestSceneCacheFailedPublishCannotHitUnpublishedKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		warm := flipSceneCacheB(t, c)
		c.cfg.Border.Inactive = "#223344"
		failSceneCachePublish(t, c, warm)
		failedSeq := c.seq

		retried := flipSceneCacheB(t, c)
		require.Greater(t, retried.Seq, failedSeq)
		require.Equal(t, "#223344", retried.Border.Inactive)
		requireSceneCacheHit(t, retried, flipSceneCacheB(t, c))
	})
}

func TestSceneCacheClearsUnpublishedCaptureMark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		warm := flipSceneCacheB(t, c)
		require.True(t, c.captureFrame(ports.CaptureFrameTaken{Output: "B"}))
		failSceneCachePublish(t, c, warm)
		require.NotEmpty(t, c.screens[1].capMarks, "failed build did not leave capture scratch")
		require.NotNil(t, c.capt.timerC)
		<-c.capt.timerC

		// The last published Seq and visual key still match. The builder
		// must nevertheless run to clear the expired, unpublished mark.
		recovered := flipSceneCacheB(t, c)
		require.True(t, recovered.SameAs(warm))
		require.Equal(t, warm.Seq, recovered.Seq)
		require.Empty(t, c.screens[1].capMarks)
		requireSceneCacheHit(t, recovered, flipSceneCacheB(t, c))
	})
}

// drainSceneCacheClientState keeps the configure and placement commands, in order.
func drainSceneCacheClientState(ch <-chan ports.ClientCommand) (commands []ports.ClientCommand) {
	for {
		select {
		case cmd := <-ch:
			switch cmd.(type) {
			case ports.ConfigureWindow, ports.PlaceWindow:
				commands = append(commands, cmd)
			}
		default:
			return commands
		}
	}
}

// warmSceneCacheComparison leaves the flip core's B cache warm: the next A
// flip with unchanged visuals must hit. Both cores have the same B scene.
func warmSceneCacheComparison(t *testing.T) (sceneReuseComparison, domain.Scene, ports.ConfigureWindow) {
	t.Helper()
	r := newSceneReuseComparison(t)
	_, commands := r.publish(t, "initial", nil)
	target := assertReuseConfigure(t, commands, func(v ports.ConfigureWindow) bool {
		return v.Output == "B" && v.Demand.Displayed() && !v.Activated && v.Width > 0 && v.Height > 0
	})
	warm, _ := r.publish(t, "populate cache", r.flip.screens[0])
	hit, _ := r.publish(t, "warm hit", r.flip.screens[0])
	requireSceneCacheHit(t, warm, hit)
	return r, hit, target
}

func TestSceneCacheHitKeepsClientStateDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, warm, target := warmSceneCacheComparison(t)
		// Neither a refused state request nor a newly positioned client
		// changes B's visual inputs, but both must still reach the client.
		for _, c := range []*Core{r.flip, r.full} {
			c.configures.answer[target.ID] = true
			c.windows.at(target.ID).client.Positioned = true
		}
		got := publishReuseScenes(t, r.flip, r.flip.screens[0])[1]
		want := publishReuseScenes(t, r.full, nil)[1]
		requireSceneCacheHit(t, warm, got)
		require.True(t, got.SameAs(want))
		require.Equal(t, want.Seq, got.Seq)

		commands := drainSceneCacheClientState(r.flipCommands)
		require.Equal(t, drainSceneCacheClientState(r.fullCommands), commands)
		require.Len(t, commands, 2)
		reply, ok := commands[0].(ports.ConfigureWindow)
		require.True(t, ok, "configure must precede its placement: %+v", commands)
		require.Greater(t, reply.Serial, target.Serial)
		target.Serial = reply.Serial
		require.Equal(t, target, reply)
		place, ok := commands[1].(ports.PlaceWindow)
		require.True(t, ok, "missing placement: %+v", commands)
		require.Equal(t, target.ID, place.ID)

		// Delivered state is recorded: the next hit sends nothing.
		requireSceneCacheHit(t, got, publishReuseScenes(t, r.flip, r.flip.screens[0])[1])
		require.Empty(t, drainSceneCacheClientState(r.flipCommands))
	})
}

func TestSceneCacheHitRestampsRoutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := publishRig(t, 2)
		commands := make(chan ports.ClientCommand, 128)
		c.ch.Commands = commands
		flipSceneCacheB(t, c)
		warm := flipSceneCacheB(t, c)
		b := c.screens[1]
		require.NotZero(t, warm.Routes)
		require.Equal(t, b.routeGen, warm.Routes)
		routeCommands(c, commands)

		// A replug forgets what was sent: B's next membership is a new gain.
		c.resetRoutes(b)
		restamped := flipSceneCacheB(t, c)
		require.True(t, restamped.SameAs(warm))
		require.Equal(t, warm.Seq, restamped.Seq)
		require.Same(t, &warm.Separators[0], &restamped.Separators[0], "expected a cache hit")
		require.Greater(t, restamped.Routes, warm.Routes)
		require.Equal(t, b.routeGen, restamped.Routes)
		require.Equal(t, restamped.Routes, b.last.Routes)
		routes := routeCommands(c, commands)
		require.Len(t, routes, 1)
		require.Equal(t, "B", routes[0].Output)
		require.Equal(t, restamped.Routes, routes[0].Gen)

		// The restamped scene is the new hit source.
		requireSceneCacheHit(t, restamped, flipSceneCacheB(t, c))
		require.Empty(t, routeCommands(c, commands))
	})
}

var (
	sceneCacheBar = domain.LayerSurface{ID: 900, Layer: domain.LayerTop, Anchor: ports.AnchorTop | ports.AnchorLeft | ports.AnchorRight,
		Width: 120, Height: 20, ExclusiveZone: 20, Output: "B"}
	sceneCacheWallpaper = domain.LayerSurface{ID: 901, Layer: domain.LayerBackground,
		Anchor: ports.AnchorTop | ports.AnchorBottom | ports.AnchorLeft | ports.AnchorRight, ExclusiveZone: -1, Output: "B"}
)

// setSceneCacheLayers applies one layer mutation to both cores, checks that
// the flip rebuilds B as full publication does, and that the next flip hits.
func setSceneCacheLayers(t *testing.T, r sceneReuseComparison, prev domain.Scene, phase string, layers ...domain.LayerSurface) domain.Scene {
	t.Helper()
	r.flip.setLayers(layers)
	r.full.setLayers(layers)
	got, _ := r.publish(t, phase, r.flip.screens[0])
	require.Greater(t, got.Seq, prev.Seq, "%s: expected a rebuild", phase)
	require.False(t, got.SameAs(prev), "%s: visual scene unchanged", phase)
	hit, _ := r.publish(t, phase+" warm hit", r.flip.screens[0])
	requireSceneCacheHit(t, got, hit)
	return hit
}

func TestSceneCacheLayersWarmHit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, warm, _ := warmSceneCacheComparison(t)
		layered := setSceneCacheLayers(t, r, warm, "bar and wallpaper", sceneCacheBar, sceneCacheWallpaper)
		require.Len(t, layered.Layers, 2)
		require.Equal(t, domain.LayerBackground, layered.Layers[0].Layer)
		require.Equal(t, sceneCacheBar.ID, layered.Layers[1].ID)
		require.Equal(t, 20, layered.TileInset.Top)
		requireSceneCacheHit(t, layered, publishReuseScenes(t, r.flip, r.flip.screens[0])[1])
	})
}

func TestSceneCacheLayerInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, warm, _ := warmSceneCacheComparison(t)
		bar, wall := sceneCacheBar, sceneCacheWallpaper
		prev := setSceneCacheLayers(t, r, warm, "layered", bar, wall)
		inset := prev.TileInset

		// Same exclusive zone, so only the layer snapshot differs.
		bar.Width = 160
		prev = setSceneCacheLayers(t, r, prev, "bar size", bar, wall)
		require.Equal(t, inset, prev.TileInset)
		x := prev.Layers[1].Rect.X
		bar.Margin[3] = 10 // Top, left and right: the zone still applies.
		prev = setSceneCacheLayers(t, r, prev, "bar position", bar, wall)
		require.Equal(t, inset, prev.TileInset)
		require.Equal(t, x+5, prev.Layers[1].Rect.X)

		prev = setSceneCacheLayers(t, r, prev, "wallpaper removed", bar)
		require.Len(t, prev.Layers, 1)
		prev = setSceneCacheLayers(t, r, prev, "wallpaper added", bar, wall)
		require.Len(t, prev.Layers, 2)

		bar.Layer = domain.LayerOverlay
		prev = setSceneCacheLayers(t, r, prev, "layer kind", bar, wall)
		require.Equal(t, domain.LayerOverlay, prev.Layers[1].Layer)
		require.Equal(t, inset, prev.TileInset)

		bar.ExclusiveZone = 30
		prev = setSceneCacheLayers(t, r, prev, "exclusive zone", bar, wall)
		require.Equal(t, 30, prev.TileInset.Top)
	})
}

// Exclusive keyboard and capture exclusion only matter to shown() over a
// covering fullscreen, which keeps the output out of the cache.
func TestSceneCacheLayerKeyboardAndFullscreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, warm, _ := warmSceneCacheComparison(t)
		bar, wall := sceneCacheBar, sceneCacheWallpaper
		prev := setSceneCacheLayers(t, r, warm, "layered", bar, wall)

		bar.Keyboard = 1
		r.flip.setLayers([]domain.LayerSurface{bar, wall})
		r.full.setLayers([]domain.LayerSurface{bar, wall})
		got, _ := r.publish(t, "exclusive keyboard", r.flip.screens[0])
		requireSceneCacheHit(t, prev, got)

		b := r.flip.screens[1]
		id, _ := b.mon.Focused()
		for _, c := range []*Core{r.flip, r.full} {
			c.screens[1].mon.Current().SetFullscreen(id, true)
		}
		require.True(t, hasFullscreen(b))
		require.False(t, r.flip.staticSceneOutput(b, nil))
		covered, _ := r.publish(t, "fullscreen", r.flip.screens[0])
		require.Greater(t, covered.Seq, prev.Seq)
		require.Len(t, covered.Layers, 2, "the exclusive bar stays over fullscreen")
	})
}

// Two shown layers with the same kind and Rect differ only by ID: swapping
// their order changes Layers, so the snapshot must compare in order.
func TestSceneCacheLayerOrderSwap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, warm, _ := warmSceneCacheComparison(t)
		a := domain.LayerSurface{ID: 910, Layer: domain.LayerTop, Anchor: ports.AnchorTop, Width: 40, Height: 10, Output: "B"}
		b := a
		b.ID = 911
		prev := setSceneCacheLayers(t, r, warm, "a then b", a, b)
		require.Equal(t, []WindowID{a.ID, b.ID}, []WindowID{prev.Layers[0].ID, prev.Layers[1].ID})
		require.Equal(t, prev.Layers[0].Rect, prev.Layers[1].Rect)
		swapped := setSceneCacheLayers(t, r, prev, "b then a", b, a)
		require.Equal(t, []WindowID{b.ID, a.ID}, []WindowID{swapped.Layers[0].ID, swapped.Layers[1].ID})
		require.Equal(t, prev.TileInset, swapped.TileInset)
	})
}
