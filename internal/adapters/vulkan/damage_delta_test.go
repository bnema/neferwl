package vulkan

import (
	"bytes"
	"image"
	"image/color"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSceneFieldCount fails when Scene gains or loses a field: sceneDelta
// lists the fields that force a full redraw.
func TestSceneFieldCount(t *testing.T) {
	// Routes and Animating are scheduling metadata, intentionally ignored
	// by sceneDelta: neither draws anything.
	const fields = 31
	assert.Equal(t, fields, len(reflect.VisibleFields(reflect.TypeOf(domain.Scene{}))),
		"Scene fields changed: check sceneDelta (a field it does not compare must force a full redraw or be covered), then this count")
}

// TestSceneWindowFieldCount fails when SceneWindow gains or loses a field:
// sceneDelta compares windows by struct equality, so a new field is covered
// as long as it only changes where or how that window draws (inside Rect).
func TestSceneWindowFieldCount(t *testing.T) {
	const fields = 17
	assert.Equal(t, fields, len(reflect.VisibleFields(reflect.TypeOf(domain.SceneWindow{}))),
		"SceneWindow fields changed: check sceneDelta (a field that draws outside Rect needs its own rule), then this count")
}

func deltaScene(seq uint64, ws ...domain.SceneWindow) domain.Scene {
	return domain.Scene{Seq: seq, OutputWidth: 1000, OutputHeight: 500, Scale: 1, Background: "#000000", Windows: ws}
}

func win(id domain.WindowID, x, y, w, h int) domain.SceneWindow {
	return domain.SceneWindow{ID: id, Rect: domain.Rect{X: x, Y: y, W: w, H: h}}
}

// held is a target that holds s after a full frame of its windows.
func held(s domain.Scene) *target {
	tg := &target{}
	tg.hold(s, &damageRegion{drawn: map[domain.WindowID]heldWindow{}})
	return tg
}

func TestDamageOneWindowResizeIsUnionOfRects(t *testing.T) {
	bounds := image.Rect(0, 0, 1000, 500)
	old := deltaScene(1, win(1, 0, 0, 300, 500), win(2, 300, 0, 300, 500), win(3, 600, 0, 400, 500))
	cur := deltaScene(2, win(1, 0, 0, 300, 500), win(2, 300, 0, 300, 500), win(3, 600, 0, 380, 400))
	d := newDamage(held(old), cur, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(600, 0, 1000, 500), d.area)

	// Window moves: both places.
	cur = deltaScene(2, win(1, 0, 0, 300, 500), win(2, 310, 0, 300, 500), win(3, 600, 0, 400, 500))
	d = newDamage(held(old), cur, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(300, 0, 610, 500), d.area)
}

func TestDamageDeltaAtScale(t *testing.T) {
	old := deltaScene(1, win(1, 0, 0, 10, 10), win(2, 100, 0, 10, 10))
	cur := deltaScene(2, win(1, 0, 0, 10, 10), win(2, 100, 0, 20, 10))
	old.Scale, cur.Scale = 1.5, 1.5
	d := newDamage(held(old), cur, image.Rect(0, 0, 1500, 750))
	require.False(t, d.all())
	assert.Equal(t, image.Rect(150, 0, 180, 15), d.area)
}

func TestDamageDeltaWindowFieldChange(t *testing.T) {
	old := deltaScene(1, win(1, 0, 0, 100, 100), win(2, 100, 0, 100, 100))
	cur := deltaScene(2, win(1, 0, 0, 100, 100), win(2, 100, 0, 100, 100))
	cur.Windows[0].Dim = 0.3
	d := newDamage(held(old), cur, image.Rect(0, 0, 1000, 500))
	require.False(t, d.all())
	assert.Equal(t, image.Rect(0, 0, 100, 100), d.area)
}

func TestDamageDeltaFullRedraws(t *testing.T) {
	base := func() domain.Scene {
		return deltaScene(1, win(1, 0, 0, 100, 100), win(2, 100, 0, 100, 100))
	}
	bounds := image.Rect(0, 0, 1000, 500)
	for name, mod := range map[string]func(*domain.Scene){
		"camera shift over half": func(s *domain.Scene) {
			s.Windows = []domain.SceneWindow{win(1, 0, 0, 600, 500), win(2, 600, 0, 400, 500)}
			s.Windows[0].Rect.X = 50
		},
		"layer":          func(s *domain.Scene) { s.Layers = []domain.SceneLayer{{ID: 9, Rect: domain.Rect{W: 10, H: 10}}} },
		"output":         func(s *domain.Scene) { s.Output = "DP-2" },
		"size":           func(s *domain.Scene) { s.OutputWidth = 999 },
		"scale":          func(s *domain.Scene) { s.Scale = 2 },
		"transform":      func(s *domain.Scene) { s.Transform = 1 },
		"off":            func(s *domain.Scene) { s.Off = true },
		"background":     func(s *domain.Scene) { s.Background = "#111111" },
		"font":           func(s *domain.Scene) { s.Font = "x.ttf" },
		"border":         func(s *domain.Scene) { s.Border.Width = 2 },
		"workspace clip": func(s *domain.Scene) { s.WorkspaceClip = domain.Rect{W: 10, H: 10} },
		"tile inset":     func(s *domain.Scene) { s.TileInset = domain.Insets{Bottom: 10} },
		"dim":            func(s *domain.Scene) { s.Dim = 0.5 },
		"dim behind":     func(s *domain.Scene) { s.DimBehind = true },
		"indicators": func(s *domain.Scene) {
			s.CaptureIndicators = []domain.CaptureIndicator{{Rect: domain.Rect{W: 5, H: 5}}}
		},
		"capture":       func(s *domain.Scene) { s.Capture = &domain.SceneCapture{} },
		"capture scene": func(s *domain.Scene) { s.CaptureScene = &domain.Scene{} },
		"security":      func(s *domain.Scene) { s.Security.Protected = true },
		"window count":  func(s *domain.Scene) { s.Windows = s.Windows[:1] },
		"window order":  func(s *domain.Scene) { s.Windows[0], s.Windows[1] = s.Windows[1], s.Windows[0] },
		"window id":     func(s *domain.Scene) { s.Windows[1].ID = 7 },
	} {
		t.Run(name, func(t *testing.T) {
			cur := base()
			mod(&cur)
			cur.Seq = 2
			assert.True(t, newDamage(held(base()), cur, bounds).all())
		})
	}
	t.Run("seq 0 and cold target", func(t *testing.T) {
		cur := base()
		cur.Seq = 0
		assert.True(t, newDamage(held(base()), cur, bounds).all())
		cur.Seq = 2
		assert.True(t, newDamage(&target{}, cur, bounds).all())
	})
}

func TestDamageDeltaSeparators(t *testing.T) {
	sep := func(x int) domain.Separator { return domain.Separator{Rect: domain.Rect{X: x, W: 2, H: 500}} }
	a, b := sep(100), sep(200)
	old := deltaScene(1, win(1, 0, 0, 500, 500))
	old.Separators = []domain.Separator{a, b}
	cur := deltaScene(2, win(1, 0, 0, 500, 500))
	cur.Separators = []domain.Separator{a, sep(250)}
	d := newDamage(held(old), cur, image.Rect(0, 0, 1000, 500))
	require.False(t, d.all())
	assert.Equal(t, image.Rect(200, 0, 252, 500), d.area)

	// Same lines, another order: nothing differs by value.
	cur.Separators = []domain.Separator{b, a}
	d = newDamage(held(old), cur, image.Rect(0, 0, 1000, 500))
	require.False(t, d.all())
	assert.True(t, d.area.Empty())

	// A line that turns active is a different value.
	cur.Separators = []domain.Separator{a, {Rect: b.Rect, Active: true}}
	d = newDamage(held(old), cur, image.Rect(0, 0, 1000, 500))
	require.False(t, d.all())
	assert.Equal(t, image.Rect(200, 0, 202, 500), d.area)
}

func TestSceneDeltaAllocations(t *testing.T) {
	// Many separators (twenty tiles' worth): the same-length lists are
	// compared index by index, and a list that lost a line still allocates
	// nothing.
	const seps = 80
	old := deltaScene(1, win(1, 0, 0, 300, 500), win(2, 300, 0, 300, 500), win(3, 600, 0, 400, 500))
	cur := deltaScene(2, win(1, 0, 0, 300, 500), win(2, 300, 0, 300, 500), win(3, 600, 0, 380, 500))
	for i := range seps {
		s := domain.Separator{Rect: domain.Rect{X: i * 10, W: 2, H: 500}}
		old.Separators = append(old.Separators, s)
		cur.Separators = append(cur.Separators, s)
	}
	cur.Separators[5].Active = true
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	var area image.Rectangle
	var ok bool
	allocs := testing.AllocsPerRun(50, func() { area, ok = sceneDelta(old, cur, phys, 1<<30) })
	require.True(t, ok)
	assert.False(t, area.Empty())
	assert.True(t, image.Rect(50, 0, 52, 500).In(area), "the changed line is damaged: %v", area)
	assert.Zero(t, allocs, "sceneDelta must not allocate")

	short := cur
	short.Separators = cur.Separators[:seps-1]
	allocs = testing.AllocsPerRun(50, func() { area, ok = sceneDelta(old, short, phys, 1<<30) })
	require.True(t, ok)
	assert.True(t, image.Rect((seps-1)*10, 0, (seps-1)*10+2, 500).In(area), "the dropped line is damaged: %v", area)
	assert.Zero(t, allocs, "sceneDelta must not allocate with lists of different lengths")
}

// Separators are damaged where a line is in one list more often than in
// the other, whatever the order: equal lists add nothing, a changed pair
// adds both rects, a rotated list adds nothing, a duplicated line that
// replaces another adds both, a line added or dropped adds that line.
func TestSceneDeltaSeparators(t *testing.T) {
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	line := func(x int) domain.Separator { return domain.Separator{Rect: domain.Rect{X: x, W: 2, H: 10}} }
	a, b, c := line(0), line(100), line(200)
	assert.True(t, separatorDelta([]domain.Separator{a, b}, []domain.Separator{a, b}, phys).Empty())
	assert.Equal(t, image.Rect(100, 0, 202, 10), separatorDelta([]domain.Separator{a, b}, []domain.Separator{a, c}, phys))
	assert.True(t, separatorDelta([]domain.Separator{a, b, c}, []domain.Separator{b, c, a}, phys).Empty())
	assert.Equal(t, image.Rect(0, 0, 102, 10), separatorDelta([]domain.Separator{a, b, c}, []domain.Separator{a, a, c}, phys))
	assert.Equal(t, image.Rect(200, 0, 202, 10), separatorDelta([]domain.Separator{a, b}, []domain.Separator{a, b, c}, phys))
	assert.Equal(t, image.Rect(0, 0, 2, 10), separatorDelta([]domain.Separator{a, b, c}, []domain.Separator{b, c}, phys))
}

// The paint order splits at the first window that opens the floats: when
// that window changes, the whole output is redrawn.
func TestSceneDeltaFloatsStartMoves(t *testing.T) {
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	tile := func(id domain.WindowID, x int) domain.SceneWindow { return win(id, x, 0, 100, 100) }
	float := func(id domain.WindowID, x int) domain.SceneWindow {
		w := win(id, x, 0, 100, 100)
		w.Floating = true
		return w
	}
	delta := func(a, b []domain.SceneWindow) bool {
		_, ok := sceneDelta(deltaScene(1, a...), deltaScene(2, b...), phys, 1<<30)
		return ok
	}
	// A tile becomes a float: the tile lines and the veil move under it.
	assert.False(t, delta([]domain.SceneWindow{tile(1, 0), tile(2, 100)}, []domain.SceneWindow{tile(1, 0), float(2, 100)}))
	// The first float moves in the list.
	assert.False(t, delta([]domain.SceneWindow{float(1, 0), float(2, 100)}, []domain.SceneWindow{tile(1, 0), float(2, 100)}))
	// A hidden or popup float opens nothing; showing it does.
	hidden := float(2, 100)
	hidden.Hidden = true
	assert.False(t, delta([]domain.SceneWindow{tile(1, 0), hidden}, []domain.SceneWindow{tile(1, 0), float(2, 100)}))
	popup := float(2, 100)
	popup.Popup = true
	assert.False(t, delta([]domain.SceneWindow{tile(1, 0), popup}, []domain.SceneWindow{tile(1, 0), float(2, 100)}))
	// A below float or an overview preview does not open the floats.
	below := float(2, 100)
	below.Below = true
	assert.True(t, delta([]domain.SceneWindow{tile(1, 0), tile(2, 100)}, []domain.SceneWindow{tile(1, 0), below}))
	preview := float(2, 100)
	preview.Preview = 0.5
	assert.True(t, delta([]domain.SceneWindow{tile(1, 0), tile(2, 100)}, []domain.SceneWindow{tile(1, 0), preview}))
	// The same first float with another rect stays a delta.
	assert.True(t, delta([]domain.SceneWindow{tile(1, 0), float(2, 100)}, []domain.SceneWindow{tile(1, 0), float(2, 130)}))
}

// The target keeps its own copy of the compared slices: a caller reusing
// its slices in place (DRM overlay frames, capture) must not change what the
// target holds.
func TestTargetHoldCopiesSlices(t *testing.T) {
	ws := []domain.SceneWindow{win(1, 0, 0, 100, 100), win(2, 100, 0, 100, 100)}
	seps := []domain.Separator{{Rect: domain.Rect{X: 100, W: 2, H: 100}}}
	layers := []domain.SceneLayer{{ID: 9, Rect: domain.Rect{W: 10, H: 10}}}
	marks := []domain.CaptureIndicator{{Rect: domain.Rect{W: 5, H: 5}}}
	s := deltaScene(1)
	s.Windows, s.Separators, s.Layers, s.CaptureIndicators = ws, seps, layers, marks
	tg := &target{}
	d := &damageRegion{drawn: map[domain.WindowID]heldWindow{}}
	tg.hold(s, d)
	ws[1].Rect.X, seps[0].Rect.X, layers[0].ID, marks[0].Rect.W = 150, 150, 8, 6
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	// Compared with the mutated slices as the new scene, the held copy
	// differs in each; with a held reference nothing would differ.
	cur := s
	cur.Seq = 2
	_, ok := sceneDelta(tg.scene, cur, phys, 1<<30)
	assert.False(t, ok, "layers and indicators changed: full redraw")
	cur.Layers, cur.CaptureIndicators = tg.heldLayers, tg.heldIndicators
	area, ok := sceneDelta(tg.scene, cur, phys, 1<<30)
	require.True(t, ok)
	assert.Equal(t, image.Rect(100, 0, 250, 100), area, "window 2, old and new")
	// Zero allocations once the buffers are warm.
	allocs := testing.AllocsPerRun(50, func() { tg.hold(s, d) })
	assert.Zero(t, allocs, "hold must not allocate once warm")
	// A closed help sheet does not stay reachable from the held tail.
	s.Overlays = []domain.Overlay{{ID: 1, Help: &domain.HelpContent{}}}
	tg.hold(s, d)
	s.Overlays = nil
	tg.hold(s, d)
	assert.Nil(t, tg.heldOverlays[:1][0].Help)
}

// deltaCase is a frame sequence of two windows whose second one resizes.
type deltaCase struct {
	name      string
	scale     float64
	out       domain.BufferTransform
	sceneDim  float64
	floating  bool // window 2 is a float: the veil and tile lines go under it
	windowDim bool // window 1 is dimmed on some frames
}

func (c deltaCase) scene(seq uint64, i, w2 int, windows []domain.SceneWindow, seps []domain.Separator) domain.Scene {
	windows[0], windows[1] = win(1, 0, 0, 20, 48), win(2, 20, 0, w2, 48)
	windows[1].Floating = c.floating
	if c.windowDim && i%3 == 0 {
		windows[0].Dim = 0.5
	}
	seps[0] = domain.Separator{Rect: domain.Rect{X: 20, W: 1, H: 48}}
	return domain.Scene{Seq: seq, Transform: c.out, OutputWidth: 64, OutputHeight: 48, Scale: c.scale, Background: "#101010",
		Dim: c.sceneDim, Windows: windows, Separators: seps}
}

func deltaCases() []deltaCase {
	return []deltaCase{
		{name: "scale 1", scale: 1},
		{name: "scale 1.5", scale: 1.5},
		{name: "transform 90", scale: 1, out: 1},
		{name: "scene dim over tiles", scale: 1, sceneDim: 0.4, floating: true},
		{name: "window dim", scale: 1, windowDim: true},
		{name: "scale 1.5 rotated, all", scale: 1.5, out: 1, sceneDim: 0.3, floating: true, windowDim: true},
	}
}

// A partial redraw after a window resize is pixel-identical to a full
// redraw, on both targets of a double-buffered output. With reuse the scene
// slices are rewritten in place for every frame, like an output adapter
// that reuses them: the target must not have kept a reference.
func TestRendererSceneDeltaMatchesFullRedraw(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		for _, tc := range deltaCases() {
			name := tc.name
			if reuse {
				name += " reused slices"
			}
			t.Run(name, func(t *testing.T) { sceneDeltaMatchesFullRedraw(t, tc, reuse) })
		}
	}
}

