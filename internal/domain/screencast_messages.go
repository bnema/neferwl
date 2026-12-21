package domain

import (
	"slices"
	"time"
)

// CastCommandKind selects the CastCommand fields in use.
type CastCommandKind uint8

const (
	// CastOpen starts cast ID on Output or Window.
	CastOpen CastCommandKind = iota + 1
	// CastFrame asks for one frame into buffer Buf.
	CastFrame
	// CastClose ends cast ID. Wayland sends no CastStopped for it; a frame
	// still in flight is answered with its CastFrameDone as usual.
	CastClose
)

// CastEventKind selects the CastEvent fields in use.
type CastEventKind uint8

const (
	// CastSize: the target is now Width x Height, HDR when its output shows
	// confirmed HDR; the stream must renegotiate. It is sent again when
	// either changes.
	CastSize CastEventKind = iota + 1
	// CastDamage: the target changed and a frame may be requested. Time is
	// the flip time.
	CastDamage
	// CastFrameDone: the frame into Buf finished. Err is nil when Buf holds
	// a complete image; Time is the capture time.
	CastFrameDone
	// CastStopped: the cast ended (Reason, Err); no event follows.
	CastStopped
)

// CastCommand carries screencast → wayland: open or close a cast, or request
// one frame into a PipeWire buffer.
type CastCommand struct {
	Kind CastCommandKind
	ID   uint64
	// CastOpen: the target. A window cast sets Window and leaves Output empty.
	Output string
	Window WindowID
	Cursor bool
	// CastFrame: Buf is the buffer slot. DMABuf is the PipeWire buffer, a
	// GPU dmabuf of Width×Height in a cast format (CastFormats, also
	// DMABuf.Format), borrowed until the CastFrameDone of Buf: the sender
	// neither reuses, changes nor closes it before then.
	Buf           int
	DMABuf        *DMABuf
	Width, Height int
}

// CastEvent carries wayland → screencast through CastSink.Push.
type CastEvent struct {
	Kind          CastEventKind
	ID            uint64
	Width, Height int
	HDR           bool // CastSize
	Buf           int
	Err           error
	Time          time.Time
	Reason        CaptureReason
}

// CastOutput is one output of the inventory.
type CastOutput struct {
	Info    OutputInfo
	Modes   []OutputMode
	Current int // index into Modes, -1 when none
	// X, Y, Width, Height are the logical placement.
	X, Y, Width, Height int
	Scale               float64
	Transform           BufferTransform
}

// CastWindow is one window of the inventory.
type CastWindow struct {
	ID           WindowID
	AppID, Title string
}

// CastInventory is the set a cast target is picked from.
type CastInventory struct {
	Outputs []CastOutput
	Windows []CastWindow
	Focused string // name of the focused output
}

// Equal reports whether a and b describe the same cast output.
func (a CastOutput) Equal(b CastOutput) bool {
	return a.Info == b.Info &&
		a.Current == b.Current &&
		a.X == b.X && a.Y == b.Y &&
		a.Width == b.Width && a.Height == b.Height &&
		a.Scale == b.Scale && a.Transform == b.Transform &&
		slices.Equal(a.Modes, b.Modes)
}

// Equal reports whether a and b describe the same cast inventory.
func (a CastInventory) Equal(b CastInventory) bool {
	if a.Focused != b.Focused || len(a.Outputs) != len(b.Outputs) || !slices.Equal(a.Windows, b.Windows) {
		return false
	}
	for i := range a.Outputs {
		if !a.Outputs[i].Equal(b.Outputs[i]) {
			return false
		}
	}
	return true
}

// Clone returns a deep copy of a so caller and receiver do not share slices.
func (a CastInventory) Clone() CastInventory {
	out := CastInventory{
		Focused: a.Focused,
		Windows: slices.Clone(a.Windows),
	}
	if a.Outputs != nil {
		out.Outputs = make([]CastOutput, len(a.Outputs))
		for i, o := range a.Outputs {
			o.Modes = slices.Clone(o.Modes)
			out.Outputs[i] = o
		}
	}
	return out
}
