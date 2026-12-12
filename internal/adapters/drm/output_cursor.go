package drm

import (
	"errors"
	"time"
	"unsafe"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// CursorLoader returns the image of a cursor at an output scale, already
// rotated by the output transform t (the cursor plane is not rotated by the
// hardware), at most limit pixels on a side; an empty image hides the cursor.
type CursorLoader func(c domain.CursorChange, scale float64, t domain.BufferTransform, limit int) (domain.CursorImage, error)

// cursorUpdates tracks the requested image and its output scale and transform.
// It is local to the output loop.
type cursorUpdates struct {
	load      CursorLoader
	want      domain.CursorChange
	scale     float64
	transform domain.BufferTransform
}

func (u *cursorUpdates) reset(o *Output) {
	u.want, u.scale, u.transform = domain.CursorChange{}, -1, 0
	if o.cursor != nil {
		o.cursor.image, o.cursor.later = false, nil
	}
}

// scene reloads the cursor when the output scale or transform changes.
func (u *cursorUpdates) scene(o *Output, s domain.Scene) bool {
	if o.protected || o.cursor == nil || u.load == nil || (s.Scale == u.scale && s.Transform == u.transform) {
		return false
	}
	u.scale, u.transform = s.Scale, s.Transform
	o.setCursor(u.load, u.want, s.Scale, s.Transform)
	return true
}

// change records the requested cursor after Run checks protection. Before
// the first scene the scale is unknown, so the image loads with that scene.
func (u *cursorUpdates) change(o *Output, c domain.CursorChange) bool {
	u.want = c
	if o.cursor != nil && u.load != nil && u.scale > 0 {
		o.setCursor(u.load, u.want, u.scale, u.transform)
		return true
	}
	return false
}

func (o *Output) setupCursor(r ports.Renderer) {
	if o.cursor != nil {
		dumbErr, err := o.cursor.setup(o.k, r)
		switch {
		case err != nil:
			o.cursor.off = true
			o.cursor.last = laterImage{}
			o.log.Warn().Err(errors.Join(dumbErr, err)).Str("connector", o.conn.name).Msg("no hardware cursor images; hardware cursor off")
		case dumbErr != nil:
			o.log.Warn().Err(dumbErr).Str("connector", o.conn.name).Str("alloc", o.cursor.alloc).Int("size", o.cursor.size).Msg("hardware cursor")
		default:
			o.log.Info().Str("connector", o.conn.name).Str("alloc", o.cursor.alloc).Int("size", o.cursor.size).Msg("hardware cursor")
		}
	}
}

func (o *Output) flushCursor() {
	if o.cursor != nil && !o.protected {
		// An image that waited for a free slot loads now.
		if _, err := o.cursor.flushLater(o.cursorNits()); err != nil {
			o.log.Warn().Err(err).Msg("cursor")
		}
	}
}

// cursorSize is the cursor plane side: the smaller of the driver's width
// and height caps, 64 when it does not say.
func cursorSize(fd int) int {
	size := 0
	for _, c := range []uint64{capCursorW, capCursorH} {
		v := getCap{capability: c}
		if ioctl(fd, ioctlGetCap, unsafe.Pointer(&v)) == nil && v.value >= 16 && v.value <= domain.MaxCursorSize {
			if size == 0 || int(v.value) < size {
				size = int(v.value)
			}
		}
	}
	if size == 0 {
		size = 64
	}
	return size
}

// Cursor is the hardware cursor, or nil when the CRTC has no cursor plane.
func (o *Output) Cursor() *Cursor { return o.cursor }

// testCursor asks KMS whether the cursor plane takes the cursor images.
// Refused dumb images are replaced by the renderer's; when those are refused
// too, or there are none, the hardware cursor goes off. It reports whether
// the cursor changed (new images or off).
func (o *Output) testCursor() (changed bool) {
	c := o.cursor
	if c == nil || c.off || c.fbs[0] == 0 {
		return false
	}
	for {
		req := &atomicReq{}
		c.props(req, o.crtc, cursorState{on: true, fb: c.fbs[0]})
		err := o.k.commit(req, atomicTestOnly, 0)
		if !refused(err) {
			return changed
		}
		// Dumb images refused: the renderer's get one try.
		if c.alloc != allocDumb {
			o.cursorOff(err)
			return true
		}
		ok, ferr := c.useFallback(o.cursorNits())
		if !ok || ferr != nil {
			o.cursorOff(errors.Join(err, ferr))
			return true
		}
		changed = true
		o.log.Warn().Err(err).Str("connector", o.conn.name).Str("alloc", allocVulkan).Int("size", c.size).Msg("cursor plane refused dumb images; hardware cursor uses renderer images")
	}
}

// cursorNits is the SDR white the cursor images are converted for on an HDR
// output (0: SDR).
func (o *Output) cursorNits() float64 {
	if !o.hdr.on {
		return 0
	}
	return float64(o.hdr.settings.SDRBrightness)
}

// cursorOff stops using the cursor plane for the rest of the output's life.
func (o *Output) cursorOff(err error) {
	o.cursor.off = true
	o.cursor.last = laterImage{}
	o.log.Warn().Err(err).Str("connector", o.conn.name).Msg("cursor plane refused; hardware cursor off")
}

// cursorRefused reports, after a commit carrying the cursor failed with
// EINVAL, whether the cursor plane was the cause; then the cursor is off or
// on other images, and the commit can be retried.
func (o *Output) cursorRefused() bool {
	return o.testCursor()
}

// cursorMinInterval bounds how long a held cursor move waits for a frame.
const cursorMinInterval = time.Second / 24

// cursorWaits reports whether a cursor move rides on the next frame
// instead of its own commit. Under VRR a cursor-only commit refreshes the
// panel at its slowest rate, which delays the game's next frame by up to
// one such refresh. A game that stops drawing still gets the cursor at
// cursorMinInterval.
func (o *Output) cursorWaits(now time.Time) bool {
	return o.vrrOn && o.vrrGame && now.Sub(o.lastFrame) < cursorMinInterval
}

// setCursor loads a cursor for scale and output transform t into the cursor
// images.
func (o *Output) setCursor(load CursorLoader, c domain.CursorChange, scale float64, t domain.BufferTransform) {
	o.observeSecurity()
	if o.protected || o.cursor.off {
		return
	}
	img, err := load(c, scale, t, o.cursor.Limit())
	if err == nil {
		err = o.cursor.setImage(img.Pixels, img.W, img.H, img.HotX, img.HotY, o.cursorNits())
	}
	if err != nil {
		o.log.Warn().Err(err).Float64("scale", scale).Int("transform", int(t)).Msg("cursor")
		return
	}
	if c.Image != nil {
		// Client cursors (games) reload on every change: too many to log.
		return
	}
	o.log.Debug().Float64("scale", scale).Int("transform", int(t)).Str("shape", c.Shape).Int("w", img.W).Int("h", img.H).Msg("cursor image")
}
