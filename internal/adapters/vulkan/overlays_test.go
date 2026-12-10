package vulkan

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/adapters/overlaydraw"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestOverlaysDrawnAfterIndicators(t *testing.T) {
	r := newTestRenderer(t, 256, 256)
	defer r.Close()
	for _, scale := range []int{1, 2} {
		s := domain.Scene{Scale: float64(scale),
			CaptureIndicators: []domain.CaptureIndicator{{Rect: domain.Rect{W: 64, H: 64}}},
			Overlays: []domain.Overlay{
				{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 80, Y: 90}, Text: "f"},
				{ID: 2, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 100, Y: 110}, Text: "jk", Typed: 1},
			}}
		bare := s
		bare.Overlays = nil
		before := len(r.draws(bare, nil, newDamage(&target{}, bare, image.Rect(0, 0, 256, 256))))
		ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 256, 256)))
		require.Len(t, ds, before+2, "one draw per label, after the indicator's")
		for i, tl := range []image.Point{{80 * scale, 90 * scale}, {100 * scale, 110 * scale}} {
			d := ds[before+i]
			require.NotNil(t, d.shm)
			lw, lh := int(d.pc.rect[2]-d.pc.rect[0]), int(d.pc.rect[3]-d.pc.rect[1])
			inset := int(math.Round(0.25 * float64(lh)))
			require.Equal(t, int32(tl.X-lw+inset), d.pc.rect[0])
			require.Equal(t, int32(tl.Y-lh+inset), d.pc.rect[1])
			require.Greater(t, d.pc.rect[2], d.pc.rect[0])
			require.Greater(t, d.pc.rect[3], d.pc.rect[1])
			require.Equal(t, float32(1), d.pc.color[3])
		}
	}
}

func TestOverlaysAnchoredAndClampedAtTopLeft(t *testing.T) {
	r := newTestRenderer(t, 128, 128)
	defer r.Close()
	// A target at the origin puts the anchor off-screen: clamped to 0,0.
	s := domain.Scene{Scale: 1, Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 0, Y: 0}, Text: "f"}, {ID: 2, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 60, Y: 60}, Text: "f"}}}
	ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 128, 128)))
	require.Len(t, ds, 2)
	require.Equal(t, int32(0), ds[0].pc.rect[0])
	require.Equal(t, int32(0), ds[0].pc.rect[1])
	lw, lh := int(ds[1].pc.rect[2]-ds[1].pc.rect[0]), int(ds[1].pc.rect[3]-ds[1].pc.rect[1])
	inset := int(math.Round(0.25 * float64(lh)))
	require.Equal(t, int32(60-lw+inset), ds[1].pc.rect[0])
	require.Equal(t, int32(60-lh+inset), ds[1].pc.rect[1])
	require.Less(t, int(ds[1].pc.rect[2]), 60+lw, "label sits left of the target, mostly outside it")
}

func TestOverlaysAbsentDrawNothing(t *testing.T) {
	r := &Renderer{width: 64, height: 64}
	s := domain.Scene{Scale: 1}
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 64, 64))))
	s.Overlays = []domain.Overlay{{ID: 1, Kind: domain.OverlayKind(255), Text: "ignored"}}
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 64, 64))))
}

func TestOverlaysClampedInsideOutput(t *testing.T) {
	r := newTestRenderer(t, 128, 128)
	defer r.Close()
	s := domain.Scene{Scale: 1, Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 127, Y: 127}, Text: "ff"}}}
	s.Overlays[0].Style.Size = 40
	ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 128, 128)))
	require.Len(t, ds, 1)
	require.LessOrEqual(t, ds[0].pc.rect[2], int32(128))
	require.LessOrEqual(t, ds[0].pc.rect[3], int32(128))
}

func TestOverlaysRenderAndUploadOnce(t *testing.T) {
	r := newTestRenderer(t, 128, 128)
	defer r.Close()
	s := domain.Scene{Scale: 1, Seq: 1, Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 4, Y: 4}, Text: "fj"}}}
	require.NoError(t, render(r, s, nil))
	first := r.copied
	require.Positive(t, first)
	s.Seq = 2
	require.NoError(t, render(r, s, nil))
	require.Equal(t, first, r.copied, "an unchanged label is not uploaded again")
	s.Overlays[0].Style.Size = 26
	s.Seq++
	require.NoError(t, render(r, s, nil))
	require.Greater(t, r.copied, first, "size reload uploads a new raster")
	sized := r.copied
	s.Overlays[0].Style.Background = "#89b4fa"
	s.Seq++
	require.NoError(t, render(r, s, nil))
	require.Greater(t, r.copied, sized, "colour reload uploads a new raster")
}

