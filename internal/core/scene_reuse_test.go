package core

import (
	"context"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

func TestNonFlippingSceneWindowsMatchFullPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flip, full := publishRig(t, 2), publishRig(t, 2)
		previous := publishReuseScenes(t, flip, nil)
		baseline := publishReuseScenes(t, full, nil)
		assertReuseWindowsMatch(t, previous[1], baseline[1])
		oldA, oldB := slices.Clone(previous[0].Windows), slices.Clone(previous[1].Windows)

		unchanged := publishReuseScenes(t, flip, flip.screens[0])
		assertReuseWindowsMatch(t, unchanged[1], baseline[1])
		if &unchanged[1].Windows[0] != &previous[1].Windows[0] {
			t.Fatal("unchanged B windows did not reuse the previous slice")
		}

		// Change B without a flip from B. A flip-scoped publish still has
		// to pick up B's new fullscreen layout.
		for _, c := range []*Core{flip, full} {
			c.screens[1].mon.Current().Fullscreen = oldB[0].ID
		}
		got, want := publishReuseScenes(t, flip, flip.screens[0]), publishReuseScenes(t, full, nil)
		if slices.Equal(oldB, want[1].Windows) {
			t.Fatal("setup: fullscreen did not change B's window list")
		}
		assertReuseWindowsMatch(t, got[1], want[1])
		changedB := slices.Clone(got[1].Windows)
		// Rebuild B again with a different layout to overwrite scratch. The
		// changed publication must be independent of that scratch too.
		flip.screens[1].mon.Current().Fullscreen = 0
		restored := publishReuseScenes(t, flip, flip.screens[0])
		assertReuseWindowsMatch(t, restored[1], baseline[1])
		if !slices.Equal(got[1].Windows, changedB) {
			t.Fatal("later publication mutated the changed B windows")
		}
		if !slices.Equal(previous[0].Windows, oldA) || !slices.Equal(previous[1].Windows, oldB) {
			t.Fatal("later publication mutated previously published windows")
		}
	})
}

func TestNonFlippingSceneAndConfiguresMatchFullPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSceneReuseComparison(t)
		initial, commands := r.publish(t, "initial", nil)
		if r.flip.focusScreen != 0 {
			t.Fatal("setup: expected A focused")
		}
		target := assertReuseConfigure(t, commands, func(v ports.ConfigureWindow) bool {
			return v.Output == "B" && v.Demand.Displayed() && !v.Activated && v.Width > 0 && v.Height > 0
		})
		initialWindows := slices.Clone(initial.Windows)

		r.checkUnchangedFlips(t, initial)
		r.checkFreshConfigureReply(t, initial, target)
		r.checkFocusAndFullscreen(t, initial)
		if !slices.Equal(initial.Windows, initialWindows) {
			t.Fatal("later publication mutated the initial B windows")
		}
	})
}

func TestNonFlippingAnimatingSceneRetainedOnAFlip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSceneReuseComparison(t)
		r.publish(t, "initial", nil)
		for _, c := range []*Core{r.flip, r.full} {
			for _, sc := range c.screens {
				startRectMotions(c, sc, c.now())
			}
		}
		before, commands := r.publish(t, "start animations", nil)
		if !before.Animating || !r.flip.screens[0].last.Animating || len(commands) != 0 {
			t.Fatalf("setup: expected both outputs animating without configures, got %+v", commands)
		}
		beforeA := r.flip.screens[0].last
		beforeWindows := slices.Clone(before.Windows)

		time.Sleep(16 * time.Millisecond)
		flipped := stepScenes(t, r.flip, r.flip.screens[0])
		if a := flipped["A"]; !a.Animating || a.Seq <= beforeA.Seq || a.SameAs(beforeA) {
			t.Fatal("A did not advance on its flip")
		}
		assertReuseSceneRetained(t, "A flip with B animating", before, flipped["B"])
		if !flipped["B"].Animating || !r.flip.screens[1].springing() {
			t.Fatal("A's flip stopped B's animation")
		}
		if b := stepScenes(t, r.flip, r.flip.screens[1])["B"]; !b.Animating || b.Seq <= before.Seq || b.SameAs(before) {
			t.Fatal("B did not advance on its own flip")
		}
		if commands := drainReuseConfigures(r.flipCommands); len(commands) != 0 {
			t.Fatalf("animation frames changed settled configures: %+v", commands)
		}
		if !slices.Equal(before.Windows, beforeWindows) {
			t.Fatal("later flips mutated the previous B windows")
		}
	})
}

