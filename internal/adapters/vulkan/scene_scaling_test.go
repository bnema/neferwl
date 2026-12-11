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

func TestRingColorChangingScenes(t *testing.T) {
	r := &Renderer{}
	const active = "#88aaff"
	const inactive = "#555b66"
	s := domain.Scene{
		Border:  domain.Border{Active: active, Inactive: inactive},
		Windows: make([]domain.SceneWindow, 64),
	}
	const a, b, c, missing domain.WindowID = 101, 2003, 30005, 400007
	seps := []domain.Separator{
		{Window: a, Active: true}, {Window: b}, {Window: c},
		{Window: a}, {Window: c, Active: true}, {Window: b},
	}
	// Use the same renderer across same-size scenes, then cross back to
	// the scan path and grow again. Shared lines must not color a window.
	check := func(indexed bool, want [4]string) {
		t.Helper()
		w := sceneWalk{r: r, s: s}
		for i, id := range [...]domain.WindowID{a, b, c, missing} {
			if got := w.ringColor(id); got != want[i] {
				t.Errorf("window %d, indexed=%t: got %q, want %q", id, indexed, got, want[i])
			}
		}
		if (w.rings != nil) != indexed {
			t.Errorf("ring index built = %t, want %t", w.rings != nil, indexed)
		}
	}
	s.Separators = append(make([]domain.Separator, 256-len(seps)), seps...)
	check(true, [4]string{active, inactive, active, ""})
	clear(s.Separators)
	copy(s.Separators, []domain.Separator{{Window: b, Active: true}, {Window: c}})
	check(true, [4]string{"", active, inactive, ""})
	s.Separators = s.Separators[:255]
	check(false, [4]string{"", active, inactive, ""})
	s.Separators = s.Separators[:256]
	s.Windows = s.Windows[:63]
	check(false, [4]string{"", active, inactive, ""})
	s.Windows = s.Windows[:64]
	s.Border.Active = "" // An active line still wins over an inactive one.
	s.Separators = append(make([]domain.Separator, 256-len(seps)), seps...)
	check(true, [4]string{"", inactive, "", ""})
}