func TestOverlaySceneDeltaOnlyOverlaysChange(t *testing.T) {
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	base := domain.Scene{Scale: 1, OutputWidth: 100, OutputHeight: 100}
	with := base
	with.Overlays = []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 1, Y: 1}, Text: "f"}}
	_, ok := sceneDelta(base, with, phys, 1<<30)
	require.False(t, ok, "labels appearing redraw the output")
	typed := with
	typed.Overlays = []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 1, Y: 1}, Text: "f", Typed: 1}}
	_, ok = sceneDelta(with, typed, phys, 1<<30)
	require.False(t, ok)
	_, ok = sceneDelta(with, with, phys, 1<<30)
	require.True(t, ok, "same labels, no damage")
}

func TestOverlaysHeldByTarget(t *testing.T) {
	s := domain.Scene{Seq: 1, Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Text: "f"}}}
	tg := &target{}
	tg.hold(s, &damageRegion{drawn: map[domain.WindowID]heldWindow{}})
	s.Overlays[0].Text = "j"
	require.Equal(t, "f", tg.scene.Overlays[0].Text, "the held scene owns its labels")
}

func TestOverlayStyleChangesSceneDamage(t *testing.T) {
	old := domain.Scene{Scale: 1, Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayLabel, Text: "f"}}}
	changed := old
	changed.Overlays = append([]domain.Overlay(nil), old.Overlays...)
	changed.Overlays[0].Style.Size = 24
	require.False(t, old.SameAs(changed))
	_, partial := sceneDelta(old, changed, func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }, 10)
	require.False(t, partial)
}

func TestOverlaySequenceReusesSurface(t *testing.T) {
	r := newTestRenderer(t, 128, 128)
	defer r.Close()
	s := domain.Scene{Scale: 1, Seq: 1, Overlays: []domain.Overlay{{ID: 42, Seq: 1, Kind: domain.OverlayLabel, Anchor: domain.AnchorOutsideTopLeft, Rect: domain.Rect{X: 40, Y: 40}, Text: "fj"}}}
	require.NoError(t, render(r, s, nil))
	first := r.copied
	require.Positive(t, first)
	require.Len(t, r.shm, 1)
	var key shmKey
	var surface *shmSurface
	for k, v := range r.shm {
		key, surface = k, v
	}
	require.Equal(t, uint64(42), key.overlay)
	s.Seq++
	s.Overlays[0].Seq = 2
	s.Overlays[0].Typed = 1
	require.NoError(t, render(r, s, nil))
	require.Len(t, r.shm, 1)
	require.Same(t, surface, r.shm[key])
	require.Equal(t, first*2, r.copied, "new sequence uploads once into the same surface")
	s.Seq++
	require.NoError(t, render(r, s, nil))
	require.Len(t, r.shm, 1)
	require.Equal(t, first*2, r.copied, "unchanged sequence does not upload")
}

func TestPhysicalChangesSceneDamage(t *testing.T) {
	old := domain.Scene{Scale: 1}
	changed := old
	changed.Physical.MMWidth = 300
	_, partial := sceneDelta(old, changed, func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }, 10)
	require.False(t, partial)
}

func TestPanelOverlaySequenceAndRetirement(t *testing.T) {
	r := newTestRenderer(t, 512, 256)
	defer r.Close()
	s := domain.Scene{Scale: 1, Seq: 1, Overlays: []domain.Overlay{{ID: 42, Seq: 1, Kind: domain.OverlayPanel, Anchor: domain.AnchorTopCenter, Rect: domain.Rect{X: 500, Y: 8}, Panel: &domain.PanelContent{Lines: [4]string{"frame time", "16 ms"}, Graph: [domain.StatsGraph]uint16{16000}}}}}
	ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 512, 256)))
	require.Len(t, ds, 1)
	d := ds[0]
	require.Equal(t, (int32(512)-(d.pc.rect[2]-d.pc.rect[0]))/2, d.pc.rect[0])
	require.Equal(t, int32(8), d.pc.rect[1])
	require.NoError(t, render(r, s, nil))
	first := r.copied
	require.Positive(t, first)
	require.Len(t, r.shm, 1)
	require.Len(t, r.panels, 1)
	var key shmKey
	var surface *shmSurface
	for k, v := range r.shm {
		key, surface = k, v
	}
	panel := r.panels[42]
	// A cache hit must not even create a raster, let alone call Draw.
	delete(r.panels, 42)
	s.Seq++
	require.NoError(t, render(r, s, nil))
	require.Empty(t, r.panels)
	require.Equal(t, first, r.copied)
	r.panels[42] = panel
	s.Seq++
	s.Overlays[0].Seq++
	s.Overlays[0].Panel = &domain.PanelContent{Lines: [4]string{"frame time", "17 ms"}, Graph: [domain.StatsGraph]uint16{17000}}
	require.NoError(t, render(r, s, nil))
	require.Len(t, r.shm, 1)
	require.Same(t, surface, r.shm[key])
	require.Same(t, panel, r.panels[42])
	require.Equal(t, first*2, r.copied)
	s.Seq++
	s.Overlays = nil
	require.NoError(t, render(r, s, nil))
	now := time.Unix(1000, 0)
	require.NoError(t, r.Trim(now))
	trimSettled(t, r, now.Add(idleTTL))
	require.Empty(t, r.shm)
	require.Empty(t, r.panels)
}