func sceneDeltaMatchesFullRedraw(t *testing.T, tc deltaCase, reuse bool) {
	tw, th := tc.out.Size(int(64*tc.scale+0.5), int(48*tc.scale+0.5))
	newR := func() *Renderer {
		r := newTestRenderer(t, tw, th)
		t.Cleanup(r.Close)
		return r
	}
	damaged, full := newR(), newR()
	bufs, err := damaged.ExportTargets(2, nil, false)
	if err != nil {
		t.Skipf("no exportable targets: %v", err)
	}
	for _, b := range bufs {
		for _, p := range b.Planes {
			_ = p.File.Close()
		}
	}
	red := solidContent(t, 8, 8, color.RGBA{R: 255, A: 255})
	red.ID, red.Surface, red.Seq, red.Version = 1, 1, 1, 1
	green := solidContent(t, 8, 8, color.RGBA{G: 255, A: 255})
	green.ID, green.Surface, green.Seq, green.Version = 2, 2, 1, 1
	contents := map[domain.WindowID]domain.SurfaceContent{1: red, 2: green}
	shared := make([]domain.SceneWindow, 2)
	sharedSeps := make([]domain.Separator, 1)
	var partial int
	for i, w2 := range []int{20, 20, 30, 24, 24, 40, 20, 22} {
		windows, seps := shared, sharedSeps
		if !reuse {
			windows, seps = make([]domain.SceneWindow, 2), make([]domain.Separator, 1)
		}
		if reuse {
			clear(windows)
		}
		s := tc.scene(uint64(10+i), i, w2, windows, seps)
		damaged.UseTarget(i % 2)
		before := damaged.redrawn
		require.NoError(t, render(damaged, s, contents))
		if damaged.redrawn-before < tw*th {
			partial++
		}
		plain := s
		plain.Seq = 0
		plain.Windows = slices.Clone(s.Windows)
		plain.Separators = slices.Clone(s.Separators)
		require.NoError(t, render(full, plain, contents))
		a, b := readPixels(t, damaged), readPixels(t, full)
		if !bytes.Equal(a.Pix, b.Pix) {
			t.Fatalf("frame %d (w2=%d) differs from a full redraw", i, w2)
		}
	}
	assert.Positive(t, partial, "no frame was redrawn partially")
}

