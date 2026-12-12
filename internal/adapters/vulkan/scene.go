package vulkan

import (
	"image"
	"math"
	"strconv"

	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/overlaydraw"
	"github.com/bnema/neferwl/internal/domain"
)

// sceneWalk turns one scene into quads in paint order, copying new wl_shm
// content into GPU buffers on the way. It lives for one frame.
type sceneWalk struct {
	r                    *Renderer
	s                    domain.Scene
	contents             map[domain.WindowID]domain.SurfaceContent
	dmg                  *damageRegion
	bg, active, inactive [3]uint8
	// scale maps the scene's logical pixels to scene-physical ones.
	scale float64
	// zoom shrinks the surfaces of the window being placed: an overview
	// preview (domain.SceneWindow.Preview); 1 otherwise.
	zoom float64
	// expand applies only while placing an HDR window's surface tree.
	expand      [4]float32
	expandCurve domain.SDRExpansionCurve
	// alpha is the opacity of the window being drawn, 1 - its Fade
	// (domain.SceneWindow.Fade): its fills, lines and surfaces are scaled by
	// it (premultiplied); 1 otherwise.
	alpha float32
	// rounded marks the window being drawn as rounded: it suppresses
	// opaque-child culling (opaqueChildren), as the corners must show what
	// is below.
	rounded bool
	// square is the corner mask of rounded draws (roundedDraw): the
	// corners drawn square, e.g. a visible tab's top under its bar.
	square uint32
	// gen is the frame's font generation (damageRegion.fontGen).
	gen    uint64
	bounds image.Rectangle
	// tileBounds is bounds cut to Scene.TileArea: where tiles and their
	// lines draw.
	tileBounds image.Rectangle
	draws      []draw
	rings      map[domain.WindowID]bool
	sepHeads   map[domain.WindowID]int
}

// draws walks the scene into quads in paint order.
func (r *Renderer) draws(s domain.Scene, contents map[domain.WindowID]domain.SurfaceContent, dmg *damageRegion) []draw {
	clear(r.scratchDraws[:cap(r.scratchDraws)]) // release references beyond len, left by partial frames or longer scenes
	// The walk stays in scene-physical space (the target's size, swapped for
	// a rotated output); orient maps the draws to the target afterwards.
	sw, sh := r.sceneSize(s.Transform)
	w := &sceneWalk{r: r, s: s, contents: contents, dmg: dmg, scale: s.Scale, zoom: 1, alpha: 1, gen: dmg.fontGen, bounds: image.Rect(0, 0, sw, sh), draws: r.scratchDraws[:0]}
	w.bg, w.active, w.inactive = parseColor(s.Background), parseColor(s.Border.Active), parseColor(s.Border.Inactive)
	r.scratchCovers = r.scratchCovers[:0]
	if w.scale <= 0 {
		w.scale = 1
	}
	w.layers(false)
	outputBounds := w.bounds
	if s.WorkspaceClip != (domain.Rect{}) {
		c := s.WorkspaceClip
		w.bounds = w.bounds.Intersect(w.physRect(c.X, c.Y, c.W, c.H))
	}
	w.tileBounds = w.bounds
	if a, ok := s.TileArea(); ok {
		w.tileBounds = w.bounds.Intersect(w.physRect(a.X, a.Y, a.W, a.H))
	}
	w.windows()
	w.popups(false)
	w.dropPreview()
	w.bounds = outputBounds
	w.layers(true)
	w.popups(true)
	w.focusFlash()
	w.captureIndicators()
	w.positionHint()
	w.overlays()
	r.scratchDraws = w.draws
	return w.draws
}

// focusFlash draws an inner border in logical coordinates, above the scene
// but below capture indicators. Restore alpha so later overlays stay opaque.
func (w *sceneWalk) focusFlash() {
	f := w.s.Flash
	if f == nil || f.Alpha <= 0 || f.Rect.W <= 0 || f.Rect.H <= 0 {
		return
	}
	alpha := w.alpha
	w.alpha = float32(f.Alpha)
	// A visible tab flashes with its bar, like its ring.
	r, _ := tabRing(w.s.TabBars, 0, f.Rect)
	b := min(f.Width, r.W/2, r.H/2)
	if f.Radius > 0 && b > 0 {
		w.roundedInnerBorder(r, b, f.Radius, parseColor(f.Color))
	} else {
		w.innerBorder(r, b, parseColor(f.Color))
	}
	w.alpha = alpha
}

// roundedInnerBorder draws the flash as one rounded ring: the target rect with
// radius, minus a hole inset by b with radius max(radius-b, 0).
func (w *sceneWalk) roundedInnerBorder(t domain.Rect, b, radius int, col [3]uint8) {
	outer := w.physRect(t.X, t.Y, t.W, t.H)
	r := float32(math.Round(float64(radius) * w.scale))
	dr := w.fillRounded(outer, col, r)
	if dr == nil {
		return
	}
	dr.pc.misc[1] |= flagRing
	hole := w.physRect(t.X+b, t.Y+b, t.W-2*b, t.H-2*b)
	bPhys := min(hole.Min.X-outer.Min.X, hole.Min.Y-outer.Min.Y, outer.Max.X-hole.Max.X, outer.Max.Y-hole.Max.Y)
	dr.roundInner = roundRect(hole)
	dr.radii[1] = math.Float32bits(max(r-float32(max(bPhys, 0)), 0))
}