func TestPanelOverlayNilAndClamped(t *testing.T) {
	r := newTestRenderer(t, 512, 256)
	defer r.Close()
	s := domain.Scene{Scale: 2, Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayPanel, Anchor: domain.AnchorTopCenter}}}
	bounds := image.Rect(0, 0, 512, 256)
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, bounds)))
	for _, y := range []int{-100, 1000} {
		s.Overlays[0].Rect.Y = y
		s.Overlays[0].Panel = &domain.PanelContent{Lines: [4]string{"panel"}}
		ds := r.draws(s, nil, newDamage(&target{}, s, bounds))
		require.Len(t, ds, 1)
		require.GreaterOrEqual(t, ds[0].pc.rect[0], int32(0))
		require.GreaterOrEqual(t, ds[0].pc.rect[1], int32(0))
		require.LessOrEqual(t, ds[0].pc.rect[2], int32(512))
		require.LessOrEqual(t, ds[0].pc.rect[3], int32(256))
	}
}

func TestPanelOverlayBlends(t *testing.T) {
	r := newTestRenderer(t, 256, 128)
	defer r.Close()
	s := domain.Scene{Scale: 1, Background: "#0000ff", Overlays: []domain.Overlay{{ID: 1, Seq: 1, Kind: domain.OverlayPanel, Anchor: domain.AnchorTopCenter, Panel: &domain.PanelContent{Lines: [4]string{"panel"}}}}}
	s.Overlays[0].Style.Background = "#000000"
	ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, 256, 128)))
	require.Len(t, ds, 1)
	require.NoError(t, render(r, s, nil))
	pixels := readPixels(t, r)
	x, y := int(ds[0].pc.rect[0]), int(ds[0].pc.rect[1])
	require.Equal(t, color.RGBA{0, 0, 255, 255}, pixels.RGBAAt(x, y), "transparent corner preserves background")
	bottom := int(ds[0].pc.rect[3]) - 2
	center := (x + int(ds[0].pc.rect[2])) / 2
	got := pixels.RGBAAt(center, bottom)
	require.Greater(t, got.B, uint8(0), "panel background blends rather than forcing alpha to one")
	require.Less(t, got.B, uint8(255))
}

func TestPanelOverlayWidthLimitCache(t *testing.T) {
	r := newTestRenderer(t, 512, 256)
	defer r.Close()
	s := domain.Scene{Scale: 1, Overlays: []domain.Overlay{{ID: 42, Seq: 1, Kind: domain.OverlayPanel, Panel: &domain.PanelContent{Lines: [4]string{strings.Repeat("app", 100)}}}}}
	for _, width := range []int{512, 128} {
		bounds := image.Rect(0, 0, width, 256)
		walk := sceneWalk{r: r, s: s, scale: 1, bounds: bounds}
		walk.overlays()
		ds := walk.draws
		require.Len(t, ds, 1)
		require.LessOrEqual(t, int(ds[0].pc.rect[2]-ds[0].pc.rect[0]), width-48)
	}
	require.Len(t, r.shm, 2, "same sequence on resized output needs a distinct cache key")
}

