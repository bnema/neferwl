package core

import (
	"context"
	"fmt"
	"testing"

	"github.com/bnema/neferwl/internal/core/motion"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// BenchmarkPublishScaling measures page flips on one animating output as
// more idle outputs (each with the same six windows) are added. The bars
// variant gives every output a top bar with an exclusive zone.
func BenchmarkPublishScaling(b *testing.B) {
	for _, outputs := range []int{1, 2, 4} {
		for _, subscribers := range []bool{false, true} {
			b.Run(fmt.Sprintf("outputs=%d/subscribers=%t", outputs, subscribers), func(b *testing.B) {
				benchmarkPublishScaling(b, outputs, subscribers, false)
			})
		}
		b.Run(fmt.Sprintf("outputs=%d/subscribers=false/bars=true", outputs), func(b *testing.B) {
			benchmarkPublishScaling(b, outputs, false, true)
		})
	}
}

func benchmarkPublishScaling(b *testing.B, outputs int, subscribers, bars bool) {
	b.StopTimer()
	c := setupPublishScaling(b, outputs, subscribers, bars)
	ctx := context.Background()
	only := c.screens[0]
	ws := only.mon.Current()
	step := func() {
		if err := c.step(ctx, only); err != nil {
			b.Fatal(err)
		}
		<-c.ch.Scenes
	}
	defer c.stopFrame()
	b.ReportAllocs()
	b.ResetTimer()
	// Restart the springs outside the measurement in short batches. The
	// real clock and frame timer stay in use, but long benchtimes don't
	// turn this into a benchmark of settled frames.
	const batchSize = 1024
	for done := 0; done < b.N; {
		t0 := c.now()
		ws.LandColumns(c.spring(motion.ViewSpring(100, 0), t0))
		ws.DragColumns(float64(ws.View) + 100)
		startRectMotions(c, only, t0)
		step() // Warm publish caches and drain the scene before timing.
		if bars && done == 0 {
			checkPublishScalingHits(b, c, only)
		}
		if subscribers && done == 0 {
			if len(c.ch.State) != 1 || len(c.ch.Workspaces) != 1 {
				b.Fatal("no initial subscriber snapshots")
			}
			<-c.ch.State
			<-c.ch.Workspaces
		}

		n := min(batchSize, b.N-done)
		b.StartTimer()
		for range n {
			step()
		}
		b.StopTimer()
		checkPublishScalingBatch(b, c, only, ws)
		done += n
	}
}

func setupPublishScaling(b *testing.B, outputs int, subscribers, bars bool) *Core {
	b.Helper()
	c := publishRig(b, outputs)
	if len(c.screens) != outputs {
		b.Fatalf("got %d screens, want %d", len(c.screens), outputs)
	}
	if bars {
		c.setLayers(publishScalingBars(c))
		c.refreshShown()
	}
	for _, sc := range c.screens {
		if sc.name() == "" || len(sc.settledLayout) != 6 {
			b.Fatalf("expected a real output with six windows, got %q with %d", sc.name(), len(sc.settledLayout))
		}
	}
	if subscribers {
		c.ch.State = make(chan domain.State, 1)
		c.ch.Workspaces = make(chan domain.Workspaces, 1)
	}
	return c
}

// checkPublishScalingHits fails unless two consecutive flips of only reuse
// each idle output's published scene (a whole-scene cache hit shares its
// Separators storage). It runs with the timer stopped.
func checkPublishScalingHits(b *testing.B, c *Core, only *screen) {
	b.Helper()
	var prev []domain.Scene
	for range 2 {
		if err := c.step(context.Background(), only); err != nil {
			b.Fatal(err)
		}
		next := <-c.ch.Scenes
		for i, sc := range c.screens {
			if sc == only || prev == nil {
				continue
			}
			if !c.staticSceneOutput(sc, nil) {
				b.Fatalf("idle output %s is not cache eligible", sc.name())
			}
			was, now := prev[i], next[i]
			if now.Output != sc.name() || len(now.Separators) == 0 || len(was.Separators) == 0 ||
				now.Seq != was.Seq || &now.Separators[0] != &was.Separators[0] {
				b.Fatalf("idle output %s missed the scene cache", sc.name())
			}
		}
		prev = next
	}
}

// publishScalingBars is one 20px top bar, with its exclusive zone, per output.
func publishScalingBars(c *Core) []domain.LayerSurface {
	bars := make([]domain.LayerSurface, 0, len(c.screens))
	for i, sc := range c.screens {
		bars = append(bars, domain.LayerSurface{ID: WindowID(1000 + i), Layer: domain.LayerTop,
			Anchor: ports.AnchorTop | ports.AnchorLeft | ports.AnchorRight, Height: 20, ExclusiveZone: 20, Output: sc.name()})
	}
	return bars
}

func checkPublishScalingBatch(b *testing.B, c *Core, only *screen, ws *Workspace) {
	b.Helper()
	if len(only.rects) != 6 || !ws.SlidesRunning() || c.animatingOther(only) {
		b.Fatal("expected six rect motions and a camera slide on only the stepped output")
	}
	if len(c.ch.State) != 0 || len(c.ch.Workspaces) != 0 {
		b.Fatal("animation republished an unchanged subscriber snapshot")
	}
}