// innerBorder draws four non-overlapping strips, or fills a thin target.
func (w *sceneWalk) innerBorder(t domain.Rect, b int, col [3]uint8) {
	if b <= 0 {
		w.fill(w.physRect(t.X, t.Y, t.W, t.H), col)
		return
	}
	w.fill(w.physRect(t.X, t.Y, t.W, b), col)
	w.fill(w.physRect(t.X, t.Y+t.H-b, t.W, b), col)
	w.fill(w.physRect(t.X, t.Y+b, b, t.H-2*b), col)
	w.fill(w.physRect(t.X+t.W-b, t.Y+b, b, t.H-2*b), col)
}

// captureIndicators draws the compositor's capture indicator over everything
// (domain.CaptureIndicator). The border is four fills on the inside edge of the
// target, so it stays visible on a monitor edge; the pill is a small rounded
// square. Sizes are logical like the rest of the scene and scale with it. A
// scene without indicators draws nothing: captures are rendered from scenes
// that never carry them.
func (w *sceneWalk) captureIndicators() {
	if len(w.s.CaptureIndicators) == 0 {
		return
	}
	col := parseColor(domain.CaptureBorderColor)
	for _, m := range w.s.CaptureIndicators {
		t := m.Rect
		if t.W <= 0 || t.H <= 0 {
			continue
		}
		if m.Pill {
			w.pill(w.physRect(t.X, t.Y, t.W, t.H), col)
			continue
		}
		w.innerBorder(t, domain.CaptureBorderOf(t.W, t.H), col)
	}
}

// dropOutline is the drop zone and thumbnail outline, logical px.
const dropOutline = 2

// dropPreview draws where a dragged tile would land (domain.Scene.DropPreview)
// over the workspace's windows, in the active border color: the zone filled
// at its Fill alpha with an opaque outline, the action's label, then the
// dragged window's thumbnail (its Proxy window) with its outline.
func (w *sceneWalk) dropPreview() {
	p := w.s.DropPreview
	if p == nil {
		return
	}
	// No zone (no target): the thumbnail alone.
	if p.Rect.W > 0 && p.Rect.H > 0 {
		alpha := w.alpha
		w.alpha = float32(max(0, min(p.Fill, 1)))
		radius := float32(math.Round(float64(p.Radius) * w.scale))
		zone := w.physRect(p.Rect.X, p.Rect.Y, p.Rect.W, p.Rect.H)
		w.fillRounded(zone, w.active, radius)
		w.alpha = alpha
		w.dropRing(p.Rect, p.Radius)
		w.dropLabel(p, zone)
	}
	if p.Thumb == 0 {
		return
	}
	// The Proxy entry, else the normal one drawn again at ThumbRect.
	found := -1
	for i, win := range w.s.Windows {
		if win.ID != p.Thumb || !drawsAsWindow(win) {
			continue
		}
		if win.Proxy {
			found = i
			break
		}
		if found < 0 && win.Preview == 0 {
			found = i
		}
	}
	if found < 0 {
		return
	}
	win := w.s.Windows[found]
	if !win.Proxy {
		// A clean proxy of it: no border inset, ring, lines, fade,
		// veil or overlays; its SDR expansion stays.
		win = domain.SceneWindow{ID: win.ID, Proxy: true, Rect: p.ThumbRect, Zoom: p.ThumbZoom, SDRExpansion: win.SDRExpansion}
	}
	win.Radius = thumbRadius(w.s.Border.Radius, win.Zoom)
	w.window(win)
	w.dropRing(win.Rect, win.Radius)
}

// thumbRadius is the thumbnail's corner radius, logical px: the window
// radius at the thumbnail's zoom, at least dropThumbMinRadius; square
// when windows are.
func thumbRadius(radius int, zoom float64) int {
	if radius <= 0 {
		return 0
	}
	return max(int(math.Round(float64(radius)*zoom)), dropThumbMinRadius)
}

// dropRing outlines r (logical) dropOutline px wide, opaque, rounded with
// radius.
func (w *sceneWalk) dropRing(r domain.Rect, radius int) {
	b := min(dropOutline, r.W/2, r.H/2)
	if b <= 0 {
		return
	}
	if radius > 0 {
		w.roundedInnerBorder(r, b, radius, w.active)
	} else {
		w.innerBorder(r, b, w.active)
	}
}

// dropLabelOverlay is the renderer's own shm overlay ID of the drop label:
// core's overlay IDs stay below 1<<62 + n, so it never collides.
const dropLabelOverlay uint64 = 1 << 63

// The label pill, logical px: dropLabelPadX/Y pad the text, and
// dropLabelMargin is the least room it leaves on each side of the zone,
// and its distance from an edge band it does not fit in.
// dropThumbMinRadius is the least thumbnail corner radius.
const (
	dropLabelPadX      = 8
	dropLabelPadY      = 4
	dropLabelMargin    = 8
	dropLabelMinRadius = 4
	dropThumbMinRadius = 3
)