func TestPanelRetirementSharedKeys(t *testing.T) {
	for _, trim := range []bool{false, true} {
		t.Run(fmt.Sprintf("trim=%t", trim), func(t *testing.T) {
			r := newTestRenderer(t, 128, 128)
			defer r.Close()
			old := shmKey{overlay: 42, scale: 1}
			current := shmKey{overlay: 42, scale: 2}
			panel := &overlaydraw.Panel{}
			r.panels = map[uint64]*overlaydraw.Panel{42: panel}
			r.frame = importTTL + 2
			r.shm[old] = &shmSurface{last: 1}
			r.shm[current] = &shmSurface{last: r.frame}
			now := time.Unix(1000, 0)
			if trim {
				r.marks = []trimMark{{frame: 1, at: now.Add(-idleTTL)}}
				require.NoError(t, r.Trim(now))
			} else {
				r.dropShm()
			}
			require.NotContains(t, r.shm, old)
			require.Contains(t, r.shm, current)
			require.Same(t, panel, r.panels[42])
			r.frame += importTTL + 1
			if trim {
				require.NoError(t, r.Trim(now.Add(2*idleTTL)))
			} else {
				r.dropShm()
			}
			require.Empty(t, r.shm)
			require.Empty(t, r.panels)
		})
	}
}

func TestAttachedPanelPlacementAndCache(t *testing.T) {
	r := newTestRenderer(t, 512, 256)
	defer r.Close()
	s := domain.Scene{Scale: 1, Background: "#0000ff", Windows: []domain.SceneWindow{{ID: 7, Rect: domain.Rect{X: 40, Y: 20, W: 300, H: 220}}}, Overlays: []domain.Overlay{{ID: 42, Window: 7, Seq: 1, Kind: domain.OverlayPanel, Anchor: domain.AnchorTopCenter, Rect: domain.Rect{Y: 12}, Style: domain.OverlayStyle{Background: "#000000"}, Panel: &domain.PanelContent{Lines: [4]string{"panel"}}}}}
	bounds := image.Rect(0, 0, 512, 256)
	draws := func() []draw { return r.draws(s, nil, newDamage(&target{}, s, bounds)) }
	ds := draws()
	first := ds[len(ds)-1]
	require.Equal(t, int32(32), first.pc.rect[1])
	require.NoError(t, render(r, s, nil))
	pixels := readPixels(t, r)
	x := int(first.pc.rect[0]+first.pc.rect[2]) / 2
	y := int(first.pc.rect[3]) - 2
	require.Less(t, pixels.RGBAAt(x, y).B, uint8(255))
	copied := r.copied
	delete(r.panels, 42) // A cache hit must not call Panel.Draw.
	s.Windows[0].Rect.X += 100
	s.Windows[0].Rect.Y += 10
	ds = draws()
	moved := ds[len(ds)-1]
	require.Equal(t, first.pc.rect[0]+100, moved.pc.rect[0])
	require.Equal(t, first.pc.rect[1]+10, moved.pc.rect[1])
	require.Same(t, first.shm, moved.shm)
	s.Windows[0].Rect.W = 80
	ds = draws()
	clipped := ds[len(ds)-1]
	require.GreaterOrEqual(t, clipped.pc.rect[0], int32(140))
	require.LessOrEqual(t, clipped.pc.rect[2], int32(220))
	require.Same(t, first.shm, clipped.shm)
	require.Empty(t, r.panels)
	require.Equal(t, copied, r.copied)
	// Isolate the warmed per-overlay draw path from damage bookkeeping.
	walk := sceneWalk{r: r, s: s, scale: 1, alpha: 1, bounds: bounds, draws: make([]draw, 0, 1)}
	anchor := image.Rect(140, 30, 220, 250)
	allocs := testing.AllocsPerRun(100, func() { walk.draws = walk.draws[:0]; walk.overlay(s.Overlays[0], anchor, anchor, 512) })
	require.Zero(t, allocs)
	t.Logf("attached panel cache hit: %.0f allocations", allocs)
	// A later window paints over the panel, not underneath a global pass.
	s.Windows = append(s.Windows, domain.SceneWindow{ID: 8, Rect: domain.Rect{W: 512, H: 256}})
	require.NoError(t, render(r, s, nil))
	require.Equal(t, color.RGBA{0, 0, 255, 255}, readPixels(t, r).RGBAAt(180, 60))
	s.Windows = nil
	require.Empty(t, draws(), "absent target must not draw")
	for _, win := range []domain.SceneWindow{{ID: 7, Hidden: true, Rect: domain.Rect{W: 512, H: 256}}, {ID: 7, Preview: 0.5, Rect: domain.Rect{W: 512, H: 256}}} {
		s.Windows = []domain.SceneWindow{win}
		for _, d := range draws() {
			require.Nil(t, d.shm, "hidden/preview target must not draw its panel")
		}
	}
}

