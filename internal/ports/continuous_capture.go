package ports

// ContinuousTarget is one output's frame writer change: Dir is where its
// frames go (unused when stopping).
type ContinuousTarget struct{ Output, Dir string }

func (ContinuousTarget) continuousTarget() {}

// ContinuousCaptureRequest is core's resolved plan for owner-local frame
// writers: every target is a live output and every Dir is absolute. Reply
// must have capacity one; the backend acknowledges the whole plan once.
type ContinuousCaptureRequest struct {
	// Dir is the requested directory, echoed in a start's reply; empty to stop.
	Dir       string
	Targets   []ContinuousTarget
	Raw, Stop bool
	Reply     chan<- ContinuousCaptureResult
}

func (ContinuousCaptureRequest) continuousCaptureRequest() {}

// ContinuousCaptureResult acknowledges writer changes: Dir is the requested
// directory of the recording started or stopped (empty on a failed
// stop, or when nothing was still recording or the stopped outputs had
// different ones), Err a control error
// code (empty on success).
type ContinuousCaptureResult struct{ Dir, Err string }

func (ContinuousCaptureResult) continuousCaptureResult() {}

// OutputContinuous is one output owner's writer change (backend → output).
// Base is the directory the whole request asked for, which Dir is in; a stop
// acknowledges with the Base its recording started with.
type OutputContinuous struct {
	Base      string
	Dir       string
	Raw, Stop bool
	Reply     chan<- ContinuousCaptureResult
}

func (OutputContinuous) outputContinuous() {}

var _ interface{ continuousCaptureRequest() } = ContinuousCaptureRequest{}
var _ interface{ continuousCaptureResult() } = ContinuousCaptureResult{}
var _ interface{ outputContinuous() } = OutputContinuous{}
var _ interface{ continuousTarget() } = ContinuousTarget{}