// A window's Fade changes only how it draws inside its rect: the delta is
// that rect. A leaving entry (core keeps a closed or hidden window in the
// scene while it fades) changes the window list when it appears and when
// it goes: both redraw everything, like any list change; while it fades,
// only its rect is redrawn.
func TestDamageDeltaFadeAndLeavingEntry(t *testing.T) {
	bounds := image.Rect(0, 0, 1000, 500)
	settled := deltaScene(1, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))

	faded := deltaScene(2, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))
	faded.Windows[1].Fade = 0.5
	d := newDamage(held(settled), faded, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(500, 0, 1000, 500), d.area)

	// Window 2 was unmapped: the layout re-flows and a leaving entry is
	// appended. The list changed: full redraw.
	leaving := deltaScene(3, win(1, 0, 0, 1000, 500), win(2, 500, 0, 500, 500))
	leaving.Windows[1].Fade = 0.1
	assert.True(t, newDamage(held(settled), leaving, bounds).all())

	// The fade advances: its rect only, the neighbours untouched.
	next := deltaScene(4, win(1, 0, 0, 1000, 500), win(2, 500, 0, 500, 500))
	next.Windows[1].Fade = 0.6
	d = newDamage(held(leaving), next, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(500, 0, 1000, 500), d.area)

	// The entry settled and is dropped: full redraw (its pixels are stale).
	gone := deltaScene(5, win(1, 0, 0, 1000, 500))
	assert.True(t, newDamage(held(next), gone, bounds).all())

	// A leaving float opens the floats where it is appended: the tile
	// lines and the veil move under it, so floatsStart differs.
	float := deltaScene(6, win(1, 0, 0, 1000, 500), win(2, 100, 100, 200, 200))
	float.Windows[1].Floating, float.Windows[1].Fade = true, 0.1
	assert.True(t, newDamage(held(gone), float, bounds).all())
}