// dropLabel draws the action's label pill: a rounded fill in Border.Active
// with the text over it, centred in zone (physical) when it fits with
// dropLabelMargin to spare; for an edge band it does not fit in, inside
// the output, dropLabelMargin beyond the band's inner side and centred
// along it. The text raster is cached by label and style (overlaydraw),
// its GPU copy by the label's hash as its Seq.
func (w *sceneWalk) dropLabel(p *domain.DropPreview, zone image.Rectangle) {
	r := w.r
	if p.Label == "" || p.LabelPx <= 0 || r.lost {
		return
	}
	bg, fg := overlaydraw.Colors(w.s.Border.Active, "", "")
	style := overlaydraw.Style{FontPx: p.LabelPx, Background: bg, Foreground: fg,
		PadX: dropLabelPadX * w.scale, PadY: dropLabelPadY * w.scale, TextOnly: true}
	pix, lw, lh := r.overlayRaster.Label(p.Label, 0, w.scale, style)
	if lw <= 0 || lh <= 0 {
		return
	}
	x, y, ok := dropLabelAt(p.Edge, zone, lw, lh, w.phys(dropLabelMargin))
	if !ok {
		return
	}
	rect := image.Rect(x, y, x+lw, y+lh)
	radius := float32(max(min(float64(lh)/2, float64(w.s.Border.Radius)*w.scale), dropLabelMinRadius*w.scale))
	w.fillRounded(rect, w.active, min(radius, float32(lh)/2))
	clip := rect.Intersect(w.bounds)
	if clip.Empty() {
		return
	}
	key := shmKey{overlay: dropLabelOverlay, scale: w.scale, style: style}
	st := shmState{w: lw, h: lh, seq: labelSeq(p.Label), windowSeq: w.gen}
	c := r.shmCached(key, st)
	if c == nil {
		var err error
		if c, err = r.shmCopyFor(key, st, pix, nil, 0, lw*4, nil); err != nil {
			_ = r.noteLoss(err)
			return
		}
	}
	dr := r.contentDraw(clip, rect, lw, lh, [4]float32{}, 0, modeBuffer, false)
	dr.pc.color[3] = w.alpha
	dr.shm = c
	dr.pc.buf = [4]uint32{0, uint32(lw), uint32(lh), 0}
	w.draws = append(w.draws, dr)
}

// dropLabelAt is the top-left of an lw×lh pill (physical) for zone: centred
// inside it with margin m to spare, else, for an edge band, m beyond its
// inner side and centred along it. ok is false when it has no place.
func dropLabelAt(edge domain.DropSide, zone image.Rectangle, lw, lh, m int) (x, y int, ok bool) {
	cx, cy := zone.Min.X+(zone.Dx()-lw)/2, zone.Min.Y+(zone.Dy()-lh)/2
	if lw <= zone.Dx()-2*m && lh <= zone.Dy()-2*m {
		return cx, cy, true
	}
	switch edge {
	case domain.DropSideTop:
		return cx, zone.Max.Y + m, true
	case domain.DropSideBottom:
		return cx, zone.Min.Y - m - lh, true
	case domain.DropSideLeft:
		return zone.Max.X + m, cy, true
	case domain.DropSideRight:
		return zone.Min.X - m - lw, cy, true
	}
	return 0, 0, false
}

// labelSeq versions the drop label's GPU copy by its text (FNV-1a, never
// zero), without allocating.
func labelSeq(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * 1099511628211
	}
	return h | 1
}

// pill fills a rounded square (physical pixels) with three rects: a full
// middle and two bands narrowed by the corner radius.
func (w *sceneWalk) pill(r image.Rectangle, c [3]uint8) {
	rad := min(w.phys(domain.CapturePillRadius), r.Dx()/2, r.Dy()/2)
	if rad <= 0 {
		w.fill(r, c)
		return
	}
	cut := (rad + 1) / 2
	w.fill(image.Rect(r.Min.X+cut, r.Min.Y, r.Max.X-cut, r.Min.Y+rad), c)
	w.fill(image.Rect(r.Min.X, r.Min.Y+rad, r.Max.X, r.Max.Y-rad), c)
	w.fill(image.Rect(r.Min.X+cut, r.Max.Y-rad, r.Max.X-cut, r.Max.Y), c)
}

func (w *sceneWalk) phys(v int) int { return int(math.Round(float64(v) * w.scale)) }

func (w *sceneWalk) physRect(x, y, width, height int) image.Rectangle {
	return image.Rect(w.phys(x), w.phys(y), w.phys(x+width), w.phys(y+height))
}

// physRectF is physRect for fractional logical coordinates (zoomed surfaces).
func (w *sceneWalk) physRectF(x, y, width, height float64) image.Rectangle {
	p := func(v float64) int { return int(math.Round(v * w.scale)) }
	return image.Rect(p(x), p(y), p(x+width), p(y+height))
}

// fill draws a solid rect (physical pixels), at the walk's alpha.
func (w *sceneWalk) fill(rect image.Rectangle, c [3]uint8) {
	rect = rect.Intersect(w.bounds)
	if rect.Empty() {
		return
	}
	dr := w.r.fillDraw(rect, c)
	if w.alpha < 1 {
		w.r.fadeSolid(&dr, w.alpha)
	}
	w.draws = append(w.draws, dr)
}

// fillRounded is fill with rounded corners of radius (physical pixels). It
// returns the new draw, or nil when fill emitted nothing or radius <= 0 (the
// plain fill is kept). The pointer is valid only until the next append.
func (w *sceneWalk) fillRounded(r image.Rectangle, c [3]uint8, radius float32) *draw {
	n := len(w.draws)
	w.fill(r, c)
	if len(w.draws) == n || radius <= 0 {
		return nil
	}
	dr := &w.draws[n]
	roundedDraw(dr, r, radius, w.square)
	return dr
}

// dim paints a translucent black quad over rect (physical), clipped to the
// output, at alpha scaled by the walk's alpha. Damage clipping later limits
// it to the region being repainted, just like other fills.
func (w *sceneWalk) dim(rect image.Rectangle, alpha float64) {
	if rect = rect.Intersect(w.bounds); !rect.Empty() {
		w.draws = append(w.draws, w.r.dimDraw(rect, alpha*float64(w.alpha)))
	}
}

