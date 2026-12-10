package vulkan

import (
	"image"
	"math"

	"github.com/bnema/neferwl/internal/domain"
)

// sceneSize is the size of a scene in scene-physical pixels: the target's,
// swapped when the output transform t rotates by 90 or 270 degrees.
func (r *Renderer) sceneSize(t domain.BufferTransform) (int, int) {
	return t.Size(r.width, r.height)
}

// orient maps draws built in scene space to the target, in place and without
// allocating: the target holds the scene transformed by t, like a client
// buffer holds its surface under wl_surface.set_buffer_transform. Each rect
// goes through t.RectToBuffer (integer rects stay integer under these eight
// isometries, so the rounding is exact) and each source map is composed with
// the affine target-to-scene map, the inverse transform. The vertex shader's
// target size (misc[2:4]) stays the target's.
//
// Pixel centres map to pixel centres under these isometries, so a draw
// flagged flagExact still reads texelFetch(floor(src)) on the right texel.
//
// It runs once per frame, after damage clipping, and before any consumer of
// the target: HDR composition (hdrOwn is target-sized and recordHDR reads the
// already-oriented target) and the capture and Pixels paths stay unchanged.
func (r *Renderer) orient(ds []draw, t domain.BufferTransform) {
	if t == 0 {
		return
	}
	sw, sh := r.sceneSize(t)
	inv := t.Invert()
	tw, th := float64(r.width), float64(r.height)
	// scene = f0 + x*fx + y*fy for a target point (x, y).
	f0x, f0y := inv.ToBuffer(0, 0, tw, th)
	fxx, fxy := inv.ToBuffer(1, 0, tw, th)
	fyx, fyy := inv.ToBuffer(0, 1, tw, th)
	fxx, fxy = fxx-f0x, fxy-f0y
	fyx, fyy = fyx-f0x, fyy-f0y
	for i := range ds {
		pc := &ds[i].pc
		rect := t.RectToBuffer(image.Rect(int(pc.rect[0]), int(pc.rect[1]), int(pc.rect[2]), int(pc.rect[3])), sw, sh)
		pc.rect = [4]int32{int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Max.X), int32(rect.Max.Y)}
		if pc.misc[1]&flagRounded != 0 {
			for _, bounds := range []*[4]float32{&ds[i].round, &ds[i].roundInner} {
				rect := t.RectToBuffer(image.Rect(int(bounds[0]), int(bounds[1]), int(bounds[2]), int(bounds[3])), sw, sh)
				*bounds = roundRect(rect)
			}
			ds[i].square = squareTables[t&7][ds[i].square&15]
		}
		if pc.misc[1]&flagDrop != 0 {
			// The drop's centers (map, mapy, crop) are target pixels too;
			// its radii do not change.
			for _, pt := range [][2]*float32{{&pc.mapv[0], &pc.mapv[1]}, {&pc.mapy[0], &pc.mapy[1]}, {&pc.crop[0], &pc.crop[1]}} {
				x, y := t.ToBuffer(float64(*pt[0]), float64(*pt[1]), float64(sw), float64(sh))
				*pt[0], *pt[1] = float32(x), float32(y)
			}
		}
		if pc.misc[0] == modeSolid {
			continue
		}
		m0x, m0y := float64(pc.mapv[0]), float64(pc.mapv[1])
		mxx, mxy := float64(pc.mapv[2]), float64(pc.mapv[3])
		myx, myy := float64(pc.mapy[0]), float64(pc.mapy[1])
		pc.mapv = [4]float32{
			float32(m0x + f0x*mxx + f0y*myx),
			float32(m0y + f0x*mxy + f0y*myy),
			float32(fxx*mxx + fxy*myx),
			float32(fxx*mxy + fxy*myy),
		}
		pc.mapy[0] = float32(fyx*mxx + fyy*myx)
		pc.mapy[1] = float32(fyx*mxy + fyy*myy)
	}
}

// squareTables maps a square-corner mask (draw.square) built in scene space
// to the target under each transform: corner (cx, cy) of a rect lands on
// corner t.ToBuffer(cx, cy) of its oriented rect.
var squareTables = func() (tables [8][16]uint32) {
	for t := range domain.BufferTransform(8) {
		for mask := range uint32(16) {
			for bit := range uint32(4) {
				if mask&(1<<bit) == 0 {
					continue
				}
				x, y := t.ToBuffer(float64(bit&1), float64(bit>>1), 1, 1)
				tables[t][mask] |= 1 << (uint32(math.Round(x)) + 2*uint32(math.Round(y)))
			}
		}
	}
	return tables
}()