func TestSceneDeltaFlashRectDamage(t *testing.T) {
	a := &domain.FocusFlash{Rect: domain.Rect{X: 10, Y: 20, W: 100, H: 80}, Width: 3, Color: "#ff0000", Alpha: 1}
	faded := *a
	faded.Alpha = 0.5
	moved := faded
	moved.Rect.X = 150
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X*2, r.Y*2, (r.X+r.W)*2, (r.Y+r.H)*2) }
	for _, tc := range []struct {
		name     string
		old, cur *domain.FocusFlash
		want     image.Rectangle
	}{
		{"appears", nil, a, phys(a.Rect)},
		{"alpha", a, &faded, phys(a.Rect)},
		{"moves", a, &moved, phys(a.Rect).Union(phys(moved.Rect))},
		{"removed", a, nil, phys(a.Rect)},
		{"idle identical", a, a, image.Rectangle{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, cur := deltaScene(1), deltaScene(2)
			old.Flash, cur.Flash = tc.old, tc.cur
			area, ok := sceneDelta(old, cur, phys, 1000000)
			require.True(t, ok)
			assert.Equal(t, tc.want, area)
		})
	}
	old, cur := deltaScene(1), deltaScene(2)
	cur.Flash = a
	_, ok := sceneDelta(old, cur, phys, 1)
	require.False(t, ok, "large damage must retain full-redraw fallback")
}

