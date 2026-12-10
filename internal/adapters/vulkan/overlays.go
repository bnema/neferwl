package vulkan

import (
	"image"
	"math"

	"github.com/bnema/neferwl/internal/adapters/overlaydraw"
	"github.com/bnema/neferwl/internal/domain"
)

// overlays draws scene overlays over everything, after the capture
// indicators. CPU rasters use the SHM copy path, cached by overlay ID, scale
// and style; Seq versions the content held by the GPU's double buffer.
func (w *sceneWalk) overlays() {
	for _, o := range w.s.Overlays {
		if o.Window == 0 {
			w.overlay(o, w.bounds, w.bounds, w.bounds.Dx())
		}
	}
}

// overlay places a cached raster relative to anchor, clipping its GPU quad
// without changing the raster dimensions or cache key.
func (w *sceneWalk) overlay(o domain.Overlay, anchor, clip image.Rectangle, outputWidth int) {
	r := w.r
	if r.lost {
		return
	}
	switch o.Kind {
	case domain.OverlayLabel:
	case domain.OverlayPanel:
		if o.Panel == nil {
			return
		}
	case domain.OverlayHelp:
		if o.Help == nil || o.Window != 0 {
			return
		}
	default:
		return
	}
	bg, fg := overlaydraw.Colors(w.s.Border.Active, o.Style.Background, o.Style.Foreground)
	style := overlaydraw.Style{FontPx: overlaydraw.FontPixels(w.s.Physical.Width, w.s.Physical.Height, w.s.Physical.MMWidth, w.s.Physical.MMHeight, w.scale, o.Style.Size), Background: bg, Foreground: fg}
	key := shmKey{overlay: o.ID, scale: w.scale, style: style}
	if o.Kind == domain.OverlayPanel {
		key.maxWidth = max(1, outputWidth-2*w.phys(24))
	}
	if o.Kind == domain.OverlayHelp {
		key.maxWidth = max(1, w.bounds.Dx()-2*w.phys(o.Rect.X))
		key.maxHeight = max(1, w.bounds.Dy()-2*w.phys(o.Rect.Y))
	}
	var pix []byte
	var lw, lh int
	var c *shmCopy
	if o.Kind != domain.OverlayLabel {
		// SHM already records dimensions for each cached sequence: check it
		// before touching the panel's reusable CPU raster.
		if surface := r.shm[key]; surface != nil {
			for _, b := range surface.bufs {
				if b != nil && b.valid && b.holds.seq == o.Seq && b.holds.windowSeq == w.gen {
					lw, lh = b.holds.w, b.holds.h
					c = r.shmCached(key, b.holds)
					break
				}
			}
		}
		if c == nil {
			if o.Kind == domain.OverlayHelp {
				// A sheet that did not fit these limits will not on the
				// next frame either: no layout until something changes.
				miss := helpMiss{key: key, seq: o.Seq, gen: w.gen}
				if r.helpMiss == miss {
					return
				}
				if r.helps == nil {
					r.helps = make(map[uint64]*overlaydraw.Help)
				}
				hp := r.helps[o.ID]
				if hp == nil {
					hp = &overlaydraw.Help{}
					r.helps[o.ID] = hp
				}
				pix, lw, lh = hp.Draw(o.Help, key.maxWidth, key.maxHeight, style)
				if lw <= 0 || lh <= 0 {
					r.helpMiss = miss
					r.dropUnheldHelp(o.ID)
					return
				}
			} else {
				if r.panels == nil {
					r.panels = make(map[uint64]*overlaydraw.Panel)
				}
				p := r.panels[o.ID]
				if p == nil {
					p = &overlaydraw.Panel{}
					r.panels[o.ID] = p
				}
				pix, lw, lh = p.Draw(o.Panel.Lines, o.Panel.Graph, w.scale, key.maxWidth, style)
			}
		}
	} else {
		pix, lw, lh = r.overlayRaster.Label(o.Text, o.Typed, w.scale, style)
	}
	if lw <= 0 || lh <= 0 {
		return
	}
	// Anchored outside the target's top-left corner, overlapping it by a
	// quarter of the label height, then kept inside the output.
	inset := int(math.Round(0.25 * float64(lh)))
	x := min(max(w.phys(o.Rect.X)-lw+inset, w.bounds.Min.X), max(w.bounds.Max.X-lw, w.bounds.Min.X))
	y := min(max(w.phys(o.Rect.Y)-lh+inset, w.bounds.Min.Y), max(w.bounds.Max.Y-lh, w.bounds.Min.Y))
	if o.Anchor == domain.AnchorTopCenter {
		x = min(max((w.bounds.Dx()-lw)/2+w.bounds.Min.X, w.bounds.Min.X), max(w.bounds.Max.X-lw, w.bounds.Min.X))
		y = min(max(w.phys(o.Rect.Y), w.bounds.Min.Y), max(w.bounds.Max.Y-lh, w.bounds.Min.Y))
	}
	if ax, ay, ok := edgeAnchor(o.Anchor); ok {
		x, y = place(ax, w.bounds.Min.X, w.bounds.Max.X, lw, w.phys(o.Rect.X)), place(ay, w.bounds.Min.Y, w.bounds.Max.Y, lh, w.phys(o.Rect.Y))
	}
	if o.Window != 0 {
		x = anchor.Min.X + w.phys(o.Rect.X) - lw + inset
		y = anchor.Min.Y + w.phys(o.Rect.Y) - lh + inset
		if o.Anchor == domain.AnchorTopCenter {
			x = anchor.Min.X + (anchor.Dx()-lw)/2
			y = anchor.Min.Y + w.phys(o.Rect.Y)
		}
	}
	rect := image.Rect(x, y, x+lw, y+lh)
	if rect.Intersect(clip).Empty() {
		return
	}
	st := shmState{w: lw, h: lh, seq: o.Seq, windowSeq: w.gen}
	c = r.shmCached(key, st)
	if c == nil {
		var err error
		if c, err = r.shmCopyFor(key, st, pix, nil, 0, lw*4, nil); err != nil {
			_ = r.noteLoss(err)
			return
		}
	}
	dr := r.contentDraw(rect.Intersect(clip), rect, lw, lh, [4]float32{}, 0, modeBuffer, false)
	dr.pc.color[3] = w.alpha
	dr.shm = c
	dr.pc.buf = [4]uint32{0, uint32(lw), uint32(lh), 0}
	w.draws = append(w.draws, dr)
}

