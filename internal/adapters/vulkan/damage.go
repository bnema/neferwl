package vulkan

import (
	"image"
	"math"
	"slices"

	"github.com/bnema/neferwl/internal/adapters/overlaydraw"
	"github.com/bnema/neferwl/internal/domain"
)

// Damage: an output target keeps what it holds (scene Seq, each window's
// content Seq). When the scene is the same, only the region changed since
// then is redrawn: every quad is clipped to it on the CPU and the pass
// keeps the rest of the image. A scene with a new Seq redraws only the
// windows and separators that differ from the scene the target holds
// (sceneDelta). A scene that differs in anything else, a target never
// drawn or a history too short redraws everything.

// damageRegion collects the region of a target to redraw this frame and
// what the target will hold after it: the windows drawn, their content
// Seq and rect.
type damageRegion struct {
	held      *target // nil: redraw everything
	area      image.Rectangle
	rects     []image.Rectangle
	clipped   []draw
	collapsed bool
	seen      map[domain.WindowID]bool
	bound     image.Rectangle
	drawn     map[domain.WindowID]heldWindow
	// contentRects is scratch for a content's damage rects (reused across frames).
	contentRects []domain.Rect
	// why counts the reasons of full redraws (the renderer's; nil: none).
	why *fullRedraws
	// fontGen is the font generation (overlaydraw.FontGen) read once when
	// the frame starts: the walk tags compositor text with it and the
	// target holds it, so a font swapped mid-frame redraws the next one.
	fontGen uint64
}

// heldWindow is a window a target holds: its content Seq and rect.
type heldWindow struct {
	seq  uint64
	rect image.Rectangle
}

func newDamage(tg *target, s domain.Scene, bounds image.Rectangle) *damageRegion {
	d := &damageRegion{seen: map[domain.WindowID]bool{}, bound: bounds, drawn: map[domain.WindowID]heldWindow{}}
	d.hold(tg, s)
	return d
}

// hold decides what the target keeps. Seq 0 is a scene core did not
// number (setup, tests): redraw all. The same Seq keeps everything; a new
// one keeps all but what sceneDelta finds changed.
func (d *damageRegion) hold(tg *target, s domain.Scene) {
	d.fontGen = overlaydraw.FontGen()
	if !tg.valid || s.Seq == 0 {
		d.why.count(fullTarget)
		return
	}
	if tg.fontGen != d.fontGen {
		// Compositor text drawn in the old font.
		d.why.count(fullFont)
		return
	}
	if tg.sceneSeq == s.Seq {
		d.held = tg
		return
	}
	scale := s.Scale
	if scale <= 0 {
		scale = 1
	}
	phys := func(r domain.Rect) image.Rectangle {
		p := func(v int) int { return int(math.Round(float64(v) * scale)) }
		return image.Rect(p(r.X), p(r.Y), p(r.X+r.W), p(r.Y+r.H)).Intersect(d.bound)
	}
	// The limit only bounds the CPU cost of clipping every quad.
	limit := d.bound.Dx() * d.bound.Dy() * 9 / 10
	if area, ok := sceneDelta(tg.scene, s, phys, limit); ok {
		d.held = tg
		d.add(area)
	} else {
		d.why.count(fullScene)
	}
}

// frameDamage reuses the bookkeeping maps. drawn is swapped with the
// target's previous map after hold, so a target never observes mutations.
func (r *Renderer) frameDamage(tg *target, s domain.Scene, bounds image.Rectangle) *damageRegion {
	if r.damageSeen == nil {
		r.damageSeen = make(map[domain.WindowID]bool)
	}
	clear(r.damageSeen)
	if r.damageDrawn == nil {
		r.damageDrawn = make(map[domain.WindowID]heldWindow)
	}
	clear(r.damageDrawn)
	clear(r.damage.clipped[:cap(r.damage.clipped)]) // release stale draw references
	r.damage = damageRegion{seen: r.damageSeen, drawn: r.damageDrawn, bound: bounds, rects: r.damage.rects[:0], contentRects: r.damage.contentRects[:0], clipped: r.damage.clipped[:0], why: &r.fullRedraws}
	r.damage.hold(tg, s)
	return &r.damage
}

// all reports whether the whole target is redrawn.
func (d *damageRegion) all() bool { return d.held == nil }