// layers draws the layer surfaces below the windows, or above them.
// The scene holds only the shown ones: core hides them under a fullscreen
// window.
func (w *sceneWalk) layers(afterWindows bool) {
	for _, layer := range w.s.Layers {
		if (layer.Layer >= domain.LayerTop) != afterWindows || layer.Rect.W <= 0 || layer.Rect.H <= 0 {
			continue
		}
		content := w.contents[layer.ID]
		w.dmg.window(layer.ID, content, w.physRect(layer.Rect.X, layer.Rect.Y, layer.Rect.W, layer.Rect.H))
		w.place(layer.ID, &content, layer.Rect.X, layer.Rect.Y, layer.Rect.W, layer.Rect.H)
	}
}

// drawsAsWindow reports whether windows() paints win as a window (not
// hidden, a popup or empty).
func drawsAsWindow(win domain.SceneWindow) bool {
	return !win.Hidden && !win.Popup && win.Rect.W > 0 && win.Rect.H > 0
}

// opensFloats reports whether win, once reached, closes the tiles: the tile
// lines and the dim veil are painted under it (an overview preview of a
// float is not one).
func opensFloats(win domain.SceneWindow) bool {
	return !win.Below && win.Floating && win.Preview == 0
}

// floatsStart is the index of the first window that opens the floats in s,
// or -1 when none does: where windows() splits its paint order.
func floatsStart(s domain.Scene) int {
	for i, win := range s.Windows {
		if drawsAsWindow(win) && opensFloats(win) {
			return i
		}
	}
	return -1
}

// windows draws ordered placements with borders. Tile lines go after
// the column group, before the first float above it; an overview preview
// of a float is not one. The veil goes under that float, or under every
// window with DimBehind.
func (w *sceneWalk) windows() {
	if w.s.DimBehind && w.s.Dim > 0 {
		w.dim(w.bounds, w.s.Dim)
	}
	tileLines := false
	for _, win := range w.s.Windows {
		if !drawsAsWindow(win) || win.Proxy {
			// A Proxy is the drag thumbnail: dropPreview draws it.
			continue
		}
		if opensFloats(win) && !tileLines {
			w.tileSeparators()
			tileLines = true
			if w.s.Dim > 0 && !w.s.DimBehind {
				w.dim(w.bounds, w.s.Dim)
			}
		}
		if win.Fade >= 1 {
			// Faded out: it still opens the floats (its lines and veil are
			// painted under where it would be), but draws nothing.
			continue
		}
		w.window(win)
	}
	if !tileLines {
		w.tileSeparators()
	}
}

// window draws win (not faded out) with its border, content, overlays and
// veil.
func (w *sceneWalk) window(win domain.SceneWindow) {
	w.alpha = 1 - float32(max(0, win.Fade))
	windowBounds := w.bounds
	if win.Tile() {
		// A tile never draws over a panel (Scene.TileArea).
		w.bounds = w.tileBounds
	}
	// Content sits inside the border; core sized the client to match.
	b, inset := 0, domain.Sides(0)
	if !win.Fullscreen && !win.Proxy {
		b, inset = w.s.Border.Width, win.Inset
	}
	c := win.Rect.Inset(inset, b)
	body := w.physRect(c.X, c.Y, c.W, c.H)
	content := w.contents[win.ID]
	// Damage counts only what is drawn: never the panel under a tile.
	outer := w.physRect(win.Rect.X, win.Rect.Y, win.Rect.W, win.Rect.H)
	w.dmg.window(win.ID, content, outer.Intersect(w.bounds))
	w.rounded = win.Radius > 0
	// A visible tab: its ring encloses its bar, its top corners sit
	// under it, square.
	u, tab := tabRing(w.s.TabBars, win.ID, win.Rect)
	tab = tab && !win.Proxy
	w.square = 0
	if tab {
		w.square = cornersTop
	}
	var radius, innerRadius float32
	if win.Radius > 0 {
		radius = float32(math.Round(float64(win.Radius) * w.scale))
		// The border's physical width, from the rects actually drawn.
		// A visible tab has no top border (its bar is there): its other
		// sides give the width.
		bPhys := min(body.Min.X-outer.Min.X, outer.Max.X-body.Max.X, outer.Max.Y-body.Max.Y)
		if !tab {
			bPhys = min(bPhys, body.Min.Y-outer.Min.Y)
		}
		innerRadius = max(radius-float32(max(bPhys, 0)), 0)
		if col := w.ringColor(win.ID); col != "" && b > 0 {
			// A visible tab's ring encloses its bar: one rect, four
			// rounded corners; the hole runs up to the bar's inner top.
			ring, hole := outer, body
			if tab {
				ring = w.physRect(u.X, u.Y, u.W, u.H)
				hole.Min.Y = w.phys(u.Y + min(b, u.H/2))
			}
			w.square = 0
			dr := w.fillRounded(ring, parseColor(col), radius)
			if tab {
				w.square = cornersTop
			}
			if dr != nil {
				dr.pc.misc[1] |= flagRing
				// Opaque, the ring runs 1px under the body so no seam
				// shows; faded, that overlap would double up: the hole
				// is the body.
				holeRadius := max(innerRadius-1, 0)
				if w.alpha < 1 {
					holeRadius = innerRadius
				} else {
					hole = hole.Inset(1)
				}
				dr.roundInner = roundRect(hole)
				dr.radii[1] = math.Float32bits(holeRadius)
			}
		}
	}
	start := len(w.draws)
	// Until its first buffer, a window shows the background: no flash.
	w.fill(body, w.bg)
	filled := len(w.draws) > start
	if !content.Empty() {
		// An animating frame zooms its content (Zoom); a card draws
		// at its Preview.
		if win.Zoom > 0 {
			w.zoom = win.Zoom
		} else if win.Preview > 0 {
			w.zoom = win.Preview
		}
		if w.r.hdrNits > 0 && win.SDRExpansion.Active() {
			w.expand = win.SDRExpansion.Params()
			w.expandCurve = win.SDRExpansion
		}
		w.place(win.ID, &content, c.X, c.Y, c.W, c.H)
		if win.Radius == 0 && w.alpha == 1 && filled {
			fill := w.draws[start].pc.rect
			for _, dr := range w.draws[start+1:] {
				r := dr.pc.rect
				if dr.pc.misc[0] != modeSolid && dr.pc.misc[1]&flagOpaque != 0 && dr.pc.color[3] == 1 &&
					r[0] <= fill[0] && r[1] <= fill[1] && r[2] >= fill[2] && r[3] >= fill[3] {
					// Only an emitted covering draw can hide the body:
					// failed imports must leave its background visible.
					copy(w.draws[start:], w.draws[start+1:])
					w.draws = w.draws[:len(w.draws)-1]
					break
				}
			}
		}
		w.expand = [4]float32{}
		w.expandCurve = domain.SDRExpansionCurve{}
		w.zoom = 1
	}
	if win.Radius > 0 {
		for j := start; j < len(w.draws); j++ {
			roundedDraw(&w.draws[j], body, innerRadius, w.square)
		}
	} else if tab {
		w.tabSeparators(win.ID, win.Rect, u)
	} else if !win.Proxy {
		w.separators(win.ID)
	}
	// Above this client's entire surface tree and border, below later
	// windows and the separate popup pass. Overview cards and windows
	// zooming in or out omit panels; rounded windows round them too.
	if win.Preview == 0 && win.Zoom == 0 && !win.Proxy {
		outputWidth, _ := w.r.sceneSize(w.s.Transform)
		for _, o := range w.s.Overlays {
			if o.Window == win.ID {
				start := len(w.draws)
				w.overlay(o, body, outer.Intersect(w.bounds), outputWidth)
				if win.Radius > 0 {
					for j := start; j < len(w.draws); j++ {
						roundedDraw(&w.draws[j], body, innerRadius, w.square)
					}
				}
			}
		}
	}
	dimStart := len(w.draws)
	if win.Dim > 0 {
		// A stashed window peeking in: dimmed with its border.
		w.dim(outer, win.Dim)
	}
	if win.Radius > 0 {
		for j := dimStart; j < len(w.draws); j++ {
			roundedDraw(&w.draws[j], outer, radius, w.square)
		}
	}
	w.rounded, w.square = false, 0
	w.alpha, w.bounds = 1, windowBounds
}