func TestDamageSelectionOutlineDelta(t *testing.T) {
	a := &domain.SelectionOutline{Rect: domain.Rect{X: 10, Y: 10, W: 40, H: 30}, Width: 2, Radius: 10, Active: true}
	b := *a
	b.Rect.X = 60
	wider, rounder := *a, *a
	wider.Width++
	rounder.Radius++
	for _, pair := range [][2]*domain.SelectionOutline{{nil, a}, {a, nil}, {a, &b}, {a, &wider}, {a, &rounder}, {a, a}} {
		old, cur := deltaScene(1), deltaScene(2)
		old.Outline, cur.Outline = pair[0], pair[1]
		area, ok := sceneDelta(old, cur, func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }, 500000)
		require.True(t, ok)
		var want image.Rectangle
		if pair[0] != pair[1] {
			for _, o := range pair {
				if o != nil {
					r := o.Rect
					want = want.Union(image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H))
				}
			}
		}
		require.Equal(t, want, area)
	}
}

func TestExpansionChangeDamagesWindow(t *testing.T) {
	old := deltaScene(1, win(1, 10, 20, 100, 100))
	cur := deltaScene(2, old.Windows[0])
	cur.Windows[0].SDRExpansion = (domain.SDRExpansion{Intensity: 0.5, PeakNits: 604, SDRWhiteNits: 203}).Curve()
	area, ok := sceneDelta(old, cur, func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }, 500000)
	require.True(t, ok)
	require.Equal(t, image.Rect(10, 20, 110, 120), area)
}