func (d *damageRegion) add(r image.Rectangle) {
	if d.held != nil {
		r = r.Intersect(d.bound)
		if r.Empty() {
			return
		}
		d.area = d.area.Union(r)
		if !d.collapsed {
			d.rects = appendDisjoint(d.rects, r)
		}
		if d.collapsed || len(d.rects) > maxDamageRects {
			d.rects = append(d.rects[:0], d.area)
			d.collapsed = true
		}
	}
}

const maxDamageRects = 8

// appendDisjoint cuts a new rectangle against the existing disjoint set.
func appendDisjoint(dst []image.Rectangle, r image.Rectangle) []image.Rectangle {
	pending := len(dst)
	dst = append(dst, r)
	for i := pending; i < len(dst); i++ {
		if dst[i].Empty() {
			dst[i] = dst[len(dst)-1]
			dst = dst[:len(dst)-1]
			i--
			continue
		}
		for _, old := range dst[:pending] {
			in := dst[i].Intersect(old)
			if in.Empty() {
				continue
			}
			r := dst[i]
			dst[i] = image.Rect(r.Min.X, r.Min.Y, r.Max.X, in.Min.Y)
			dst = append(dst,
				image.Rect(r.Min.X, in.Max.Y, r.Max.X, r.Max.Y),
				image.Rect(r.Min.X, in.Min.Y, in.Min.X, in.Max.Y),
				image.Rect(in.Max.X, in.Min.Y, r.Max.X, in.Max.Y))
			i--
			break
		}
	}
	return dst
}

func (d *damageRegion) pixels() int {
	n := 0
	for _, r := range d.rects {
		n += r.Dx() * r.Dy()
	}
	return n
}

// window records a window drawn in rect (physical): if its content changed
// and no finer damage comes (content), the whole rect is redrawn. The
// target holds the first rect of a window drawn twice (its slot, then its
// drag thumbnail), but each rect is damaged.
func (d *damageRegion) window(id domain.WindowID, c domain.SurfaceContent, rect image.Rectangle) {
	if !d.seen[id] {
		d.seen[id] = true
		d.drawn[id] = heldWindow{seq: c.Seq, rect: rect}
	}
	if d.held == nil {
		return
	}
	hw, ok := d.held.windows[id]
	held := hw.seq
	if ok && held == c.Seq {
		return
	}
	switch {
	case !ok:
		d.why.count(fullNewWindow)
	case c.Empty():
		d.why.count(fullEmpty)
	case len(c.Children) > 0:
		d.why.count(fullChildren)
	default:
		var known bool
		d.contentRects, known = c.AppendDamageSince(d.contentRects[:0], held)
		if known {
			return // mapped by content, called next
		}
		d.why.count(fullHistory)
	}
	d.add(rect)
}

// fullReason is why a whole target or window rect is redrawn.
type fullReason int

const (
	fullTarget    fullReason = iota // target never drawn, or an unnumbered scene
	fullScene                       // the scene changed past sceneDelta
	fullNewWindow                   // the target never held the window
	fullEmpty                       // the window has no content
	fullChildren                    // the window has subsurfaces
	fullHistory                     // the damage history does not reach the held content
	fullFont                        // the font of compositor text changed
	fullReasons
)

// fullRedraws counts full redraws by reason since the last take.
type fullRedraws [fullReasons]int

func (f *fullRedraws) count(r fullReason) {
	if f != nil {
		f[r]++
	}
}

// take returns the counts and resets them.
func (f *fullRedraws) take() fullRedraws {
	n := *f
	*f = fullRedraws{}
	return n
}

// content maps a root surface's buffer damage onto full (where its w×h
// buffer is drawn), clipped to dst. Scaled buffers filter linearly: one
// more pixel around each rect. A transformed buffer redraws all of dst.
func (d *damageRegion) content(id domain.WindowID, c *domain.SurfaceContent, full, dst image.Rectangle) {
	if d.held == nil {
		return
	}
	hw, ok := d.held.windows[id]
	held := hw.seq
	if !ok || held == c.Seq || len(c.Children) > 0 {
		return
	}
	var known bool
	d.contentRects, known = c.AppendDamageSince(d.contentRects[:0], held)
	if !known || c.Width <= 0 || c.Height <= 0 {
		return
	}
	rects := d.contentRects
	if c.Transform != 0 {
		d.add(dst)
		return
	}
	// Linear filtering spreads a texel over half a buffer pixel around
	// it: scale/2 target pixels, plus one for rounding.
	pad := 0
	if full.Dx() != c.Width || full.Dy() != c.Height {
		s := max(float64(full.Dx())/float64(c.Width), float64(full.Dy())/float64(c.Height))
		pad = int(math.Ceil(s/2)) + 1
	}
	for _, r := range rects {
		x0 := full.Min.X + r.X*full.Dx()/c.Width - pad
		y0 := full.Min.Y + r.Y*full.Dy()/c.Height - pad
		x1 := full.Min.X + ((r.X+r.W)*full.Dx()+c.Width-1)/c.Width + pad
		y1 := full.Min.Y + ((r.Y+r.H)*full.Dy()+c.Height-1)/c.Height + pad
		d.add(image.Rect(x0, y0, x1, y1).Intersect(dst))
	}
}