func TestHelpOverlayAnchorsAndRetirement(t *testing.T) {
	r := newTestRenderer(t, 1024, 768)
	defer r.Close()
	content := &domain.HelpContent{Title: "Shortcuts", Note: "⌘ = Super", Footer: "Esc to close", Sections: []domain.HelpSection{{Title: "FOCUS", Rows: []domain.HelpRow{{Keys: "⌘ ← →", Action: "column"}}}}}
	bounds := image.Rect(0, 0, 1024, 768)
	for _, scale := range []float64{1, 2} {
		m := int32(24 * scale)
		for anchor, want := range map[domain.OverlayAnchor]func(w, h int32) (int32, int32){
			domain.AnchorTopLeft:      func(w, h int32) (int32, int32) { return m, m },
			domain.AnchorTopRight:     func(w, h int32) (int32, int32) { return 1024 - m - w, m },
			domain.AnchorTopCenter:    func(w, h int32) (int32, int32) { return (1024 - w) / 2, m },
			domain.AnchorBottomLeft:   func(w, h int32) (int32, int32) { return m, 768 - m - h },
			domain.AnchorBottomRight:  func(w, h int32) (int32, int32) { return 1024 - m - w, 768 - m - h },
			domain.AnchorBottomCenter: func(w, h int32) (int32, int32) { return (1024 - w) / 2, 768 - m - h },
			domain.AnchorCenter:       func(w, h int32) (int32, int32) { return (1024 - w) / 2, (768 - h) / 2 },
		} {
			s := domain.Scene{Scale: scale, Overlays: []domain.Overlay{{ID: 7, Seq: 1, Kind: domain.OverlayHelp, Anchor: anchor, Rect: domain.Rect{X: 24, Y: 24}, Help: content}}}
			ds := r.draws(s, nil, newDamage(&target{}, s, bounds))
			require.Len(t, ds, 1)
			d := ds[0]
			w, h := d.pc.rect[2]-d.pc.rect[0], d.pc.rect[3]-d.pc.rect[1]
			x, y := want(w, h)
			require.Equal(t, [2]int32{x, y}, [2]int32{d.pc.rect[0], d.pc.rect[1]}, "anchor %d scale %v", anchor, scale)
		}
	}
	// A sheet taller than the output is cut to it, margins included.
	var many []domain.HelpRow
	for i := range 200 {
		many = append(many, domain.HelpRow{Keys: fmt.Sprint(i), Action: "row"})
	}
	tall := &domain.HelpContent{Title: "T", Sections: []domain.HelpSection{{Title: "S", Rows: many}}}
	s := domain.Scene{Scale: 1, Seq: 1, Overlays: []domain.Overlay{{ID: 8, Seq: 1, Kind: domain.OverlayHelp, Anchor: domain.AnchorBottomRight, Rect: domain.Rect{X: 24, Y: 24}, Help: tall}}}
	ds := r.draws(s, nil, newDamage(&target{}, s, bounds))
	require.Len(t, ds, 1)
	require.LessOrEqual(t, ds[0].pc.rect[3]-ds[0].pc.rect[1], int32(768-48))
	require.GreaterOrEqual(t, ds[0].pc.rect[1], int32(24))
	// Attached or empty help draws nothing.
	s.Overlays[0].Window = 1
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, bounds)))
	s.Overlays[0].Window, s.Overlays[0].Help = 0, nil
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, bounds)))
	// Its raster is released with its last SHM key.
	s.Overlays[0].Help = tall
	require.NoError(t, render(r, s, nil))
	require.NotEmpty(t, r.helps)
	s.Seq++
	s.Overlays = nil
	require.NoError(t, render(r, s, nil))
	now := time.Unix(1000, 0)
	require.NoError(t, r.Trim(now))
	trimSettled(t, r, now.Add(idleTTL))
	require.Empty(t, r.shm)
	require.Empty(t, r.helps)
	// A sheet with no room is laid out once, keeps no raster, and is
	// tried again when its limits change.
	s.Overlays = []domain.Overlay{{ID: 9, Seq: 1, Kind: domain.OverlayHelp, Anchor: domain.AnchorBottomRight, Rect: domain.Rect{X: 490, Y: 370}, Help: tall}}
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, bounds)))
	require.Equal(t, uint64(9), r.helpMiss.key.overlay)
	require.Empty(t, r.helps)
	miss := r.helpMiss
	require.Empty(t, r.draws(s, nil, newDamage(&target{}, s, bounds)))
	require.Equal(t, miss, r.helpMiss)
	s.Overlays[0].Rect = domain.Rect{X: 24, Y: 24}
	require.Len(t, r.draws(s, nil, newDamage(&target{}, s, bounds)), 1)
}
