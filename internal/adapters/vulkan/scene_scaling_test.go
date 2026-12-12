package vulkan

import (
	"image"
	"slices"
	"strconv"
	"testing"

	"github.com/bnema/neferwl/internal/adapters/overlaydraw"
	"github.com/bnema/neferwl/internal/domain"
)

// BenchmarkSceneScaling measures steady-state CPU draw generation for a full
// scene. Single-pixel solids exercise the client draw path without GPU imports.
func BenchmarkSceneScaling(b *testing.B) {
	for _, grid := range []struct{ cols, rows int }{{1, 1}, {4, 2}, {8, 4}, {8, 8}, {16, 8}} {
		n := grid.cols * grid.rows
		b.Run("windows="+strconv.Itoa(n), func(b *testing.B) {
			r, s, contents := scalingScene(grid.cols, grid.rows, 8)
			benchmarkScalingDraws(b, r, s, contents, 3*n)
		})
	}
}

// BenchmarkDecorationScaling measures square borders with and without one
// attached compositor label per window, using the CPU draw walk only.
func BenchmarkDecorationScaling(b *testing.B) {
	for _, grid := range []struct{ cols, rows int }{{4, 2}, {8, 4}, {8, 8}, {16, 8}} {
		n := grid.cols * grid.rows
		b.Run("windows="+strconv.Itoa(n), func(b *testing.B) {
			b.Run("square", func(b *testing.B) {
				r, s, contents := scalingScene(grid.cols, grid.rows, 0)
				benchmarkScalingDraws(b, r, s, contents, 6*n)
			})
			b.Run("square+overlay", func(b *testing.B) {
				r, s, contents := scalingScene(grid.cols, grid.rows, 0)
				addScalingOverlays(r, &s)
				benchmarkScalingDraws(b, r, s, contents, 7*n)
			})
		})
	}
}

func benchmarkScalingDraws(b *testing.B, r *Renderer, s domain.Scene, contents map[domain.WindowID]domain.SurfaceContent, want int) {
	b.Helper()
	dmg := newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height))
	draws := r.draws(s, contents, dmg)
	if len(draws) != want {
		b.Fatalf("got %d draws, want %d", len(draws), want)
	}
	overlays := 0
	for _, d := range draws {
		if d.shm != nil {
			overlays++
		}
	}
	if overlays != len(s.Overlays) {
		b.Fatalf("got %d SHM draws, want %d overlay draws", overlays, len(s.Overlays))
	}
	b.ReportAllocs()
	var n int
	for b.Loop() {
		n = len(r.draws(s, contents, dmg))
	}
	if n != want {
		b.Fatalf("got %d draws after timing, want %d", n, want)
	}
	b.ReportMetric(float64(n), "draws/op")
}

func addScalingOverlays(r *Renderer, s *domain.Scene) {
	s.Overlays = make([]domain.Overlay, 0, len(s.Windows))
	r.shm = make(map[shmKey]*shmSurface, len(s.Windows))
	bg, fg := overlaydraw.Colors(s.Border.Active, "", "")
	style := overlaydraw.Style{FontPx: overlaydraw.FontPixels(0, 0, 0, 0, s.Scale, 0), Background: bg, Foreground: fg}
	const text = "f"
	_, w, h := r.overlayRaster.Label(text, 0, s.Scale, style)
	for _, win := range s.Windows {
		o := domain.Overlay{ID: uint64(win.ID), Seq: 1, Window: win.ID, Kind: domain.OverlayLabel, Anchor: domain.AnchorTopCenter, Text: text}
		s.Overlays = append(s.Overlays, o)
		// Model a previously uploaded label so the real overlay walk emits
		// its quad without allocating or copying a Vulkan buffer.
		key := shmKey{overlay: o.ID, scale: s.Scale, style: style}
		r.shm[key] = &shmSurface{bufs: [2]*shmCopy{{valid: true, holds: shmState{w: w, h: h, seq: o.Seq}}}}
	}
}

func scalingScene(cols, rows, radius int) (*Renderer, domain.Scene, map[domain.WindowID]domain.SurfaceContent) {
	const width, height, gap, border = 3840, 2160, 8, 2
	n := cols * rows
	r := &Renderer{width: width, height: height}
	s := domain.Scene{
		OutputWidth: width, OutputHeight: height, Scale: 1, Background: "#20242a",
		Border:     domain.Border{Width: border, Radius: radius, Active: "#88aaff", Inactive: "#555b66"},
		Windows:    make([]domain.SceneWindow, 0, n),
		Separators: make([]domain.Separator, 0, 4*n),
	}
	contents := make(map[domain.WindowID]domain.SurfaceContent, n)
	solid := &domain.SolidColor{R: 0.25, G: 0.3, B: 0.4, A: 1}
	cellW, cellH := (width-gap)/cols, (height-gap)/rows
	for i := range n {
		id := domain.WindowID(i + 1)
		x, y := gap+i%cols*cellW, gap+i/cols*cellH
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
	return r, s, contents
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

func TestIndexedSeparatorsMatchScan(t *testing.T) {
	r, s, _ := scalingScene(8, 8, 0)
	// Interleave owners, mix active and inactive lines within each owner,
	// and include shared tile lines (Window 0) in the same list.
	original := slices.Clone(s.Separators)
	for i := range s.Separators {
		sep := original[(i*37)%len(original)]
		sep.Active = i%3 == 0
		if i%17 == 0 {
			sep.Window = 0
		}
		s.Separators[i] = sep
	}
	paint := func(scene domain.Scene, dst []draw) ([]draw, bool) {
		w := sceneWalk{r: r, s: scene, scale: 1, alpha: 0.75,
			bounds: image.Rect(0, 0, r.width, r.height), draws: dst[:0],
			active: parseColor(scene.Border.Active), inactive: parseColor(scene.Border.Inactive)}
		w.separators(0)
		if w.sepHeads != nil {
			t.Fatal("Window 0 built a separator index")
		}
		// Query the same owners even when scene.Windows is shortened to force scanning.
		for _, win := range s.Windows {
			w.separators(win.ID)
		}
		// Query shared lines again to compare indexed and linear Window 0 draws.
		w.separators(0)
		return w.draws, w.sepHeads != nil
	}
	check := func(indexed bool) []draw {
		t.Helper()
		scan := s
		scan.Windows = scan.Windows[:63]
		want, _ := paint(scan, nil)
		got, usedIndex := paint(s, nil)
		if usedIndex != indexed || !slices.Equal(got, want) {
			t.Fatalf("index used: %t (want %t); equal draws: %t (got %d, want %d)", usedIndex, indexed, slices.Equal(got, want), len(got), len(want))
		}
		return got
	}
	check(true)
	// Remove an owner entirely, change colors, and reuse the renderer.
	for i := range s.Separators {
		if s.Separators[i].Window == 1 {
			s.Separators[i].Window = 0
		}
	}
	s.Border.Active = ""
	s.Separators = s.Separators[:255]
	check(false)
	s.Separators = s.Separators[:256]
	dst := check(true)
	if allocs := testing.AllocsPerRun(100, func() { paint(s, dst) }); allocs != 0 {
		t.Fatalf("got %g steady-state allocations per walk, want zero", allocs)
	}
}