// tileSeparators draws the tile lines, cut like the tiles at the panels.
func (w *sceneWalk) tileSeparators() {
	b := w.bounds
	w.bounds = w.tileBounds
	w.separators(0)
	w.tabBars()
	if o := w.s.Outline; o != nil {
		w.roundedInnerBorder(o.Rect, o.Width, o.Radius, w.active)
	}
	w.bounds = b
}

const (
	minIndexedWindows    = 64
	minIndexedSeparators = 256
)

// ringColor is the border color of the window id's lines: the inactive one,
// or the active one when any of its lines is active; "" without lines.
func (w *sceneWalk) ringColor(id domain.WindowID) string {
	// Small scenes are cheaper to scan. Build the index only if a large
	// scene actually asks for a ring color, and only once per walk.
	if len(w.s.Windows) >= minIndexedWindows && len(w.s.Separators) >= minIndexedSeparators {
		if w.rings == nil {
			w.indexRings()
		}
		if active, ok := w.rings[id]; ok {
			if active {
				return w.s.Border.Active
			}
			return w.s.Border.Inactive
		}
		return ""
	}
	col := ""
	for _, sep := range w.s.Separators {
		if sep.Window != id {
			continue
		}
		if sep.Active {
			return w.s.Border.Active
		}
		col = w.s.Border.Inactive
	}
	return col
}

// indexRings records presence and whether any line is active, regardless of
// separator order. Colors themselves come from the current scene.
func (w *sceneWalk) indexRings() {
	rings := w.r.scratchRings
	if rings == nil {
		rings = make(map[domain.WindowID]bool, len(w.s.Windows))
	} else {
		clear(rings)
	}
	for _, sep := range w.s.Separators {
		rings[sep.Window] = sep.Active || rings[sep.Window]
	}
	w.r.scratchRings, w.rings = rings, rings
}

// separators draws a window's border lines in scene order.
func (w *sceneWalk) separators(id domain.WindowID) {
	// Shared tile lines alone do not justify building an index (e.g. rounded scenes).
	if w.sepHeads == nil && id != 0 && len(w.s.Windows) >= minIndexedWindows && len(w.s.Separators) >= minIndexedSeparators {
		w.indexSeparators()
	}
	if w.sepHeads != nil {
		for i := w.sepHeads[id]; i != 0; i = w.r.scratchSepNext[i-1] {
			w.separator(w.s.Separators[i-1])
		}
		return
	}
	for _, sep := range w.s.Separators {
		if sep.Window == id {
			w.separator(sep)
		}
	}
}