// finish adds the rects of windows the target holds that this frame does
// not draw (e.g. a window that moved to an overlay plane and back).
func (d *damageRegion) finish() {
	if d.held == nil {
		return
	}
	for id, hw := range d.held.windows {
		if _, ok := d.drawn[id]; !ok {
			d.add(hw.rect)
		}
	}
}

// clip limits the draws to the region; draws outside it are dropped.
func (d *damageRegion) clip(ds []draw) []draw {
	if d.held == nil {
		return ds
	}
	out := d.clipped[:0]
	for _, dr := range ds {
		for _, area := range d.rects {
			r := image.Rect(int(dr.pc.rect[0]), int(dr.pc.rect[1]), int(dr.pc.rect[2]), int(dr.pc.rect[3])).Intersect(area)
			if r.Empty() {
				continue
			}
			clipped := dr
			clipped.pc.rect = [4]int32{int32(r.Min.X), int32(r.Min.Y), int32(r.Max.X), int32(r.Max.Y)}
			out = append(out, clipped)
		}
	}
	d.clipped = out
	return out
}

// hold records what the target holds after this frame: only the windows
// it drew, and the scene with its compared slices copied into the target's
// buffers (zero allocations once they are large enough): the caller may
// rewrite its slices in place later.
func (tg *target) hold(s domain.Scene, d *damageRegion) {
	tg.heldWindows = append(tg.heldWindows[:0], s.Windows...)
	tg.heldSeparators = append(tg.heldSeparators[:0], s.Separators...)
	tg.heldLayers = append(tg.heldLayers[:0], s.Layers...)
	tg.heldIndicators = append(tg.heldIndicators[:0], s.CaptureIndicators...)
	// Zero the old tail: it would keep a closed help sheet's content.
	clear(tg.heldOverlays[min(len(s.Overlays), len(tg.heldOverlays)):])
	tg.heldOverlays = append(tg.heldOverlays[:0], s.Overlays...)
	tg.valid, tg.sceneSeq, tg.scene, tg.windows, tg.fontGen = true, s.Seq, s, d.drawn, d.fontGen
	tg.scene.Windows, tg.scene.Separators, tg.scene.Layers = tg.heldWindows, tg.heldSeparators, tg.heldLayers
	tg.scene.CaptureIndicators = tg.heldIndicators
	if s.DropPreview != nil {
		// A copy the target owns: no pointer into core's scene is kept.
		tg.heldPreview = *s.DropPreview
		tg.scene.DropPreview = &tg.heldPreview
	}
	tg.scene.Overlays = tg.heldOverlays
	// Only whether they are set matters (any capture redraws everything):
	// sentinels, so no pointer into the caller's capture state is kept.
	tg.scene.Capture, tg.scene.CaptureScene = nil, nil
	if s.Capture != nil {
		tg.scene.Capture = &heldCapture
	}
	if s.CaptureScene != nil {
		tg.scene.CaptureScene = &heldCaptureScene
	}
}

var (
	heldCapture      domain.SceneCapture
	heldCaptureScene domain.Scene
)

