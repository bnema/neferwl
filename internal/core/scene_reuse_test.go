package core

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/domain"
)

func TestNonFlippingSceneWindowsMatchFullPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flip, full := publishRig(t, 2), publishRig(t, 2)
		ctx := context.Background()
		// Publish directly: the layouts are settled and no timer needs to fire.
		publish := func(c *Core, only *screen) []domain.Scene {
			t.Helper()
			if err := c.publishFrame(ctx, only); err != nil {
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
		matchWindows := func(got, want domain.Scene) {
			t.Helper()
			if len(want.Windows) == 0 || !slices.Equal(got.Windows, want.Windows) {
				t.Fatalf("%s windows differ from full publication:\ngot  %+v\nwant %+v", got.Output, got.Windows, want.Windows)
			}
		}

		previous := publish(flip, nil)
		baseline := publish(full, nil)
		matchWindows(previous[1], baseline[1])
		oldA, oldB := slices.Clone(previous[0].Windows), slices.Clone(previous[1].Windows)

		unchanged := publish(flip, flip.screens[0])
		matchWindows(unchanged[1], baseline[1])
		if &unchanged[1].Windows[0] != &previous[1].Windows[0] {
			t.Fatal("unchanged B windows did not reuse the previous slice")
		}

		// Change B without a flip from B. A flip-scoped publish still has
		// to pick up B's new fullscreen layout.
		for _, c := range []*Core{flip, full} {
			c.screens[1].mon.Current().Fullscreen = oldB[0].ID
		}
		got, want := publish(flip, flip.screens[0]), publish(full, nil)
		if slices.Equal(oldB, want[1].Windows) {
			t.Fatal("setup: fullscreen did not change B's window list")
		}
		matchWindows(got[1], want[1])
		changedB := slices.Clone(got[1].Windows)
		// Rebuild B again with a different layout to overwrite scratch. The
		// changed publication must be independent of that scratch too.
		flip.screens[1].mon.Current().Fullscreen = 0
		restored := publish(flip, flip.screens[0])
		matchWindows(restored[1], baseline[1])
		if !slices.Equal(got[1].Windows, changedB) {
			t.Fatal("later publication mutated the changed B windows")
		}
		if !slices.Equal(previous[0].Windows, oldA) || !slices.Equal(previous[1].Windows, oldB) {
			t.Fatal("later publication mutated previously published windows")
		}
	})
}