// edgeAnchor splits an output anchor into its horizontal and vertical
// placements: -1 at the start edge, 0 centred, 1 at the end edge.
func edgeAnchor(a domain.OverlayAnchor) (x, y int, ok bool) {
	switch a {
	case domain.AnchorTopLeft:
		return -1, -1, true
	case domain.AnchorTopRight:
		return 1, -1, true
	case domain.AnchorBottomLeft:
		return -1, 1, true
	case domain.AnchorBottomCenter:
		return 0, 1, true
	case domain.AnchorBottomRight:
		return 1, 1, true
	case domain.AnchorCenter:
		return 0, 0, true
	}
	return 0, 0, false
}

// place puts a size-long overlay at side of [lo, hi), margin from that
// edge, kept inside it when it fits.
func place(side, lo, hi, size, margin int) int {
	p := (lo + hi - size) / 2
	switch side {
	case -1:
		p = lo + margin
	case 1:
		p = hi - margin - size
	}
	return min(max(p, lo), max(hi-size, lo))
}

// helpMiss is the last help sheet too large for its limits: its key, Seq
// and font generation.
type helpMiss struct {
	key      shmKey
	seq, gen uint64
}

// dropUnheldHelp releases the help raster of overlay id when no SHM key
// holds it, as removeShm would have.
func (r *Renderer) dropUnheldHelp(id uint64) {
	for key := range r.shm {
		if key.overlay == id {
			return
		}
	}
	delete(r.helps, id)
}