func TestDamageRectSet(t *testing.T) {
	d := &damageRegion{held: &target{}, bound: image.Rect(0, 0, 100, 100)}
	d.add(image.Rect(0, 0, 10, 10))
	d.add(image.Rect(90, 90, 100, 100))
	require.Equal(t, 200, d.pixels())
	require.Len(t, d.rects, 2)
	for i := range 7 {
		d.add(image.Rect(20+i*3, 20, 21+i*3, 21))
	}
	require.Equal(t, []image.Rectangle{d.bound}, d.rects)
	require.Equal(t, 10000, d.pixels())
	// Once collapsed, subsequent damage extends the same bounding box.
	d.add(image.Rect(50, 50, 51, 51))
	require.Len(t, d.rects, 1)
}

func TestDamageRectSetDisjointProperty(t *testing.T) {
	rng := rand.New(rand.NewPCG(12, 1))
	for range 200 {
		d := &damageRegion{held: &target{}, bound: image.Rect(0, 0, 32, 32)}
		var covered [32][32]bool
		for range 30 {
			r := image.Rect(rng.IntN(40)-4, rng.IntN(40)-4, rng.IntN(40)-4, rng.IntN(40)-4)
			d.add(r)
			for y := range 32 {
				for x := range 32 {
					covered[y][x] = covered[y][x] || image.Pt(x, y).In(r)
				}
			}
			require.LessOrEqual(t, len(d.rects), maxDamageRects)
			for i, a := range d.rects {
				require.False(t, a.Empty())
				require.True(t, a.In(d.bound))
				for _, b := range d.rects[:i] {
					require.True(t, a.Intersect(b).Empty(), "overlap: %v %v", a, b)
				}
			}
			for y := range 32 {
				for x := range 32 {
					if !covered[y][x] {
						continue
					}
					found := false
					for _, a := range d.rects {
						found = found || image.Pt(x, y).In(a)
					}
					require.True(t, found, "lost damaged pixel %d,%d", x, y)
				}
			}
		}
	}
}