// Prepend in reverse to preserve the input order for each window, including
// Window 0. Links are one-based so zero means the end of a chain.
func (w *sceneWalk) indexSeparators() {
	heads := w.r.scratchSepHeads
	if heads == nil {
		heads = make(map[domain.WindowID]int, len(w.s.Windows))
	} else {
		clear(heads)
	}
	n := len(w.s.Separators)
	next := w.r.scratchSepNext
	if cap(next) < n {
		next = make([]int, n)
	} else {
		next = next[:n]
	}
	for i := n - 1; i >= 0; i-- {
		id := w.s.Separators[i].Window
		next[i] = heads[id]
		heads[id] = i + 1
	}
	w.r.scratchSepHeads, w.r.scratchSepNext = heads, next
	w.sepHeads = heads
}

func (w *sceneWalk) separator(sep domain.Separator) {
	col, color := w.s.Border.Inactive, w.inactive
	if sep.Active {
		col, color = w.s.Border.Active, w.active
	}
	if col != "" {
		w.fill(w.physRect(sep.Rect.X, sep.Rect.Y, sep.Rect.W, sep.Rect.H), color)
	}
}

// popups draws only what the client drew, shadows clipped. Window popups
// stay with the windows; a layer's go over every layer.
func (w *sceneWalk) popups(overLayers bool) {
	for _, win := range w.s.Windows {
		if win.Popup && win.OverLayers == overLayers && !win.Hidden && win.Rect.W > 0 && win.Rect.H > 0 {
			content := w.contents[win.ID]
			w.dmg.window(win.ID, content, w.physRect(win.Rect.X, win.Rect.Y, win.Rect.W, win.Rect.H))
			w.place(win.ID, &content, win.Rect.X, win.Rect.Y, win.Rect.W, win.Rect.H)
		}
	}
}

// place draws a surface tree with its window geometry at (x, y) logical,
// clipped to width×height logical: client shadows fall outside. Every
// surface of the tree is keyed by its stable surface identity.
func (w *sceneWalk) place(id domain.WindowID, content *domain.SurfaceContent, x, y, width, height int) {
	clip := image.Rect(x, y, x+width, y+height)
	// Offsets inside the tree shrink with a zoomed (preview) window.
	z := w.zoom
	ox, oy := float64(x)-float64(content.Geometry.X)*z, float64(y)-float64(content.Geometry.Y)*z
	at := func(ch *domain.Subsurface) (float64, float64) { return ox + float64(ch.X)*z, oy + float64(ch.Y)*z }
	covers := w.opaqueChildren(content, ox, oy, clip)
	for i := range content.Children {
		if ch := &content.Children[i]; ch.Below {
			cx, cy := at(ch)
			w.surface(&ch.SurfaceContent, cx, cy, clip, shmKey{win: id, surface: ch.Surface}, ch.Version, content.Seq, covers, false)
		}
	}
	w.surface(content, ox, oy, clip, shmKey{win: id, surface: content.Surface}, content.Version, content.Seq, covers, true)
	for i := range content.Children {
		if ch := &content.Children[i]; !ch.Below {
			cx, cy := at(ch)
			w.surface(&ch.SurfaceContent, cx, cy, clip, shmKey{win: id, surface: ch.Surface}, ch.Version, content.Seq, nil, false)
		}
	}
}

// opaqueChildren gives the physical rects shown opaque by the subsurfaces
// above the root (e.g. a game's GPU surface over its window's shm buffer):
// they hide the surfaces below them. A child that is not wholly opaque but
// has an opaque region (Firefox's page, whose region stops a pixel short of
// its edges) hides the surfaces below only inside that rect. A child whose
// buffer will not draw is left out, so the surface below it still shows: a
// dmabuf that fails to import (opaqueChildren pre-imports it) or an
// unreadable shm buffer.
func (w *sceneWalk) opaqueChildren(content *domain.SurfaceContent, ox, oy float64, clip image.Rectangle) []image.Rectangle {
	if w.rounded {
		return nil
	}
	covers := w.r.scratchCovers[:0]
	for i := range content.Children {
		ch := &content.Children[i]
		if ch.Below || !ch.Opaque && ch.OpaqueRect.W <= 0 {
			continue
		}
		full, dst, ok := w.surfaceRects(&ch.SurfaceContent, ox+float64(ch.X)*w.zoom, oy+float64(ch.Y)*w.zoom, clip)
		if !ok || !w.drawable(&ch.SurfaceContent) {
			continue
		}
		if !ch.Opaque {
			if dst = opaqueCover(&ch.SurfaceContent, full, dst); dst.Empty() {
				continue
			}
		}
		covers = append(covers, dst)
	}
	w.r.scratchCovers = covers
	return covers
}

// opaqueCover is the part of dst (physical, what the surface shows of full)
// that its OpaqueRect maps to. Edges round inward, so every pixel of it is
// inside the region; an edge on the surface's own edge stays on dst's.
func opaqueCover(c *domain.SurfaceContent, full, dst image.Rectangle) image.Rectangle {
	lw, lh := c.LogicalW, c.LogicalH
	if lw <= 0 || lh <= 0 {
		lw, lh = c.Width, c.Height
	}
	o := c.OpaqueRect
	if lw <= 0 || lh <= 0 || o.W <= 0 || o.H <= 0 {
		return image.Rectangle{}
	}
	// ceil and floor of full.Min + v*size/n, v >= 0.
	lo := func(min, v, size, n int) int { return min + (v*size+n-1)/n }
	hi := func(min, v, size, n int) int { return min + v*size/n }
	r := image.Rect(lo(full.Min.X, max(o.X, 0), full.Dx(), lw), lo(full.Min.Y, max(o.Y, 0), full.Dy(), lh),
		hi(full.Min.X, min(o.X+o.W, lw), full.Dx(), lw), hi(full.Min.Y, min(o.Y+o.H, lh), full.Dy(), lh))
	return r.Intersect(dst)
}

