package domain

// RenderDemand is who still needs a window to produce frames. Core decides
// it from the layout, the output power, the session lock and capture
// sessions; the display only applies it (frame pacing, suspended state).
// The zero value is RenderSuspended.
type RenderDemand uint8

const (
	// RenderSuspended: nothing draws the window, neither a display nor a
	// capture. Its frames are throttled and it is told it is suspended.
	RenderSuspended RenderDemand = iota
	// RenderCaptureOnly: no display shows the window but a capture session
	// draws it, so it keeps the frame pace of its output.
	RenderCaptureOnly
	// RenderDisplayed: a powered-on output shows part of the window.
	RenderDisplayed
)

// Displayed reports that a display shows the window.
func (d RenderDemand) Displayed() bool { return d == RenderDisplayed }

// Suspended reports that nothing draws the window.
func (d RenderDemand) Suspended() bool { return d == RenderSuspended }

func (d RenderDemand) String() string {
	switch d {
	case RenderSuspended:
		return "suspended"
	case RenderCaptureOnly:
		return "capture-only"
	case RenderDisplayed:
		return "displayed"
	}
	return "unknown"
}