func TestNonFlippingConfigureDeliveredFromOutboxAfterAFlip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSceneReuseComparison(t)
		initial, commands := r.publish(t, "initial", nil)
		target := assertReuseConfigure(t, commands, func(v ports.ConfigureWindow) bool {
			return v.Output == "B" && v.Demand.Displayed() && !v.Activated && v.Width > 0 && v.Height > 0
		})
		// With the consumer backed up, B's unchanged state still needs a reply.
		out := make(chan ports.ClientCommand, 1)
		marker := ports.PointerFocus{}
		out <- marker
		r.flip.ch.Commands = out
		for _, c := range []*Core{r.flip, r.full} {
			c.configures.answer[target.ID] = true
		}
		got := publishReuseScenes(t, r.flip, r.flip.screens[0])[1]
		want := publishReuseScenes(t, r.full, nil)[1]
		assertReuseSceneRetained(t, "A flip with B configure queued", initial, got)
		if !got.SameAs(want) || got.Seq != want.Seq || got.Animating != want.Animating {
			t.Fatal("queued B configure changed the scene relative to full publication")
		}
		if backlog := r.flip.out.backlog(); backlog != 1 {
			t.Fatalf("expected one queued configure, got backlog %d", backlog)
		}
		if cmd := <-out; cmd != marker {
			t.Fatalf("queued configure displaced the earlier command: %+v", cmd)
		}
		if err := r.flip.out.flush(context.Background(), out, r.flip.out.pushed); err != nil {
			t.Fatal(err)
		}
		gotCommands, wantCommands := drainReuseConfigures(out), drainReuseConfigures(r.fullCommands)
		if len(gotCommands) != 1 || !slices.Equal(gotCommands, wantCommands) || gotCommands[0].Serial <= target.Serial {
			t.Fatalf("expected one fresh B configure matching full publication: got %+v, want %+v", gotCommands, wantCommands)
		}
		target.Serial = gotCommands[0].Serial
		if gotCommands[0] != target || r.flip.configures.sent[target.ID] != target || r.flip.configures.pending[target.ID] != target.Serial {
			t.Fatalf("queued reply did not preserve B's configure or record its new serial: got %+v, want %+v", gotCommands[0], target)
		}
	})
}

type sceneReuseComparison struct {
	flip, full                 *Core
	flipCommands, fullCommands <-chan ports.ClientCommand
}

func newSceneReuseComparison(t *testing.T) sceneReuseComparison {
	t.Helper()
	flip, full := publishRig(t, 2), publishRig(t, 2)
	flipCommands, fullCommands := make(chan ports.ClientCommand, 64), make(chan ports.ClientCommand, 64)
	flip.ch.Commands, full.ch.Commands = flipCommands, fullCommands
	return sceneReuseComparison{flip: flip, full: full, flipCommands: flipCommands, fullCommands: fullCommands}
}

func (r sceneReuseComparison) publish(t *testing.T, phase string, only *screen) (domain.Scene, []ports.ConfigureWindow) {
	t.Helper()
	got := publishReuseScenes(t, r.flip, only)[1]
	want := publishReuseScenes(t, r.full, nil)[1]
	if !got.SameAs(want) || got.Seq != want.Seq || got.Animating != want.Animating {
		t.Fatalf("%s: B scene differs from full publication:\ngot  %+v\nwant %+v", phase, got, want)
	}
	commands, expected := drainReuseConfigures(r.flipCommands), drainReuseConfigures(r.fullCommands)
	if !slices.Equal(commands, expected) {
		t.Fatalf("%s: configure commands differ from full publication:\ngot  %+v\nwant %+v", phase, commands, expected)
	}
	return got, commands
}

func (r sceneReuseComparison) checkUnchangedFlips(t *testing.T, initial domain.Scene) {
	t.Helper()
	sent, pending := maps.Clone(r.flip.configures.sent), maps.Clone(r.flip.configures.pending)
	for range 3 {
		scene, commands := r.publish(t, "unchanged A flip", r.flip.screens[0])
		assertReuseSceneRetained(t, "unchanged A flip", initial, scene)
		if len(commands) != 0 || !maps.Equal(r.flip.configures.sent, sent) || !maps.Equal(r.flip.configures.pending, pending) {
			t.Fatalf("unchanged A flip churned configure state: commands=%+v", commands)
		}
	}
}