// drawable reports whether the child's buffer will draw. GPU buffer
// imports are cached, so pre-importing here costs nothing.
func (w *sceneWalk) drawable(c *domain.SurfaceContent) bool {
	if w.r.lost {
		return false
	}
	if c.Solid != nil {
		return true
	}
	if c.DMABuf != nil {
		_, err := w.r.importDMABuf(c.DMABuf)
		_ = w.r.noteLoss(err)
		return err == nil
	}
	b := c.SHM
	if b == nil {
		return false
	}
	fd, err := shmFD(b, b.Offset+(c.Height-1)*b.Stride+c.Width*4)
	if err == nil {
		logging.CloseFD(w.r.log, fd, "shm probe fd")
	}
	return err == nil
}

// surfaceRects gives the physical rect of a surface buffer with its origin
// at (x, y) logical, shrunk by the walk's zoom, and the part of it clip
// (logical) shows. ok is false when there is nothing to draw.
func (w *sceneWalk) surfaceRects(content *domain.SurfaceContent, x, y float64, clip image.Rectangle) (full, dst image.Rectangle, ok bool) {
	lw, lh := content.LogicalW, content.LogicalH
	if lw <= 0 || lh <= 0 {
		lw, lh = content.Width, content.Height
	}
	if !content.HasBuffer() || lw <= 0 || lh <= 0 || content.Width <= 0 || content.Height <= 0 {
		return full, dst, false
	}
	if content.SHM != nil && (content.SHM.Stride < content.Width*4 || content.SHM.Offset < 0) {
		return full, dst, false
	}
	full = w.physRectF(x, y, float64(lw)*w.zoom, float64(lh)*w.zoom)
	// A buffer drawn at the physical size (fractional-scale clients round
	// w*scale, we round per edge) is copied 1:1, never resampled for 1px.
	near := func(a, b int) bool { return a-b <= 1 && b-a <= 1 }
	sourceW, sourceH := content.Width, content.Height
	if content.Source[2] > 0 {
		sourceW, sourceH = int(content.Source[2]), int(content.Source[3])
	}
	sourceW, sourceH = content.Transform.Size(sourceW, sourceH)
	if near(full.Dx(), sourceW) && near(full.Dy(), sourceH) {
		full.Max = full.Min.Add(image.Pt(sourceW, sourceH))
	}
	dst = full.Intersect(w.physRect(clip.Min.X, clip.Min.Y, clip.Dx(), clip.Dy())).Intersect(w.bounds)
	return full, dst, !dst.Empty()
}

// surface draws one surface buffer with its origin at (x, y) logical,
// clipped to clip (logical), unless an opaque surface above it (covers,
// physical) hides all of it: its buffer is then neither copied nor drawn.
// A cover over only part of it clips the draw to the rest.
func (w *sceneWalk) surface(content *domain.SurfaceContent, x, y float64, clip image.Rectangle, key shmKey, seq, windowSeq uint64, covers []image.Rectangle, root bool) {
	full, dst, ok := w.surfaceRects(content, x, y, clip)
	if !ok {
		return
	}
	for _, c := range covers {
		if dst.In(c) {
			return
		}
	}
	if root {
		w.dmg.content(key.win, content, full, dst)
	}
	n := len(w.draws)
	w.content(dst, full, content, key, seq, windowSeq, root)
	for i := n; i < len(w.draws); i++ {
		if w.draws[i].pc.misc[0] != modeSolid && content.Color.PlainSDR() {
			w.draws[i].pc.expand = w.expand
		}
	}
	if len(w.draws) == n+1 && len(covers) > 0 {
		// The quad's mapping comes from full: only its rect shrinks.
		d := w.draws[n]
		w.draws = w.draws[:n]
		w.split(d, dst, covers)
	}
}

// Splitting a quad around covers is bounded: covers come from the client, and
// each can cut a quad into four strips, recursively. Past these bounds the
// quad is drawn whole: the covers above it hide the rest, at the cost of
// overdraw.
const (
	maxSplitCovers = 8  // covers crossing the quad that are still split around
	maxSplitStrips = 32 // draws one quad may become
)

// split appends d, a quad over rect, minus the covers, or the whole quad
// when the covers cut it into too many strips.
func (w *sceneWalk) split(d draw, rect image.Rectangle, covers []image.Rectangle) {
	crossing := 0
	for _, c := range covers {
		if !rect.Intersect(c).Empty() {
			crossing++
		}
	}
	n := len(w.draws)
	if crossing <= maxSplitCovers {
		w.uncovered(d, rect, covers, n+maxSplitStrips)
		if len(w.draws) <= n+maxSplitStrips {
			return
		}
		w.draws = w.draws[:n]
	}
	w.quad(d, rect)
}

// uncovered appends d, a quad over rect, minus the covers: the strips of
// rect around each cover, in turn. d keeps its mapping. It stops once the
// draws pass limit, for the caller to drop them.
func (w *sceneWalk) uncovered(d draw, rect image.Rectangle, covers []image.Rectangle, limit int) {
	if len(w.draws) > limit {
		return
	}
	for i, c := range covers {
		in := rect.Intersect(c)
		if in.Empty() {
			continue
		}
		rest := covers[i+1:]
		w.uncovered(d, image.Rect(rect.Min.X, rect.Min.Y, rect.Max.X, in.Min.Y), rest, limit)
		w.uncovered(d, image.Rect(rect.Min.X, in.Max.Y, rect.Max.X, rect.Max.Y), rest, limit)
		w.uncovered(d, image.Rect(rect.Min.X, in.Min.Y, in.Min.X, in.Max.Y), rest, limit)
		w.uncovered(d, image.Rect(in.Max.X, in.Min.Y, rect.Max.X, in.Max.Y), rest, limit)
		return
	}
	w.quad(d, rect)
}

