package core

import (
	"slices"

	"github.com/bnema/neferwl/internal/domain"
)

// sceneCache is owner-only. seq identifies the visual scene these inputs
// produced; only sc.last supplies the published scene (including its routes).
// Neither the layout scratch nor the cache's backing slices are published.
type sceneCache struct {
	seq        uint64
	key        sceneCacheKey
	placements []Placement
	windows    []sceneSDRWindow
	// layers is the shown layer list of the cached scene, in order. A hit
	// recomputes shown() live, so every input of shown() is compared.
	layers []domain.SceneLayer
}

// The scalar inputs of visualScene for an ordinary tiled output. Everything
// else visualScene reads must either be in the placement/SDR snapshots or
// ruled out by the eligibility checks below.
type sceneCacheKey struct {
	security     domain.SecurityState
	output       string
	size         Rect
	view         viewport
	physical     domain.OutputPhysical
	scale        float64
	transform    domain.BufferTransform
	off, focused bool
	background   string
	font         string
	fontGen      uint64
	border       domain.Border
	gap          int
	stashDim     float64 // peekDim multiplies this even for a tile with zero veil
	sdr          sceneSDROutput
}

type sceneSDROutput struct {
	active          bool
	tier            domain.HDRTier
	peak, intensity float64
	peakOverride    float64
	white           int
	mode            domain.SDRExpandMode
	decode          domain.SDRDecode
}

func (o sceneSDROutput) canExpand() bool {
	return o.active && o.tier != domain.HDRUnavailable && o.mode != domain.SDRExpandOff
}

// Snapshot the rule overrides by value, not by pointer identity. An unset
// override differs from a pointer to zero.
type sceneSDROption[T comparable] struct {
	value T
	set   bool
}

func sceneSDROverride[T comparable](v *T) sceneSDROption[T] {
	if v == nil {
		return sceneSDROption[T]{}
	}
	return sceneSDROption[T]{value: *v, set: true}
}

type sceneSDRWindow struct {
	mode            sceneSDROption[domain.SDRExpandRule]
	intensity, peak sceneSDROption[float64]
	decode          sceneSDROption[domain.SDRDecode]
	managed, game   bool
}

func (c *Core) sceneSDRWindow(id WindowID) sceneSDRWindow {
	r := c.windows.records[id]
	if r == nil {
		return sceneSDRWindow{}
	}
	e := &r.expansionRule
	return sceneSDRWindow{
		mode: sceneSDROverride(e.sdrExpand), intensity: sceneSDROverride(e.sdrExpandIntensity),
		peak: sceneSDROverride(e.sdrExpandPeak), decode: sceneSDROverride(e.sdrDecode),
		managed: r.client.ColorDescription, game: r.client.ContentType == domain.ContentGame,
	}
}

// reuseVisualScene is only called after configureScene on a non-flipping
// output. The rest of the publish, including route sync, still runs on hits.
func (c *Core) reuseVisualScene(i int, sc, only *screen, capture *capView) domain.Scene {
	if !c.staticSceneOutput(sc, capture) {
		return c.visualScene(i, sc, only, capture)
	}
	key := c.sceneKey(i, sc)
	cache := &sc.sceneCache
	// A published decoration changes last.Seq, so its removal rebuilds
	// instead of hitting the old undecorated key. Also let the idle capture
	// path clear capMarks if an aborted build left a mark in scratch.
	if len(sc.capMarks) == 0 && cache.seq != 0 && cache.seq == sc.last.Seq && cache.key == key &&
		slices.Equal(cache.placements, sc.shown) && sameShownLayers(sc, cache.layers) && c.sameSceneSDR(sc, key.sdr) {
		scene := sc.last
		// Routes are not visual. As on a rebuild, syncRoutes stamps the
		// current generation, which may have been reset on replug.
		scene.Routes = 0
		return scene
	}

	scene := c.visualScene(i, sc, only, capture)
	for _, p := range sc.shown {
		if p.Floating || p.Fullscreen || p.Leaving || p.Peek || p.Card ||
			p.Veil != 0 || p.Preview != 0 || p.Fade != 0 || p.Dim != 0 || p.Zoom != 0 {
			return scene
		}
	}
	// A miss can be followed by a failed or restarted publish. A new Seq
	// cannot hit until dispatch installs it in sc.last. If visualScene kept
	// the old Seq, SameAs already proved these inputs draw the published
	// visual, so the snapshot is safe even if dispatch never runs.
	cache.seq, cache.key = scene.Seq, key
	cache.placements = append(cache.placements[:0], sc.shown...)
	cache.layers = append(cache.layers[:0], scene.Layers...)
	cache.windows = cache.windows[:0]
	if key.sdr.canExpand() {
		cache.windows = slices.Grow(cache.windows, len(sc.shown))
		for _, p := range sc.shown {
			cache.windows = append(cache.windows, c.sceneSDRWindow(p.ID))
		}
	}
	return scene
}

