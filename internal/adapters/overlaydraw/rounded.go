package overlaydraw

import (
	"image"
	"image/color"
	"math"
)

// rounded is a reusable w×h RGBA raster on a rounded background, shared by
// Panel and Help. Not safe for concurrent use.
type rounded struct {
	img image.RGBA
	row []byte // one background row, copied whole between the corners
}

// reset sizes the raster to w×h, reusing its storage, and paints bg with
// corners of the given radius; every pixel is written. Rows between the
// corners are copied whole, so the cost does not grow with the area.
func (r *rounded) reset(w, h int, bg color.RGBA, radius float64) {
	size := w * h * 4
	if cap(r.img.Pix) < size {
		r.img.Pix = make([]byte, size)
	}
	r.img.Pix = r.img.Pix[:size]
	r.img.Stride, r.img.Rect = w*4, image.Rect(0, 0, w, h)
	px := [4]uint8{bg.R, bg.G, bg.B, bg.A}
	if cap(r.row) < w*4 {
		r.row = make([]byte, w*4)
	}
	row := r.row[:w*4]
	for x := 0; x < w; x++ {
		copy(row[x*4:], px[:])
	}
	cut := int(math.Ceil(radius))
	for y := 0; y < h; y++ {
		line := r.img.Pix[y*w*4 : (y+1)*w*4]
		if y >= cut && y < h-cut {
			copy(line, row)
			continue
		}
		dy := math.Max(radius-(float64(y)+.5), math.Max(float64(y)+.5-(float64(h)-radius), 0))
		for x := 0; x < w; x++ {
			dx := math.Max(radius-(float64(x)+.5), math.Max(float64(x)+.5-(float64(w)-radius), 0))
			if dx*dx+dy*dy <= radius*radius {
				copy(line[x*4:], px[:])
			} else {
				clear(line[x*4 : x*4+4])
			}
		}
	}
}

// bgra swaps the raster to BGRA, the upload order, and returns its pixels.
func (r *rounded) bgra() []byte {
	pix := r.img.Pix
	for i := 0; i < len(pix); i += 4 {
		pix[i], pix[i+2] = pix[i+2], pix[i]
	}
	return pix
}