// sceneDelta is the region (physical, through phys) where cur differs from
// old, two scenes of one output; ok is false when the whole output must be
// redrawn: anything but the windows and separators differs, the windows
// are not the same list, or the region covers more than limit pixels.
// Each window that differs (any field) adds its old and new rects, each
// separator present in only one scene adds its own. A new Scene field
// belongs here too (see Scene.SameAs, TestSceneSameAsCoversEveryField); a
// new SceneWindow field is checked by TestSceneWindowFieldCount.
// Scene.Animating is not compared: it schedules the next frame, it draws
// nothing.
func sceneDelta(old, cur domain.Scene, phys func(domain.Rect) image.Rectangle, limit int) (image.Rectangle, bool) {
	if old.Security != cur.Security || old.Output != cur.Output ||
		old.OutputWidth != cur.OutputWidth || old.OutputHeight != cur.OutputHeight ||
		old.Scale != cur.Scale || old.Transform != cur.Transform || old.Off != cur.Off ||
		old.Physical != cur.Physical || old.Font != cur.Font || old.FontGen != cur.FontGen || old.Background != cur.Background || old.Border != cur.Border ||
		old.WorkspaceClip != cur.WorkspaceClip || old.TileInset != cur.TileInset || old.Dim != cur.Dim || old.DimBehind != cur.DimBehind ||
		old.Capture != nil || cur.Capture != nil || old.CaptureScene != nil || cur.CaptureScene != nil ||
		!slices.Equal(old.Layers, cur.Layers) ||
		!slices.Equal(old.CaptureIndicators, cur.CaptureIndicators) || !slices.Equal(old.Overlays, cur.Overlays) ||
		len(old.Windows) != len(cur.Windows) {
		return image.Rectangle{}, false
	}
	// windows() paints the tile lines and the Dim veil under the first
	// window that opens the floats: when that moves, the paint order of the
	// whole output changed, not only the rects of the windows that differ.
	if floatsStart(old) != floatsStart(cur) {
		return image.Rectangle{}, false
	}
	var area image.Rectangle
	if old.PositionHint != cur.PositionHint {
		if old.PositionHint.Shown() {
			area = area.Union(phys(old.PositionHint.Bounds(old.OutputWidth, old.OutputHeight)))
		}
		if cur.PositionHint.Shown() {
			area = area.Union(phys(cur.PositionHint.Bounds(cur.OutputWidth, cur.OutputHeight)))
		}
	}
	if (old.Flash == nil) != (cur.Flash == nil) || (old.Flash != nil && cur.Flash != nil && *old.Flash != *cur.Flash) {
		if old.Flash != nil {
			area = area.Union(phys(old.Flash.Rect))
		}
		if cur.Flash != nil {
			area = area.Union(phys(cur.Flash.Rect))
		}
	}
	if (old.Outline == nil) != (cur.Outline == nil) || (old.Outline != nil && cur.Outline != nil && *old.Outline != *cur.Outline) {
		if old.Outline != nil {
			area = area.Union(phys(old.Outline.Rect))
		}
		if cur.Outline != nil {
			area = area.Union(phys(cur.Outline.Rect))
		}
	}
	if (old.DropPreview == nil) != (cur.DropPreview == nil) || (old.DropPreview != nil && *old.DropPreview != *cur.DropPreview) {
		area = area.Union(dropPreviewArea(old.DropPreview, old.Scale, phys)).Union(dropPreviewArea(cur.DropPreview, cur.Scale, phys))
	}
	for i := range old.Windows {
		a, b := old.Windows[i], cur.Windows[i]
		if a.ID != b.ID {
			return image.Rectangle{}, false
		}
		if a != b {
			area = area.Union(phys(a.Rect)).Union(phys(b.Rect))
		}
	}
	area = area.Union(separatorDelta(old.Separators, cur.Separators, phys))
	area = area.Union(tabBarDelta(old.TabBars, cur.TabBars, phys))
	area = area.Union(tabRingDelta(old, area, phys)).Union(tabRingDelta(cur, area, phys))
	if area.Dx()*area.Dy() > limit {
		return image.Rectangle{}, false
	}
	return area, true
}

// dropPreviewOutline is the drop preview's outline width, logical px:
// damage grows the zone and the thumbnail by it.
const dropPreviewOutline = 2