func (c *Core) staticSceneOutput(sc *screen, capture *capView) bool {
	// Any of these can add visuals independently of the placement slice.
	// Without a covering fullscreen, shown() keeps every placed layer, so
	// neither exclusive keyboard nor capture exclusion changes the layers.
	if sc.name() == "" || c.security.Protected || capture != nil || !c.capt.idle() ||
		len(c.popupOrder) != 0 || len(c.unmanagedOrder) != 0 || c.drag != nil || c.dataDrag != nil ||
		c.hint.phase != hintIdle || c.help.shown || c.osd.shown ||
		c.flashing(sc) || hasFullscreen(sc) ||
		sc.positionHint.live || sc.positionHint.sample != (domain.PositionHint{}) ||
		sc.mon.previewing() || sc.mon.switchView.Busy() || sc.springing() {
		return false
	}
	w := sc.mon.Current()
	if w.SlidesBusy() {
		return false
	}
	// Tab labels can change without changing layout, even in a one-tab column.
	for i := range w.Columns {
		if w.Columns[i].Tabbed {
			return false
		}
	}
	return true
}

func (c *Core) sceneKey(i int, sc *screen) sceneCacheKey {
	caps, _ := c.outputHDRCaps(sc.name())
	o, configured := c.outputConfig(sc.name())
	if !configured {
		o.SDRExpandIntensity = domain.DefaultSDRExpandIntensity
	}
	return sceneCacheKey{
		security: c.security, output: sc.name(), size: sc.mon.Output(), view: sc.mon.viewport(),
		physical: domain.OutputPhysical{Width: sc.info.Width, Height: sc.info.Height, MMWidth: sc.info.PhysicalW, MMHeight: sc.info.PhysicalH},
		scale:    sc.scale, transform: sc.transform, off: c.sceneOff(sc), focused: i == c.focusScreen,
		background: c.cfg.Background.Color, font: c.cfg.Font, fontGen: c.cfg.FontGen,
		border: domain.Border{Radius: c.cfg.Border.Radius, Width: c.cfg.Border.Width, Active: c.cfg.Border.Active, Inactive: c.cfg.Border.Inactive},
		gap:    sc.mon.Current().Gap(), stashDim: c.cfg.Stash.Dim,
		sdr: sceneSDROutput{active: caps.Active, tier: caps.Caps.Tier, peak: caps.Caps.PeakNits,
			intensity: o.SDRExpandIntensity, peakOverride: o.SDRExpandPeak, white: o.SDRBrightness, mode: o.SDRExpand, decode: o.SDRDecode},
	}
}

func (c *Core) sameSceneSDR(sc *screen, o sceneSDROutput) bool {
	// These output gates force identity regardless of every window's inputs.
	if !o.canExpand() {
		return true
	}
	for i, p := range sc.shown {
		if sc.sceneCache.windows[i] != c.sceneSDRWindow(p.ID) {
			return false
		}
	}
	return true
}

// sameShownLayers reports whether shownLayers(sc) would equal want, without
// allocating. Layer pixels are routed as content; only these values and the
// usable area (in the key's viewport) reach the scene.
func sameShownLayers(sc *screen, want []domain.SceneLayer) bool {
	n := 0
	for _, l := range sc.placed {
		if !shown(sc, l) {
			continue
		}
		if n == len(want) || want[n] != l {
			return false
		}
		n++
	}
	return n == len(want)
}