func TestAppendDisjointExactCoverage(t *testing.T) {
	rng := rand.New(rand.NewPCG(12, 2))
	for range 100 {
		var rects []image.Rectangle
		var covered [16][16]bool
		for range 12 {
			r := image.Rect(rng.IntN(16), rng.IntN(16), rng.IntN(16), rng.IntN(16))
			rects = appendDisjoint(rects, r)
			for y := range 16 {
				for x := range 16 {
					covered[y][x] = covered[y][x] || image.Pt(x, y).In(r)
					count := 0
					for _, a := range rects {
						if image.Pt(x, y).In(a) {
							count++
						}
					}
					want := 0
					if covered[y][x] {
						want = 1
					}
					require.Equal(t, want, count)
				}
			}
		}
	}
}

func TestDamageClipPreservesPaintOrder(t *testing.T) {
	d := &damageRegion{held: &target{}, bound: image.Rect(0, 0, 100, 100)}
	d.add(image.Rect(0, 0, 10, 10))
	d.add(image.Rect(90, 90, 100, 100))
	ds := []draw{{pc: drawParameters{rect: [4]int32{0, 0, 100, 100}}}, {pc: drawParameters{rect: [4]int32{0, 0, 100, 100}}}}
	ds[0].pc.color = [4]float32{1, 0, 0, 0.5}
	ds[1].pc.color = [4]float32{0, 1, 0, 0.5}
	out := d.clip(ds)
	require.Len(t, out, 4)
	for i, dr := range out {
		require.Equal(t, ds[i/2].pc.color, dr.pc.color)
	}
}

func TestDisjointWindowDamageMatchesFullRedraw(t *testing.T) {
	r, full := newTestRenderer(t, 128, 128), newTestRenderer(t, 128, 128)
	scene := domain.Scene{Seq: 1, OutputWidth: 128, OutputHeight: 128, Scale: 1, Background: "#1a2030", Windows: []domain.SceneWindow{
		{ID: 1, Rect: domain.Rect{X: 2, Y: 2, W: 10, H: 10}},
		{ID: 2, Rect: domain.Rect{X: 116, Y: 116, W: 10, H: 10}},
	}}
	contents := map[domain.WindowID]domain.SurfaceContent{}
	for _, id := range []domain.WindowID{1, 2} {
		c := solidContent(t, 10, 10, color.RGBA{R: 40, G: 20, B: 10, A: 128})
		c.ID, c.Seq, c.Surface, c.Version = id, 1, uint64(id), 1
		c.Opaque = false
		contents[id] = c
	}
	require.NoError(t, render(r, scene, contents))
	r.TakeRedrawn()
	for id, c := range contents {
		px := make([]byte, 10*10*4)
		for i := 0; i < len(px); i += 4 {
			copy(px[i:], []byte{20, 40, 80, 128})
		}
		c = damagedContent(t, c.SHM.File, c, 2, px, []domain.SeqDamage{{Seq: 1, Full: true}, {Seq: 2, Rects: []domain.Rect{{W: 10, H: 10}}}})
		c.Version = 2
		contents[id] = c
	}
	require.NoError(t, render(r, scene, contents))
	require.Equal(t, 200, r.TakeRedrawn(), "two corner windows must not redraw the gap")
	scene.Seq = 2
	require.NoError(t, render(full, scene, contents))
	a, b := readPixels(t, full), readPixels(t, r)
	for y := range 128 {
		for x := range 128 {
			if a.At(x, y) != b.At(x, y) {
				t.Fatalf("pixel %d,%d full=%v partial=%v", x, y, a.At(x, y), b.At(x, y))
			}
		}
	}
}

// A change limited to the drop preview damages its old and new zone and
// thumbnail, outlines included, not the whole output.
func TestDamageDeltaDropPreview(t *testing.T) {
	bounds := image.Rect(0, 0, 1000, 500)
	old := deltaScene(1, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))
	old.DropPreview = &domain.DropPreview{Rect: domain.Rect{X: 100, Y: 100, W: 50, H: 50}}
	cur := deltaScene(2, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))
	cur.DropPreview = &domain.DropPreview{Rect: domain.Rect{X: 200, Y: 100, W: 50, H: 50}, Thumb: 1, ThumbRect: domain.Rect{X: 300, Y: 300, W: 100, H: 60}}
	d := newDamage(held(old), cur, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(98, 98, 402, 362), d.area)

	// Appearing and leaving damage only the preview.
	none := deltaScene(3, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))
	d = newDamage(held(none), old, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(98, 98, 152, 152), d.area)
	d = newDamage(held(old), none, bounds)
	require.False(t, d.all())
	assert.Equal(t, image.Rect(98, 98, 152, 152), d.area)

	// An equal preview behind another pointer damages nothing.
	same := old
	same.Seq = 2
	same.DropPreview = &domain.DropPreview{Rect: old.DropPreview.Rect}
	d = newDamage(held(old), same, bounds)
	require.False(t, d.all())
	assert.True(t, d.area.Empty())
}