// quad appends d over rect, unless it is empty.
func (w *sceneWalk) quad(d draw, rect image.Rectangle) {
	if rect.Empty() {
		return
	}
	d.pc.rect = [4]int32{int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Max.X), int32(rect.Max.Y)}
	w.draws = append(w.draws, d)
}

// content draws the part of a buffer mapped onto full (physical pixels)
// that dst shows. key names the surface, seq its content.
func (w *sceneWalk) content(dst, full image.Rectangle, content *domain.SurfaceContent, key shmKey, seq, windowSeq uint64, root bool) {
	r := w.r
	if r.lost {
		return
	}
	rect := dst
	if rect.Empty() {
		return
	}
	if content.Solid != nil {
		dr := r.solidDraw(rect, content, w.expandCurve)
		if w.alpha < 1 {
			r.fadeSolid(&dr, w.alpha)
		}
		if dr.pc.color[3] > 0 {
			w.draws = append(w.draws, dr)
		}
		return
	}
	if content.DMABuf != nil {
		im, err := r.importDMABuf(content.DMABuf)
		if err != nil {
			_ = r.noteLoss(err)
			// The window shows its background until a buffer imports.
			return
		}
		dr := r.contentDraw(rect, full, content.Width, content.Height, content.Source, content.Transform, modeImage, content.Opaque)
		r.setContentColor(&dr, content)
		dr.pc.color[3] *= w.alpha
		if im.yuv {
			dr.pc.misc[1] |= flagYUV
			if content.DMABuf.Format == fourcc('P', '0', '1', '0') {
				dr.pc.misc[1] |= flagP010
			}
			coeff, ran := content.Color.Coefficients, content.Color.Range
			if coeff == 0 {
				coeff = 2 /* BT.709 */
			}
			if ran == 0 {
				ran = 2 /* limited */
			}
			dr.pc.buf[3] = uint32(coeff) | uint32(ran)<<8 | uint32(content.Color.Chroma)<<16
		}
		dr.im = im
		dr.win, dr.seq = key.win, windowSeq
		dr.acquire = content.Acquire
		w.draws = append(w.draws, dr)
		return
	}
	b := content.SHM
	st := shmState{w: content.Width, h: content.Height, seq: seq, windowSeq: content.Seq}
	// The copy of this content, if any, needs no pool: a kept (closing)
	// window whose pool file is closed still draws.
	c := r.shmCached(key, st)
	if c == nil {
		var err error
		// Damage history is the root surface's: children copy in full.
		var damage func(uint64) ([]domain.Rect, bool)
		if root {
			damage = content.DamageSince
		}
		if c, err = r.shmCopyFor(key, st, nil, b, b.Offset, b.Stride, damage); err != nil {
			_ = r.noteLoss(err)
			return
		}
	}
	dr := r.contentDraw(rect, full, content.Width, content.Height, content.Source, content.Transform, modeBuffer, content.Opaque)
	r.setContentColor(&dr, content)
	dr.pc.color[3] *= w.alpha
	dr.shm = c
	dr.pc.buf = [4]uint32{0, uint32(content.Width), uint32(content.Height), 0}
	w.draws = append(w.draws, dr)
}

// setContentColor selects only color encodings the protocol accepts, and
// the surface's fade.
func (r *Renderer) setContentColor(dr *draw, content *domain.SurfaceContent) {
	dr.pc.color[3] = 1 - max(0, min(1, content.Fade))
	c := content.Color
	if c.IsPQ2020() {
		dr.pc.misc[1] |= flagPQ
	} else if c.IsExtendedLinear() {
		dr.pc.misc[1] |= flagExtendedLinear
	} else {
		return
	}
	dr.pc.color[0] = float32(r.hdrNits)
	if dr.pc.color[0] <= 0 {
		dr.pc.color[0] = 203
	}
}

func parseColor(s string) [3]uint8 {
	var c [3]uint8
	if len(s) != 7 || s[0] != '#' {
		return c
	}
	for i := range c {
		v, e := strconv.ParseUint(s[1+i*2:3+i*2], 16, 8)
		if e != nil {
			return [3]uint8{}
		}
		c[i] = uint8(v)
	}
	return c
}

// roundRect is r as float bounds for the shader's rounded coverage. Rounded
// bounds stay independent of scissor/damage clipping.
func roundRect(r image.Rectangle) [4]float32 {
	return [4]float32{float32(r.Min.X), float32(r.Min.Y), float32(r.Max.X), float32(r.Max.Y)}
}

// Corner bits of a rounded draw's square mask (draw.square).
const (
	cornerTopLeft uint32 = 1 << iota
	cornerTopRight
	cornerBottomLeft
	cornerBottomRight
	cornersTop    = cornerTopLeft | cornerTopRight
	cornersBottom = cornerBottomLeft | cornerBottomRight
)

// roundedDraw makes d a rounded draw: the shader clips it to rect with
// corners of radius (physical pixels), but the square ones.
func roundedDraw(d *draw, rect image.Rectangle, radius float32, square uint32) {
	d.pc.misc[1] |= flagRounded
	d.round = roundRect(rect)
	d.radii[0] = math.Float32bits(radius)
	d.square = square
}