// dropPreviewArea is where p draws (physical, through phys): its zone and
// thumbnail, outlines included, and for an edge band the strip beyond it
// where its label pill may go (dropLabelAt, sized by dropPillBound);
// empty for nil.
func dropPreviewArea(p *domain.DropPreview, scale float64, phys func(domain.Rect) image.Rectangle) image.Rectangle {
	var area image.Rectangle
	if p == nil {
		return area
	}
	grow := func(r domain.Rect) domain.Rect {
		return domain.Rect{X: r.X - dropPreviewOutline, Y: r.Y - dropPreviewOutline, W: r.W + 2*dropPreviewOutline, H: r.H + 2*dropPreviewOutline}
	}
	if p.Rect.W > 0 && p.Rect.H > 0 {
		area = phys(grow(p.Rect))
	}
	if p.Thumb != 0 && p.ThumbRect.W > 0 && p.ThumbRect.H > 0 {
		area = area.Union(phys(grow(p.ThumbRect)))
	}
	if p.Edge != domain.DropSideCenter && p.Label != "" && p.LabelPx > 0 {
		w, h := dropPillBound(p, scale)
		r := p.Rect
		switch p.Edge {
		case domain.DropSideTop:
			r = domain.Rect{X: r.X, Y: r.Y + r.H, W: r.W, H: dropLabelMargin + h}
		case domain.DropSideBottom:
			r = domain.Rect{X: r.X, Y: r.Y - dropLabelMargin - h, W: r.W, H: dropLabelMargin + h}
		case domain.DropSideLeft:
			r = domain.Rect{X: r.X + r.W, Y: r.Y, W: dropLabelMargin + w, H: r.H}
		case domain.DropSideRight:
			r = domain.Rect{X: r.X - dropLabelMargin - w, Y: r.Y, W: dropLabelMargin + w, H: r.H}
		}
		area = area.Union(phys(grow(r)))
	}
	return area
}

// dropPillBound is an upper bound of p's label pill size, logical px: a
// monospace advance below 0.7 em, a line below 1.5 em, the padding, and a
// pixel of rounding.
func dropPillBound(p *domain.DropPreview, scale float64) (w, h int) {
	if scale <= 0 {
		scale = 1
	}
	em := p.LabelPx / scale
	w = int(math.Ceil(float64(len(p.Label))*0.7*em)) + 2*dropLabelPadX + 2
	h = int(math.Ceil(1.5*em)) + 2*dropLabelPadY + 2
	return w, h
}

// separatorDelta is the region where the separator lists differ: a line in
// one list more often than in the other. Core builds the lists in layout
// order (one pass over the placements, sides in a fixed order), so between
// two frames of the same windows they are index-aligned: equal lists cost
// one comparison, and with lists of the same length only the pairs that
// differ by index are counted in the other list (a focus change lights a
// few lines, not all). Lists of different lengths (a line scrolled on or
// off) count every line.
func separatorDelta(old, cur []domain.Separator, phys func(domain.Rect) image.Rectangle) image.Rectangle {
	var area image.Rectangle
	if slices.Equal(old, cur) {
		return area
	}
	if len(old) == len(cur) {
		for i := range old {
			if old[i] == cur[i] {
				continue
			}
			if countSeparator(old, old[i]) != countSeparator(cur, old[i]) {
				area = area.Union(phys(old[i].Rect))
			}
			if countSeparator(old, cur[i]) != countSeparator(cur, cur[i]) {
				area = area.Union(phys(cur[i].Rect))
			}
		}
		return area
	}
	for _, sep := range old {
		if countSeparator(old, sep) != countSeparator(cur, sep) {
			area = area.Union(phys(sep.Rect))
		}
	}
	for _, sep := range cur {
		if countSeparator(old, sep) != countSeparator(cur, sep) {
			area = area.Union(phys(sep.Rect))
		}
	}
	return area
}

func countSeparator(list []domain.Separator, sep domain.Separator) int {
	n := 0
	for _, o := range list {
		if o == sep {
			n++
		}
	}
	return n
}

// tabRingDelta is the bars of s whose visible tab is in area: its ring
// (border, flash) encloses the bar, so a ring change repaints the bar too.
func tabRingDelta(s domain.Scene, area image.Rectangle, phys func(domain.Rect) image.Rectangle) image.Rectangle {
	var out image.Rectangle
	if area.Empty() {
		return out
	}
	for i := range s.Windows {
		r := s.Windows[i].Rect
		if u, ok := tabRing(s.TabBars, s.Windows[i].ID, r); ok && phys(r).Overlaps(area) {
			out = out.Union(phys(u))
		}
	}
	return out
}

// tabBarDelta is the area of the bars that differ between old and cur: the
// old and new rect of each changed bar, every bar of the longer list past
// the shorter one.
func tabBarDelta(old, cur []domain.TabBar, phys func(domain.Rect) image.Rectangle) image.Rectangle {
	var area image.Rectangle
	for i := range max(len(old), len(cur)) {
		switch {
		case i >= len(old):
			area = area.Union(phys(cur[i].Rect))
		case i >= len(cur):
			area = area.Union(phys(old[i].Rect))
		case !domain.SameTabBar(old[i], cur[i]):
			area = area.Union(phys(old[i].Rect)).Union(phys(cur[i].Rect))
		}
	}
	return area
}
