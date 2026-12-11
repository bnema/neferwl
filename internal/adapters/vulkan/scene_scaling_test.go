package vulkan

import (
	"image"
	"strconv"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

// BenchmarkSceneScaling measures steady-state CPU draw generation for a full
// scene. Single-pixel solids exercise the client draw path without GPU imports.
func BenchmarkSceneScaling(b *testing.B) {
	for _, grid := range []struct{ cols, rows int }{{1, 1}, {4, 2}, {8, 4}, {8, 8}, {16, 8}} {
		n := grid.cols * grid.rows
		b.Run("windows="+strconv.Itoa(n), func(b *testing.B) {
			const width, height, gap, border, radius = 3840, 2160, 8, 2, 8
			r := &Renderer{width: width, height: height}
			s := domain.Scene{
				OutputWidth: width, OutputHeight: height, Scale: 1, Background: "#20242a",
				Border:     domain.Border{Width: border, Radius: radius, Active: "#88aaff", Inactive: "#555b66"},
				Windows:    make([]domain.SceneWindow, 0, n),
				Separators: make([]domain.Separator, 0, 4*n),
			}
			contents := make(map[domain.WindowID]domain.SurfaceContent, n)
			solid := &domain.SolidColor{R: 0.25, G: 0.3, B: 0.4, A: 1}
			cellW, cellH := (width-gap)/grid.cols, (height-gap)/grid.rows
			for i := range n {
				id := domain.WindowID(i + 1)
				x, y := gap+i%grid.cols*cellW, gap+i/grid.cols*cellH
				w, h := cellW-gap, cellH-gap
				focused := i == n-1
				s.Windows = append(s.Windows, domain.SceneWindow{
					ID: id, Rect: domain.Rect{X: x, Y: y, W: w, H: h}, Radius: radius,
					Inset: domain.SideAll, Focused: focused,
				})
				// Gapped tiles own a separator strip on each inset edge.
				for _, rect := range [...]domain.Rect{
					{X: x, Y: y, W: border, H: h},
					{X: x + w - border, Y: y, W: border, H: h},
					{X: x, Y: y, W: w, H: border},
					{X: x, Y: y + h - border, W: w, H: border},
				} {
					s.Separators = append(s.Separators, domain.Separator{Rect: rect, Window: id, Active: focused})
				}
				contents[id] = domain.SurfaceContent{
					ID: id, Width: 1, Height: 1, LogicalW: w - 2*border, LogicalH: h - 2*border,
					Solid: solid, Opaque: true,
				}
			}
			dmg := newDamage(&target{}, s, image.Rect(0, 0, width, height))
			if got := len(r.draws(s, contents, dmg)); got != 3*n {
				b.Fatalf("got %d draws, want %d (ring, body and content per window)", got, 3*n)
			}
			b.ReportAllocs()
			var draws int
			for b.Loop() {
				draws = len(r.draws(s, contents, dmg))
			}
			b.ReportMetric(float64(draws), "draws/op")
		})
	}
}