// The target holds its own copy of the preview: a later write to the
// scene's preview does not change what the target holds.
func TestHoldCopiesDropPreview(t *testing.T) {
	s := deltaScene(1, win(1, 0, 0, 10, 10))
	s.DropPreview = &domain.DropPreview{Rect: domain.Rect{W: 5, H: 5}}
	tg := held(s)
	require.NotSame(t, s.DropPreview, tg.scene.DropPreview)
	s.DropPreview.Rect.W = 9
	assert.Equal(t, 5, tg.scene.DropPreview.Rect.W)
	d := &damageRegion{drawn: map[domain.WindowID]heldWindow{}}
	if n := testing.AllocsPerRun(100, func() { tg.hold(s, d) }); n != 0 {
		t.Fatalf("hold allocated %v times", n)
	}
}

// A moved edge label damages the strips beyond both bands, and only them
// plus the bands.
func TestDamageDeltaEdgeLabel(t *testing.T) {
	bounds := image.Rect(0, 0, 1000, 500)
	old := deltaScene(1, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))
	old.DropPreview = &domain.DropPreview{Rect: domain.Rect{Y: 468, W: 1000, H: 32}, Label: "workspace", LabelPx: 13, Edge: domain.DropSideBottom}
	cur := deltaScene(2, win(1, 0, 0, 500, 500), win(2, 500, 0, 500, 500))
	d := newDamage(held(old), cur, bounds)
	require.False(t, d.all())
	_, h := dropPillBound(old.DropPreview, 1)
	assert.Equal(t, image.Rect(0, 468-dropLabelMargin-h-2, 1000, 500), d.area)
}

// A changed tab bar damages its rect only.
func TestSceneDeltaTabBar(t *testing.T) {
	bar := func(title string) []domain.TabBar {
		return []domain.TabBar{{Rect: domain.Rect{X: 10, Y: 20, W: 100, H: 16}, Tabs: []domain.TabTitle{{Rect: domain.Rect{X: 10, Y: 20, W: 100, H: 16}, Title: title, Active: true, Window: 1}}}}
	}
	old, cur := deltaScene(1), deltaScene(2)
	old.TabBars, cur.TabBars = bar("a"), bar("b")
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	area, ok := sceneDelta(old, cur, phys, 1<<30)
	if !ok || area != image.Rect(10, 20, 110, 36) {
		t.Fatalf("area %v ok %v", area, ok)
	}
	cur.TabBars = bar("a")
	if area, ok := sceneDelta(old, cur, phys, 1<<30); !ok || !area.Empty() {
		t.Fatalf("unchanged: area %v ok %v", area, ok)
	}
}

// A window drawn twice (its slot, then its drag thumbnail) whose content
// needs a full-rect redraw damages both rects; the target still holds
// the slot.
func TestDamageWindowDrawnTwiceCoversBoth(t *testing.T) {
	bounds := image.Rect(0, 0, 1000, 500)
	slot, thumb := image.Rect(0, 0, 300, 500), image.Rect(600, 300, 700, 400)
	old := deltaScene(1, win(1, 0, 0, 300, 500))
	tg := held(old)
	tg.windows = map[domain.WindowID]heldWindow{1: {seq: 1, rect: slot}}
	for name, c := range map[string]domain.SurfaceContent{
		"children": {Seq: 2, Width: 10, Height: 10, Children: []domain.Subsurface{{}}},
		"history":  {Seq: 2, Width: 10, Height: 10},
	} {
		cur := old
		cur.Seq = 2
		d := newDamage(tg, cur, bounds)
		require.False(t, d.all(), name)
		d.window(1, c, slot)
		d.window(1, c, thumb)
		assert.Equal(t, slot.Union(thumb), d.area, name)
		assert.Equal(t, slot, d.drawn[1].rect, name)
	}
	d := newDamage(tg, deltaScene(2, win(1, 0, 0, 300, 500)), bounds)
	d.window(2, domain.SurfaceContent{Seq: 1}, slot)
	d.window(2, domain.SurfaceContent{Seq: 1}, thumb)
	assert.Equal(t, slot.Union(thumb), d.area, "new window")
}
