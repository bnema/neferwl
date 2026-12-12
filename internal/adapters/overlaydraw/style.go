package overlaydraw

import (
	"github.com/bnema/neferwl/internal/ports"
	"image/color"
	"math"
	"strconv"
)

// Style is the resolved, physical-pixel label style and is also a cache key.
type Style struct {
	FontPx                 float64
	Background, Foreground color.RGBA
	// PadX and PadY, above 0, are the padding around the text in physical
	// pixels; 0 keeps the hint label's.
	PadX, PadY float64
	// TextOnly draws the glyphs on a transparent raster, without the box
	// and its outline: the caller draws the background.
	TextOnly bool
	// MaxWidth, above 0, is the widest the text may draw, in physical
	// pixels: longer text is cut and ends with an ellipsis.
	MaxWidth int
}

// FontPixels resolves the shared physical font size.
func FontPixels(width, height, mmWidth, mmHeight int, scale, logical float64) float64 {
	return ports.HintFontPixels(width, height, mmWidth, mmHeight, scale, logical)
}

func parseColor(s string, fallback color.RGBA) color.RGBA {
	if len(s) != 7 || s[0] != '#' {
		return fallback
	}
	n, err := strconv.ParseUint(s[1:], 16, 24)
	if err != nil {
		return fallback
	}
	return color.RGBA{uint8(n >> 16), uint8(n >> 8), uint8(n), 255}
}

// linearSRGB caches the sRGB transfer function for every 8-bit channel value.
var linearSRGB = func() [256]float64 {
	var table [256]float64
	for v := range table {
		x := float64(v) / 255
		if x <= .04045 {
			table[v] = x / 12.92
		} else {
			table[v] = math.Pow((x+.055)/1.055, 2.4)
		}
	}
	return table
}()

func luminance(c color.RGBA) float64 {
	return .2126*linearSRGB[c.R] + .7152*linearSRGB[c.G] + .0722*linearSRGB[c.B]
}

func contrast(a, b color.RGBA) float64 {
	x, y := luminance(a), luminance(b)
	return (max(x, y) + .05) / (min(x, y) + .05)
}

// Colors derives ink from the background. Near-black and near-white have a
// narrow luminance gap where neither meets AA; in that gap move HSL
// lightness away from .5, preserving hue and saturation.
// Explicit foreground overrides are honoured as supplied.
func Colors(active, background, foreground string) (color.RGBA, color.RGBA) {
	bg := parseColor(background, parseColor(active, color.RGBA{128, 128, 128, 255}))
	dark, light := color.RGBA{17, 17, 17, 255}, color.RGBA{245, 245, 245, 255}
	ink := dark
	if contrast(bg, light) > contrast(bg, dark) {
		ink = light
	}
	for contrast(bg, ink) < 4.5 {
		// Move HSL lightness toward zero while preserving hue and saturation.
		hi, lo := max(bg.R, bg.G, bg.B), min(bg.R, bg.G, bg.B)
		l := (float64(hi) + float64(lo)) / 510
		if l > .5 {
			// Above .5, moving toward white increases contrast with dark ink.
			bg.R += uint8(math.Ceil(float64(255-bg.R) * .01))
			bg.G += uint8(math.Ceil(float64(255-bg.G) * .01))
			bg.B += uint8(math.Ceil(float64(255-bg.B) * .01))
			ink = dark
		} else {
			bg.R = uint8(float64(bg.R) * .99)
			bg.G = uint8(float64(bg.G) * .99)
			bg.B = uint8(float64(bg.B) * .99)
			ink = light
		}
	}
	return bg, parseColor(foreground, ink)
}

func mix(ink, bg color.RGBA) color.RGBA {
	channel := func(a, b uint8) uint8 { return uint8(math.Round(.45*float64(a) + .55*float64(b))) }
	return color.RGBA{channel(ink.R, bg.R), channel(ink.G, bg.G), channel(ink.B, bg.B), 255}
}

// minTextContrast is the least contrast ratio of an ink against its
// background (WCAG AA for normal text).
const minTextContrast = 4.5

// The opaque inks of compositor text: InkFor picks inkLight or inkDark,
// MutedInk their quieter mutedLight or mutedDark.
var (
	inkDark    = color.RGBA{17, 17, 17, 255}
	inkLight   = color.RGBA{245, 245, 245, 255}
	mutedDark  = color.RGBA{64, 64, 64, 255}
	mutedLight = color.RGBA{192, 192, 192, 255}
)

// InkFor is an opaque ink for text drawn on bg: near-white on a dark
// background, near-black on a light one, whichever contrasts more.
func InkFor(bg color.RGBA) color.RGBA {
	if contrast(bg, inkLight) > contrast(bg, inkDark) {
		return inkLight
	}
	return inkDark
}

// MutedInk is a quieter opaque ink than InkFor for bg (mutedLight on
// dark, mutedDark on light) when it keeps minTextContrast, else InkFor's.
func MutedInk(bg color.RGBA) color.RGBA {
	ink := InkFor(bg)
	muted := mutedDark
	if ink == inkLight {
		muted = mutedLight
	}
	if contrast(bg, muted) >= minTextContrast {
		return muted
	}
	return ink
}
