package ports

import (
	"time"

	"github.com/bnema/neferwl/internal/domain"
)

// ControlRequest carries control adapter → core requests.
// Reply must have capacity ≥1; core never blocks on it.
type ControlRequest interface{ controlRequest() }

// ControlDo runs a catalog action and observes its completion.
type ControlDo struct {
	Action string
	// Target and TargetID select a mapped window by mark or ID. Set at
	// most one; if neither is set, the action is untargeted.
	Target   string
	TargetID domain.WindowID
	Wait     domain.WaitLevel
	Until    *domain.Until
	Timeout  time.Duration
	Shots    []domain.ShotRequest
	Caps     domain.Caps
	// Conn identifies the requesting connection for ControlClosed; 0 is
	// unknown and never matches.
	Conn  uint64
	Reply chan<- ControlReply
}

func (ControlDo) controlRequest() {}

// ControlInject sends events through the core input path and observes completion.
type ControlInject struct {
	// Admission, when nonnil, must have capacity >=1. Core answers exactly once
	// after upfront validation, before executing events; completion remains on Reply.
	Admission chan<- ControlAdmission
	Shots     []domain.ShotRequest
	Events    []InputEvent
	Wait      domain.WaitLevel
	Until     *domain.Until
	Timeout   time.Duration
	Caps      domain.Caps
	// Conn identifies the requesting connection (see ControlDo.Conn).
	Conn  uint64
	Reply chan<- ControlReply
}

func (ControlInject) controlRequest() {}

// ControlAdmission separates upfront refusal from later execution/completion.
// Empty Err means admitted, even if execution is later interrupted by security.
type ControlAdmission struct{ Err string }

func (ControlAdmission) controlAdmission() {}

var _ interface{ controlAdmission() } = ControlAdmission{}

// ControlQuery reads the requested state.
type ControlQuery struct {
	What  string
	Caps  domain.Caps
	Reply chan<- ControlReply
}

func (ControlQuery) controlRequest() {}

// ControlReply carries completion and partial results, including on timeout.
// Shots contains output-specific presented scene sequences, not pixel data.
// Core performs no capture I/O: the adapter issues CaptureRequests using each
// returned MinSeq and reads their pixels. On timeout only presented outputs
// have Shots.
type ControlReply struct {
	// Err is empty on success; ControlErrTimeout reports a wait that ended
	// before its condition, with the partial results below.
	Err  string
	Done domain.WaitLevel
	// Rev numbers the published state State equals; 0 when the reply
	// carries no state.
	Rev   uint64
	State domain.State
	Diff  domain.StateDiff
	Late  []domain.WindowID
	Shots []domain.ShotRequest
}

func (ControlReply) controlReply() {}

// ControlReply implements its seal so the method counts as used.
var _ interface{ controlReply() } = ControlReply{}

// Control error codes describe rejected requests.
const (
	ControlErrUnknownCommand = "unknown-command"
	ControlErrBadRequest     = "bad-request"
	ControlErrLocked         = "locked"
	// ControlErrBusy: too many control requests are already waiting.
	ControlErrBusy          = "busy"
	ControlErrForbidden     = "forbidden"
	ControlErrCaptureFailed = "capture-failed"
	// ControlErrTimeout: the completion condition was not reached in time;
	// the reply still carries the partial results.
	ControlErrTimeout = "timeout"
	// ControlErrNoTarget: no window in state.windows matches the target mark or ID.
	ControlErrNoTarget = "no-target"
)

// ControlCapture starts or stops continuous frame capture. Empty Outputs
// selects every current output; Dir must be absolute to start and is empty to
// stop. Core answers a refusal on Reply itself, else hands the resolved plan to
// the backend, which answers on Reply. Reply must have capacity one.
type ControlCapture struct {
	Outputs   []string
	Dir       string
	Raw, Stop bool
	Caps      domain.Caps
	Reply     chan<- ContinuousCaptureResult
}

func (ControlCapture) controlRequest() {}

// ControlOutput changes the runtime-only virtual output desired set.
type ControlOutput struct {
	Name string
	Mode domain.OutputMode
	// EDIDID is the monitor identity of an added output; "" for none.
	EDIDID string
	Remove bool
	Caps   domain.Caps
	// Conn identifies the requesting connection (see ControlDo.Conn).
	Conn  uint64
	Reply chan<- ControlReply
}

func (ControlOutput) controlRequest() {}

// ControlClosed tells core a control connection is gone: its pending waits
// end without a reply. Conn 0 matches nothing.
type ControlClosed struct{ Conn uint64 }

func (ControlClosed) controlRequest() {}