func (r sceneReuseComparison) checkFreshConfigureReply(t *testing.T, initial domain.Scene, target ports.ConfigureWindow) {
	t.Helper()
	// A refused state request needs a reply even when nothing changes on screen.
	for _, c := range []*Core{r.flip, r.full} {
		c.configures.answer[target.ID] = true
	}
	scene, commands := r.publish(t, "unchanged B with configure reply", r.flip.screens[0])
	assertReuseSceneRetained(t, "unchanged B with configure reply", initial, scene)
	if len(commands) != 1 || commands[0].Serial <= target.Serial {
		t.Fatalf("expected a fresh reply for B, got %+v", commands)
	}
	reply := target
	reply.Serial = commands[0].Serial
	if commands[0] != reply {
		t.Fatalf("expected unchanged B configure with fresh serial: got %+v, want %+v", commands[0], reply)
	}
}

func (r sceneReuseComparison) checkFocusAndFullscreen(t *testing.T, initial domain.Scene) {
	t.Helper()
	// Move global focus to B and make its focused window fullscreen, without a B flip.
	for _, c := range []*Core{r.flip, r.full} {
		c.focusScreen = 1
	}
	focused, commands := r.publish(t, "focus B", r.flip.screens[0])
	active := assertReuseConfigure(t, commands, func(v ports.ConfigureWindow) bool {
		return v.Output == "B" && v.Activated && v.Demand.Displayed() && !v.Fullscreen
	})
	assertReuseWindowChanged(t, initial, focused, active.ID, false)
	focusedWindows := slices.Clone(focused.Windows)

	for _, c := range []*Core{r.flip, r.full} {
		c.screens[1].mon.Current().Fullscreen = active.ID
	}
	fullscreen, commands := r.publish(t, "fullscreen B", r.flip.screens[0])
	assertReuseWindowChanged(t, focused, fullscreen, active.ID, true)
	assertReuseConfigure(t, commands, func(v ports.ConfigureWindow) bool {
		return v.Output == "B" && v.ID == active.ID && v.Activated && v.Demand.Displayed() && v.Fullscreen &&
			v.Width == fullscreen.OutputWidth && v.Height == fullscreen.OutputHeight
	})
	if !slices.Equal(focused.Windows, focusedWindows) {
		t.Fatal("fullscreen publication mutated the previously focused B windows")
	}
}

func assertReuseSceneRetained(t *testing.T, phase string, initial, scene domain.Scene) {
	t.Helper()
	if scene.Seq != initial.Seq || !scene.SameAs(initial) || len(scene.Windows) == 0 || &scene.Windows[0] != &initial.Windows[0] {
		t.Fatalf("%s: unchanged B scene lost its sequence or window storage", phase)
	}
}

func drainReuseConfigures(ch <-chan ports.ClientCommand) (commands []ports.ConfigureWindow) {
	for {
		select {
		case cmd := <-ch:
			if v, ok := cmd.(ports.ConfigureWindow); ok {
				commands = append(commands, v)
			}
		default:
			return commands
		}
	}
}

func assertReuseConfigure(t *testing.T, commands []ports.ConfigureWindow, match func(ports.ConfigureWindow) bool) ports.ConfigureWindow {
	t.Helper()
	for _, v := range commands {
		if match(v) {
			return v
		}
	}
	t.Fatalf("missing expected B configure in %+v", commands)
	return ports.ConfigureWindow{}
}

func assertReuseWindowChanged(t *testing.T, previous, scene domain.Scene, id domain.WindowID, fullscreen bool) {
	t.Helper()
	if scene.Seq <= previous.Seq {
		t.Fatalf("changed B scene kept its sequence: previous=%d current=%d", previous.Seq, scene.Seq)
	}
	for _, w := range scene.Windows {
		if w.ID == id && w.Focused && !w.Hidden && w.Fullscreen == fullscreen {
			return
		}
	}
	t.Fatalf("expected focused B window %d (fullscreen=%v) in %+v", id, fullscreen, scene.Windows)
}

// Publish directly: the layouts are settled and no timer needs to fire.
func publishReuseScenes(t *testing.T, c *Core, only *screen) []domain.Scene {
	t.Helper()
	if err := c.publishFrame(context.Background(), only); err != nil {
		t.Fatal(err)
	}
	select {
	case scenes := <-c.ch.Scenes:
		if len(scenes) != 2 || scenes[0].Output != "A" || scenes[1].Output != "B" {
			t.Fatalf("expected scenes for A and B, got %v", scenes)
		}
		return scenes
	default:
		t.Fatal("no scenes published")
		return nil
	}
}

func assertReuseWindowsMatch(t *testing.T, got, want domain.Scene) {
	t.Helper()
	if len(want.Windows) == 0 || !slices.Equal(got.Windows, want.Windows) {
		t.Fatalf("%s windows differ from full publication:\ngot  %+v\nwant %+v", got.Output, got.Windows, want.Windows)
	}
}
