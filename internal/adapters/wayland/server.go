package wayland

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/zerowrap"
	"github.com/bnema/go-wayland-bindings/server/fractionalscale"
	"github.com/bnema/go-wayland-bindings/server/inputtimestamps"
	"github.com/bnema/go-wayland-bindings/server/relativepointer"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/adapters/wayland/sessionlock"
	"github.com/bnema/neferwl/internal/adapters/wayland/xwm"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// Options configures the server. Outputs is the initial layout; core
// replaces it with ports.SetOutputs.
type Options struct {
	RuntimeDir string
	// X11Clients classifies client PIDs as X11 satellite processes.
	// Nil means no client is X11.
	X11Clients ports.X11Clients
	Outputs    domain.Layout
	// DMABuf is what the renderer imports; empty disables linux-dmabuf.
	DMABuf domain.DMABufSupport
	// CaptureDMABuf are the dmabuf formats and modifiers captures can be
	// written into (ports.RenderDevice.CaptureFormats); with linux-dmabuf,
	// wlr-screencopy v3 offers them. Empty: SHM captures only.
	CaptureDMABuf []domain.DMABufFormat
	// SyncobjNode is the render node (/dev/dri/renderD*) timeline
	// syncobjs are imported on; empty or without timeline support, no
	// explicit sync is offered.
	SyncobjNode             string
	Keymap                  string
	RepeatRate, RepeatDelay int
	// Clock runs idle notification timers and dates permission checks; nil
	// is the system clock.
	Clock ports.Clock
	// Security is display-owned protection control. Nil leaves session-lock
	// unadvertised; independent protocol tests remain unlocked.
	Security ports.SessionSecurityController
	// WorkspaceIDs names workspaces (ext-workspace id); nil draws a fresh
	// launch prefix. The state file must share the one of the session.
	WorkspaceIDs *workspaceid.IDs
	// Permissions grants the gated protocols (screen capture...) to listed
	// executables (permission.go); nil grants nothing. The caller keeps it
	// current (permissions.Store.Run).
	Permissions *permissions.Store
	// AllowAll skips permission-store checks in throwaway sessions. Sandboxed
	// clients still cannot see or use privileged protocols, and protected
	// sessions still refuse capture.
	AllowAll bool
	// Denials receives a refused cap of a known executable, once per client,
	// never blocking (dropped when full); nil reports nothing.
	Denials chan<- domain.PermissionDenial
	// Casts receives the screencast events and inventory (screencast.go);
	// nil serves no casts (Channels.CastCommands is not read).
	Casts ports.CastSink
	// Xwayland is what the built-in XWM publishes to X11 clients
	// (XSETTINGS, root cursor); the zero value publishes nothing.
	Xwayland domain.XwaylandSettings
	// LogDamage logs the damage of every fresh client commit at debug level
	// (--debug=wayland-damage).
	LogDamage bool
	// syncDev replaces the render node's syncobj interface (tests).
	syncDev syncobjDevice
	// peer replaces the peer executable lookup (tests).
	peer peerExe
}

// Channels carries client notifications and commands. Events may be unbuffered.
type Channels struct {
	// SecurityChanges requests ordered backend protection/release. The
	// backend echoes actual inventory/proofs/barriers on SecurityEvents.
	SecurityChanges chan<- domain.SecurityState
	SecurityEvents  <-chan ports.SecurityBackendEvent
	LeaseRequests   chan<- ports.LeaseMessage
	LeaseEvents     <-chan ports.LeaseMessage
	Events          chan<- ports.ClientEvent
	Commands        <-chan ports.ClientCommand
	Workspaces      <-chan domain.Workspaces
	// Cursors receives the cursor the client under the pointer asks for.
	Cursors chan<- domain.CursorChange
	// Captures carries accepted capture requests, never blocking. Each
	// accepted request holds one of ports.MaxCaptureInflight credits until its
	// CaptureDone arrives on Captured, whether or not the client is still
	// there; the backend must complete every request it takes. In production
	// both channels have capacity >= ports.MaxCaptureInflight, so replies
	// never block the backend; standalone tests may use smaller channels.
	Captures chan<- domain.CaptureRequest
	Captured <-chan domain.CaptureDone
	// CastCommands carries the screencast adapter's commands (domain.CastCommand);
	// they are applied in order on the display goroutine. Nil serves no casts.
	CastCommands <-chan domain.CastCommand
	// OutputFormats are the outputs' direct scanout formats, offered in
	// dmabuf feedback to fullscreen surfaces.
	OutputFormats <-chan domain.OutputFormats
	OutputHeads   <-chan domain.OutputHeads
	OutputApply   chan<- domain.OutputApply
	OutputApplied <-chan domain.OutputApplied
	// IdleInhibited reports whether D-Bus clients (org.freedesktop.ScreenSaver)
	// inhibit idle; while true, it holds idle notifications like an inhibitor
	// surface does.
	IdleInhibited <-chan bool
	// IdleActivity carries D-Bus SimulateUserActivity calls: idle
	// notifications resume and restart as on input.
	IdleActivity <-chan struct{}
}

type Server struct {
	// clientLives holds the teardown mark of each client that owns a
	// toplevel (xdg.go clientLife).
	clientLives map[server.Client]*clientLife
	// wireTraces keep each client's last messages to explain a disconnect;
	// wireDying holds clients whose destruction is in progress
	// (wiretrace.go).
	wireTraces map[server.Client]*wireTrace
	wireDying  map[server.Client]struct{}
	// wireTracing is false when the log level hides warnings.
	wireTracing bool

	processes          *peerexe.Processes
	knownProc          map[domain.WindowID][]domain.ProcNode
	x11Client          ports.X11Clients
	security           ports.SessionSecurity
	securityController ports.SessionSecurityController
	securityPending    []domain.SecurityState // display-owned ordered backend outbox
	securityWake       chan struct{}
	sessionLock        *sessionLock
	lockReadiness      sessionlock.Readiness
	lockSurfaces       map[domain.WindowID]*lockSurface
	leaseDevices       map[string]*leaseDevice
	pendingLeases      map[uint64]*leaseObject
	pendingLeaseCards  map[uint64]string
	activeLeases       map[leaseKey]*leaseObject
	leaseMu            sync.Mutex // only the outbound lease queue; never window state
	leaseOut           []ports.LeaseMessage
	leaseReady         chan struct{}
	nextLeaseID        uint64
	nextCapture        uint64
	captureReplies     map[uint64]func(domain.CaptureDone)
	// capturedRing hands backend replies to the display goroutine
	// (forwardCaptured); the display goroutine applies them in order.
	capturedRing *postRing[domain.CaptureDone]
	// captureInflight counts accepted captures until the backend completes
	// them, independent of client resources; only the display loop touches it.
	captureInflight map[uint64]struct{}
	captureSources  map[*server.Resource]*captureSource
	captureSessions map[*captureSession]struct{}
	// sessionsByID are the sessions registered with core (imagecopy.go);
	// excl is the one live exclusion (exclusion.go); ownUID the compositor's.
	sessionsByID map[uint64]*captureSession
	// Screencast (screencast.go): casts by the adapter's ID and by the ID
	// core knows them by; castRing carries the adapter's commands to the
	// display goroutine; the castInv fields coalesce inventory publication.
	casts        ports.CastSink
	castSessions map[uint64]*castSession
	castByCore   map[uint64]*castSession
	castRing     *postRing[domain.CastCommand]
	// commands carries core's client commands to the display goroutine.
	commands            *postRing[queuedCommand]
	commandStats        commandStats
	surfaceStatsPending atomic.Bool
	castInvFn           func()
	castInvPosted       bool
	castInvSent         bool
	castInvLast         domain.CastInventory
	nextSession         uint64
	excl                *exclusion
	ownUID              uint32
	// permissions, peer and peers decide mayUse (permission.go): peers
	// keeps each client's pidfd until it is destroyed; denials reports
	// refusals. permissionWatchers revalidate long-lived grants after a
	// policy change (onPermissionsChanged); display goroutine only.
	allowAll               bool // immutable after New
	permissions            *permissions.Store
	denials                chan<- domain.PermissionDenial
	peer                   peerExe
	peers                  map[server.Client]*peerID
	permissionWatchers     []func()
	pendingGrants          map[*pendingGrant]struct{} // refused objects waiting for a grant
	quietDenials           bool                       // checks neither log nor report refusals
	permissionGeneration   uint64
	permissionPass         uint64          // nonzero while watchers are running
	permissionTarget       server.Client   // zero for a policy-wide pass
	permissionsWake        syscall.RawConn // immutable after New; pins the fd across concurrent close
	permissionsWakeWrite   func(uintptr)   // bound once before publication
	permissionsWakeClosing atomic.Bool
	// noPidfdWarned: the missing SO_PEERPIDFD is logged once.
	noPidfdWarned bool
	// Keymap bytes held by waiting virtual keyboards, per client and in
	// all (holdKeymap).
	heldKeymap  map[server.Client]int
	heldKeymaps int
	// sandboxed are the clients that connected through a security context
	// (securitycontext.go); display goroutine only. securityStop is
	// written once at shutdown to end the listeners, securityWG waits for
	// them, securityLive counts them.
	sandboxed    map[server.Client]*sandbox
	securityStop int
	securityWG   sync.WaitGroup
	securityLive atomic.Int32

	// nextVirtualPointer numbers virtual pointer devices (virtualpointer.go).
	nextVirtualPointer domain.InputDeviceID
	// Test seams, nil in production, set and read on the display goroutine:
	// securityCreated receives the client whose security context was created;
	// securityDone, captured by each listener at commit, is signalled when that
	// listener goroutine has exited and closed its descriptors. Sends never
	// block.
	securityCreated       chan<- server.Client
	securityDone          chan<- struct{}
	display               *server.Display
	env                   procEnv
	name                  string
	cleanup               func()
	log                   zerowrap.Logger
	creatingPrivateOutput bool
	// Retired private globals remain bindable until libwayland destroys the display.
	retiredPrivateOutputs map[*server.Global]struct{}
	logDamage             bool
	channels              Channels
	xwayland              xwaylandClient
	xwm                   *xwm.XWM
	x11Slots              map[xwm.Slot]*window
	xdgPublic, xdgPrivate *server.Global
	// awaiting holds frame callbacks by output name, due at its next
	// frame (frameDue, or its page flip).
	awaiting    map[string][]*wayland.Callback
	frameOwners map[*wayland.Callback]*surface
	frameDue    map[string]time.Time
	// paceFD is the pace deadline timerfd, armed by ticks on the display
	// goroutine (paceReady: registered with the display loop);
	// paceDepth/paceDirty defer wakePacer inside a commit or tick (display
	// goroutine only). paceSignal coalesces posted ticks (paceSignalFn).
	paceFD     int
	paceReady  bool
	paceWarned bool // a pace timer failure was logged (once)
	// paceArmed: the timerfd is armed for paceDeadline (display goroutine
	// only); armPace and stopPace skip a syscall that would change nothing.
	paceArmed    bool
	paceDeadline time.Time
	paceSignal   atomic.Bool
	paceSignalFn func()
	paceDepth    int
	paceDirty    bool
	// sink receives the outputs' reports (presented.go).
	sink *presentSink
	// framePeriods is the tick's scratch (display goroutine only).
	framePeriods map[string]time.Duration
	// frameFire is dueFrames' result slice, reused across ticks.
	frameFire []string
	started   time.Time
	// fifoSurfaces have a fifo barrier or queued commits (fifo.go);
	// lastFlip is each output's latest page flip.
	fifoSurfaces        map[*surface]struct{}
	applyingGraph       bool
	graphDrawn          bool
	graphFeedback       []graphFeedback
	readinessGeneration uint64
	lastFlip            map[string]time.Time
	// tokens are the issued xdg-activation tokens (activation.go).
	tokens map[string]activationToken
	// foreignExports are the live xdg-foreign handles (foreign.go).
	foreignExports map[string]*foreignExport
	surfaces       map[*server.Resource]*surface
	// surfaceByIdentity finds a surface by its identity (xwayland_shell_v1
	// pairing); kept with surfaces.
	surfaceByIdentity map[uint64]*surface
	buffers           map[*server.Resource]clientBuffer
	dmabuf            *dmabufGlobal
	captureDMABuf     []domain.DMABufFormat
	// hdrOutputs records confirmed DRM modesets; absent outputs are SDR.
	hdrOutputs        map[string]domain.OutputHDR
	colorID           uint64
	colorIdentity     map[string]uint64
	colorDescriptions map[*server.Resource]colorDescription
	colorOutputs      map[*colorOutput]struct{}
	colorFeedbacks    map[*colorFeedback]struct{}
	serial            uint32
	ctx               context.Context
	windows           map[domain.WindowID]*window
	layers            map[domain.WindowID]*layerSurface
	nextWindow        domain.WindowID
	nextPool          uint64
	nextSurface       uint64
	// seat is the keyboard and pointer state (seat.go).
	seat seatState
	// x11Active is the window core last named X11-active (ports.X11Active).
	x11Active domain.WindowID
	// eventMu protects only the notification queue, not display-owned window state.
	// The event queue is unbounded by design: it grows only if core stops draining
	// Events, which happens only at shutdown (core owns the receiving end). A
	// stalled core is a bug surfaced by ctx cancellation, not a reason to block
	// the display goroutine.
	eventMu    sync.Mutex
	events     []ports.ClientEvent
	eventReady chan struct{}
	// router owns content delivery on the display goroutine.
	router contentRouter
	// flushPosted: a flushLinks is posted and has not started (Return).
	flushPosted  atomic.Bool
	flushLinksFn func()
	// feedbacks wait for the flip that shows their content (presentation.go).
	feedbacks []feedbackWait
	// Explicit sync (syncobj.go): the render node, imported timelines by
	// resource, and the acquire point waiter.
	syncDev          syncobjDevice
	timelines        map[*server.Resource]*timeline
	syncWait         *syncWaiter
	deferredReleases []deferredRelease
	deferredClients  map[server.Client]*deferredClient
	// flips is each output's latest flip (display goroutine).
	flips map[string]domain.FlipInfo
	// inhibitors are the live inhibitor objects (inhibit.go);
	// shortcutWindows and idleWindows what core was told.
	inhibitors                   []*inhibitor
	xgrab                        *xwaylandGrab   // Xwayland keyboard grab (xwaylandgrab.go)
	xgrabbed                     domain.WindowID // window the grab inhibits for
	shortcutWindows, idleWindows map[domain.WindowID]bool
	// busInhibited is the last IdleInhibited value (idle.go).
	busInhibited bool
	// idleNotes and powers are the idle notifications and output power
	// objects (idle.go); outputsOff the outputs core turned off.
	idleNotes         []*idleNotification
	clock             ports.Clock
	stats             windowStats
	powers            []*outputPower
	outputsOff        map[string]bool
	outputs           []*output
	outputManagers    []*outputManager
	workspaceManagers []*workspaceManager
	toplevelManagers  []*toplevelManager
	extToplevelLists  []*extToplevelList
	workspaceSnapshot domain.Workspaces
	workspaceFrames   []*workspaceFrame
	workspaceIDs      *workspaceid.IDs
	outputHeads       domain.OutputHeads
	outputPlaces      domain.Layout
	xsettings         domain.XwaylandSettings
	xspace            xwm.Space // the one layout <-> X mapping, shared with the XWM
	managementSerial  uint32
	nextOutputApply   uint64
	outputReplies     map[uint64]*outputConfiguration
	focusedOutput     string
	fractions         map[*surface]*fractionalscale.WpFractionalScaleV1
	// cursorSurface is the wl_pointer.set_cursor surface in use.
	cursorSurface *surface
	// cursorClient and cursorOverride belong to the display goroutine.
	cursorClient   domain.CursorChange
	cursorOverride string
	// cursorMu guards only the latest cursor change for forwardCursors.
	cursorMu     sync.Mutex
	cursorLatest domain.CursorChange
	cursorQueued bool
	cursorReady  chan struct{}
	// Clipboard and primary selection (clipboard.go).
	selections [2]*clipSource
	xsel       [2]*clipSource // the current X-owned source per kind, if any
	xwmSel     xwmSelection   // the XWM's clipboard side; nil without one
	// Drag and drop (dnd.go): the drag in progress, drops waiting for
	// their finish, and each client's data devices.
	dnd                                         *dndState
	dndDrops                                    []*dndTarget
	dataDevices                                 map[server.Client][]*wayland.DataDevice
	clipDevices                                 []*clipDevice
	dataSources, primarySources, controlSources map[*server.Resource]*clipSource
	// Pointer constraints (constraints.go).
	regions   map[*server.Resource]*region
	relatives map[server.Client][]*relativepointer.ZwpRelativePointerV1
	// gestures are each client's zwp_pointer_gestures_v1 objects (gestures.go).
	gestures    map[server.Client][]*gestureObject
	constraints map[*surface]*constraint
	constraint  *constraint // the active one
	positioners map[*server.Resource]*positioner
	// Text input and input method (textinput.go): activeText is the
	// enabled text input the input method serves.
	textInputs  []*textInput
	activeText  *textInput
	inputMethod *inputMethod
}

func removeItem[T comparable](list []T, v T) []T {
	for i, x := range list {
		if x == v {
			return slices.Delete(list, i, i+1)
		}
	}
	return list
}

func New(opts Options, ch Channels, log zerowrap.Logger) (*Server, error) {
	if opts.RuntimeDir == "" {
		opts.RuntimeDir = os.Getenv("XDG_RUNTIME_DIR")
	}
	if opts.RuntimeDir == "" {
		return nil, fmt.Errorf("XDG_RUNTIME_DIR is empty")
	}
	d, err := server.NewDisplay()
	if err != nil {
		return nil, err
	}
	name, fd, cleanup, err := listen(opts.RuntimeDir, log)
	if err != nil {
		d.Close()
		return nil, err
	}
	if err = d.AddSocketFD(fd); err != nil {
		err = errors.Join(err, unix.Close(fd))
		cleanup()
		d.Close()
		return nil, err
	}
	s := &Server{
		securityWake:       make(chan struct{}, 1),
		processes:          peerexe.NewProcesses(os.DirFS("/proc"), os.Getpid()),
		knownProc:          make(map[domain.WindowID][]domain.ProcNode),
		x11Client:          opts.X11Clients,
		security:           opts.Security,
		securityController: opts.Security,
		display:            d,
		awaiting:           map[string][]*wayland.Callback{},
		frameDue:           map[string]time.Time{},
		env:                linuxProcEnv{},
		name:               name,
		cleanup:            cleanup,
		log:                log,
		logDamage:          opts.LogDamage,
		captureDMABuf:      opts.CaptureDMABuf,
		xsettings:          opts.Xwayland,
		channels:           ch,
		surfaces:           make(map[*server.Resource]*surface),
		surfaceByIdentity:  make(map[uint64]*surface),
		buffers:            make(map[*server.Resource]clientBuffer),
		windows:            make(map[domain.WindowID]*window),
		layers:             make(map[domain.WindowID]*layerSurface),
		x11Slots:           make(map[xwm.Slot]*window),
		nextWindow:         1,
		eventReady:         make(chan struct{}, 1),
		cursorReady:        make(chan struct{}, 1),
		dataSources:        map[*server.Resource]*clipSource{},
		primarySources:     map[*server.Resource]*clipSource{},
		controlSources:     map[*server.Resource]*clipSource{},
		regions:            map[*server.Resource]*region{},
		relatives:          map[server.Client][]*relativepointer.ZwpRelativePointerV1{},
		gestures:           map[server.Client][]*gestureObject{},
		constraints:        map[*surface]*constraint{},
		positioners:        map[*server.Resource]*positioner{},
		seat:               seatState{keymapFD: -1, keyboards: make(map[server.Client][]*wayland.Keyboard), pointers: make(map[server.Client][]*wayland.Pointer), keyStamps: make(map[*server.Resource][]*inputtimestamps.ZwpInputTimestampsV1), pointerStamps: make(map[*server.Resource][]*inputtimestamps.ZwpInputTimestampsV1), enters: make(map[*server.Resource]uint32), repeatRate: opts.RepeatRate, repeatDelay: opts.RepeatDelay},
	}
	// Bound once, before anything can post them (the sync waiter calls
	// signalPacer from its own goroutine as soon as it exists).
	s.paceSignalFn = s.paceSignalled
	s.router = newContentRouter(s, s.release, s.bufferReferenced, func(name string) bool { return s.outputByNameExact(name) != nil })
	s.flushLinksFn = s.flushLinks
	s.sink = newPresentSink(s)
	s.capturedRing = newPostRing(d, capturedRingSize, s.applyCaptured)
	s.casts = opts.Casts
	s.castSessions, s.castByCore = map[uint64]*castSession{}, map[uint64]*castSession{}
	s.castRing = newPostRing(d, castRingSize, s.applyCast)
	s.commands = newCommandRing(d, s.applyQueued)
	s.castInvFn = s.publishCastInventory
	s.leaseDevices = map[string]*leaseDevice{}
	s.pendingLeases = map[uint64]*leaseObject{}
	s.pendingLeaseCards = map[uint64]string{}
	s.activeLeases = map[leaseKey]*leaseObject{}
	s.leaseReady = make(chan struct{}, 1)
	s.workspaceIDs = opts.WorkspaceIDs
	if s.workspaceIDs == nil {
		s.workspaceIDs = workspaceid.New()
	}
	s.clock = opts.Clock
	if s.clock == nil {
		s.clock = clock.System{}
	}
	s.allowAll = opts.AllowAll
	s.permissions, s.denials, s.peer, s.peers = opts.Permissions, opts.Denials, opts.peer, map[server.Client]*peerID{}
	if s.peer == nil {
		s.peer = linuxPeerExe{}
	}
	s.sandboxed, s.securityStop = map[server.Client]*sandbox{}, -1
	s.clientLives = map[server.Client]*clientLife{}
	s.wireTraces, s.wireDying = map[server.Client]*wireTrace{}, map[server.Client]struct{}{}
	s.captureReplies = map[uint64]func(domain.CaptureDone){}
	s.captureInflight = map[uint64]struct{}{}
	s.outputReplies = map[uint64]*outputConfiguration{}
	s.managementSerial = 1
	s.captureSources = map[*server.Resource]*captureSource{}
	s.sessionsByID = map[uint64]*captureSession{}
	s.captureSessions = map[*captureSession]struct{}{}
	s.fractions = map[*surface]*fractionalscale.WpFractionalScaleV1{}
	s.fifoSurfaces, s.lastFlip = map[*surface]struct{}{}, map[string]time.Time{}
	s.flips = map[string]domain.FlipInfo{}
	s.timelines = map[*server.Resource]*timeline{}
	var node *renderNode
	if opts.syncDev != nil {
		s.syncDev = opts.syncDev
		if s.syncWait, err = newSyncWaiter(s.signalPacer); err != nil {
			cleanup()
			d.Close()
			return nil, err
		}
	} else if opts.SyncobjNode != "" {
		if node, err = openSyncobj(opts.SyncobjNode); err != nil {
			log.Info().Err(err).Msg("explicit sync off")
			node = nil
		} else if s.syncWait, err = newSyncWaiter(s.signalPacer); err != nil {
			node.close(log)
			node = nil
		} else {
			s.syncDev = node
		}
	}
	// Implicit dma-buf fences also need this waiter when explicit sync is off.
	if s.syncWait == nil {
		if s.syncWait, err = newSyncWaiter(s.signalPacer); err != nil {
			cleanup()
			d.Close()
			return nil, err
		}
	}
	s.colorIdentity = map[string]uint64{}
	s.colorDescriptions = map[*server.Resource]colorDescription{}
	s.colorOutputs = map[*colorOutput]struct{}{}
	s.colorFeedbacks = map[*colorFeedback]struct{}{}
	s.tokens = map[string]activationToken{}
	s.foreignExports = map[string]*foreignExport{}
	s.syncWait.log = log
	s.syncWait.src, s.syncWait.pace = displayAcquireSource{d}, s.acquireSignalled
	var permissionsWakeFile *os.File
	s.cleanup = func() {
		if permissionsWakeFile != nil {
			s.permissionsWakeClosing.Store(true)
			logging.CloseFile(log, permissionsWakeFile, "permissions wake eventfd")
		}
		if s.paceReady {
			logging.CloseFD(log, s.paceFD, "pace timer")
		}
		if s.securityStop >= 0 {
			logging.CloseFD(log, s.securityStop, "security stop eventfd")
		}
		if s.seat.keymapFD >= 0 {
			logging.CloseFD(log, s.seat.keymapFD, "keymap")
		}
		s.dmabuf.close()
		if s.syncWait != nil {
			s.syncWait.close()
		}
		if node != nil {
			node.close(log)
		}
		cleanup()
	}
	// Run never starts after a failure here: release what it would close.
	abort := func(err error) (*Server, error) {
		s.cleanup()
		s.syncWait.discard()
		d.Close()
		return nil, err
	}
	if opts.Keymap != "" {
		fd, size, e := keymapFile(opts.Keymap)
		if e != nil {
			return abort(e)
		}
		s.seat.keymapFD, s.seat.keymapSize, s.seat.keymapText = fd, size, opts.Keymap
	}
	if s.securityStop, err = unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK); err != nil {
		return abort(err)
	}
	if err = s.openPaceTimer(); err != nil {
		return abort(err)
	}
	if permissionsWakeFile, err = s.openPermissionsWake(); err != nil {
		return abort(err)
	}
	d.SetGlobalFilter(s.globalVisible)
	// Disconnect reports are warnings: below that level, trace nothing.
	if s.wireTracing = s.log.Warn().Enabled(); s.wireTracing {
		if _, err = d.AddProtocolLogger(s.traceWire); err != nil {
			return abort(err)
		}
	}
	if err = registerGlobals(d, opts, s); err != nil {
		return abort(err)
	}
	for _, p := range opts.Outputs {
		s.addOutput(p)
	}
	return s, nil
}

// openPaceTimer creates the pace timerfd and registers it with the display
// loop (before Run, as AddFD requires).
func (s *Server) openPaceTimer() error {
	fd, err := unix.TimerfdCreate(unix.CLOCK_MONOTONIC, unix.TFD_NONBLOCK|unix.TFD_CLOEXEC)
	if err != nil {
		return err
	}
	// libwayland duplicates fd: ours stays open for TimerfdSettime and is
	// closed by cleanup; the source goes with the display.
	if _, err = s.display.AddFD(fd, s.onPaceTimer); err != nil {
		return errors.Join(err, unix.Close(fd))
	}
	s.paceFD, s.paceReady = fd, true
	return nil
}

// openPermissionsWake registers the permissions eventfd before Run, as AddFD requires.
func (s *Server) openPermissionsWake() (*os.File, error) {
	fd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "permissions wake eventfd")
	raw, err := f.SyscallConn()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if _, err = s.display.AddFD(fd, s.onPermissionsWake); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	s.permissionsWake = raw
	s.permissionsWakeWrite = s.signalPermissionsWake
	return f, nil
}

// PermissionsChanged schedules revalidation on the display goroutine. It is
// safe to call from any goroutine, including after the server has stopped.
// Multiple notifications can coalesce; revalidators use the current policy.
func (s *Server) PermissionsChanged() {
	if s.permissionsWake == nil {
		return
	}
	// Control pins the descriptor against close and reuse without waiting for
	// I/O readiness. EAGAIN means the eventfd already has a pending wake.
	err := s.permissionsWake.Control(s.permissionsWakeWrite)
	if err == nil {
		return
	}
	// os.File's RawConn can return the internal poll error directly,
	// without translating it to os.ErrClosed as File operations do.
	if s.permissionsWakeClosing.Load() && (errors.Is(err, os.ErrClosed) || err.Error() == "use of closed file") {
		return
	}
	s.log.Warn().Err(err).Msg("control permissions wake eventfd")
}

// The eventfd write only reads this native-endian payload.
var permissionWakeSignal = binary.NativeEndian.AppendUint64(nil, 1)

func (s *Server) signalPermissionsWake(fd uintptr) {
	s.writePermissionWake(eventfdWriter{}, int(fd), permissionWakeSignal)
}

type permissionWakeWriter interface {
	Write(int, []byte) (int, error)
}

type eventfdWriter struct{}

func (eventfdWriter) Write(fd int, buf []byte) (int, error) { return unix.Write(fd, buf) }

func (s *Server) writePermissionWake(w permissionWakeWriter, fd int, buf []byte) {
	for {
		_, err := w.Write(fd, buf)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN):
			return // Already pending.
		default:
			if err != nil {
				s.log.Warn().Err(err).Msg("write permissions wake eventfd")
			}
			return
		}
	}
}

func (s *Server) onPermissionsWake() {
	_ = s.permissionsWake.Control(func(fd uintptr) {
		var buf [8]byte
		for {
			_, err := unix.Read(int(fd), buf[:])
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil && !errors.Is(err, unix.EAGAIN) {
				s.log.Warn().Err(err).Msg("read permissions wake eventfd")
			}
			break
		}
	})
	s.onPermissionsChanged()
}

func (s *Server) SocketName() string { return s.name }
func (s *Server) Run(ctx context.Context) error {
	defer s.cleanup()
	defer func() {
		for _, device := range s.leaseDevices {
			if device.fd != nil {
				s.closeLeaseFD(device.fd)
			}
		}
	}()
	s.log.Info().Str("socket", s.name).Msg("starting wayland")
	s.started = time.Now()
	s.ctx = ctx
	var wg sync.WaitGroup
	wg.Add(14)
	go func() { defer wg.Done(); s.forwardBackendSecurity(ctx) }()
	go func() { defer wg.Done(); s.forwardSecurityEvents(ctx) }()
	go func() { defer wg.Done(); s.forwardLeases(ctx) }()
	go func() { defer wg.Done(); s.forwardLeaseRequests(ctx) }()
	go func() { defer wg.Done(); s.forwardWorkspaces(ctx) }()
	go func() { defer wg.Done(); s.forward(ctx) }()
	go func() { defer wg.Done(); s.forwardCursors(ctx) }()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.display.Stopped():
				return
			case cmd, ok := <-s.channels.Commands:
				if !ok {
					return
				}
				if ctx.Err() != nil {
					return
				}
				// Never wait for the display goroutine: a busy display only
				// fills the ring, and only then does this goroutine wait.
				if !s.commands.Push(queue(cmd)) {
					return
				}
			}
		}
	}()
	go func() { defer wg.Done(); s.logCommandStats(ctx) }()
	go func() { defer wg.Done(); s.forwardOutputFormats(ctx) }()
	go func() { defer wg.Done(); s.forwardOutputHeads(ctx) }()
	go func() { defer wg.Done(); s.forwardOutputApplied(ctx) }()
	go func() { defer wg.Done(); s.forwardBusIdle(ctx) }()
	go func() { defer wg.Done(); s.forwardCaptured(ctx.Done()) }()
	if s.syncWait != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.syncWait.run(ctx) }()
	}
	if s.casts != nil && s.channels.CastCommands != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.forwardCasts(ctx.Done()) }()
	}
	s.castInventoryChanged()
	err := s.display.Run(ctx)
	// Run has destroyed the display and its withdrawn globals; no bind callback
	// can consult the retired set after this point.
	s.retiredPrivateOutputs = nil
	s.drainDeferredReleases(true)
	s.syncWait.releasePending()
	// The display is gone: only the X connection is left to close.
	if s.xwm != nil {
		s.xwm.CloseConn()
		s.xwm = nil
		s.xwmSel = nil
	}
	s.forgetXwayland()
	s.stopSecurityContexts()
	wg.Wait()
	return err
}

// forwardOutputHeads delivers backend inventory on the display owner goroutine.
func (s *Server) forwardOutputHeads(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.display.Stopped():
			return
		case heads, ok := <-s.channels.OutputHeads:
			if !ok {
				return
			}
			if !s.display.Do(func() { s.setOutputHeads(heads) }) {
				return
			}
		}
	}
}

func (s *Server) forwardOutputApplied(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.display.Stopped():
			return
		case result, ok := <-s.channels.OutputApplied:
			if !ok {
				return
			}
			if !s.display.Do(func() {
				c := s.outputReplies[result.ID]
				delete(s.outputReplies, result.ID)
				if c == nil || !c.res.Alive() {
					return
				}
				if result.Err != nil {
					c.res.SendFailed()
				} else {
					c.res.SendSucceeded()
				}
			}) {
				return
			}
		}
	}
}

// damageHistory is how many contents a window's damage history covers:
// enough for a renderer target a few frames old.
const damageHistory = 4

// damageHistoryCap is the capacity of a history's backing array: one
// allocation serves damageHistoryCap-damageHistory+1 publications.
const damageHistoryCap = 8 * damageHistory

// forwardOutputFormats applies the outputs' scanout formats on the
// display goroutine.
func (s *Server) forwardOutputFormats(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.display.Stopped():
			return
		case f, ok := <-s.channels.OutputFormats:
			if !ok {
				return
			}
			if !s.display.Do(func() {
				s.setOutputHDR(f)
				if s.dmabuf != nil {
					s.dmabuf.setOutputFormats(f)
				}
			}) {
				return
			}
		}
	}
}

func (s *Server) emit(ev ports.ClientEvent) {
	switch v := ev.(type) {
	case ports.WindowMapped:
		if len(v.Proc) != 0 {
			s.knownProc[v.ID] = v.Proc
		}
	case ports.WindowDestroyed:
		delete(s.knownProc, v.ID)
	}

	if unmapped, ok := ev.(ports.WindowUnmapped); ok && unmapped.ID == s.stats.watched {
		s.watchStats(0)
	}
	if s.channels.Events == nil {
		return
	}
	s.eventMu.Lock()
	s.events = append(s.events, ev)
	s.eventMu.Unlock()
	select {
	case s.eventReady <- struct{}{}:
	default:
	}
}

func (s *Server) forward(ctx context.Context) {
	for {
		s.eventMu.Lock()
		if len(s.events) == 0 {
			s.eventMu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-s.eventReady:
				continue
			}
		}
		ev := s.events[0]
		s.events[0] = nil
		s.events = s.events[1:]
		s.eventMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case s.channels.Events <- ev:
		}
	}
}

// emitContent publishes a window's content on the display goroutine: it
// becomes the window's latest content and joins the batch of every attached
// output (contentlink.go).
func (s *Server) emitContent(c domain.SurfaceContent, d damage) {
	c = s.router.publish(c, d)
	s.castCommitted(c.ID)
}

func (s *Server) apply(cmd ports.ClientCommand) {
	if envelope, ok := cmd.(ports.SecurityCommand); ok {
		if routes, ok := envelope.Command.(ports.SetContentRoutes); ok {
			// Core sends routes once: a stale owner epoch must not drop them.
			s.router.setRoutes(routes.Routes)
			return
		}
		if s.security == nil || envelope.State != s.security.Snapshot() {
			return
		}
		cmd = envelope.Command
	} else if s.security != nil && s.security.Snapshot().Generation != 0 {
		// Only input/focus commands require an owner envelope. Config relay
		// also produces SetKeymap and other epoch-independent commands.
		switch cmd.(type) {
		case ports.PointerFocus, ports.PointerMotionTo, ports.PointerButtonTo, ports.PointerAxisTo, ports.GestureBeginTo, ports.GestureUpdateTo, ports.GestureEndTo, ports.FocusWindow, ports.X11Active, ports.ForwardKey, ports.SetModifiers, ports.KeyboardReset, ports.CursorOverride,
			ports.DataDragFocus, ports.DataDragMotion, ports.DataDragDrop, ports.DataDragCancel:
			return
		}
	}
	switch c := cmd.(type) {
	case ports.WatchStats:
		s.watchStats(c.Window)
	case ports.CursorOverride:
		s.setCursorOverride(c.Shape)
	case ports.PointerFocus, ports.PointerMotionTo, ports.PointerButtonTo, ports.PointerAxisTo, ports.GestureBeginTo, ports.GestureUpdateTo, ports.GestureEndTo, ports.SetKeymap, ports.KeyboardReset, ports.FocusWindow, ports.ForwardKey, ports.SetModifiers:
		s.applyInput(c)
	case ports.DataDragFocus, ports.DataDragMotion, ports.DataDragDrop, ports.DataDragCancel:
		s.applyDrag(c)
	case ports.ConfigurePopup:
		if w := s.windows[c.ID]; w != nil && w.popup != nil {
			w.popup.configure(c)
		}
	case ports.ClosePopup:
		if w := s.windows[c.ID]; w != nil && w.popup != nil {
			w.popup.dismiss()
		}
	case ports.PlaceWindow:
		s.x11Place(c)
	case ports.ConfigureWindow:
		w := s.windows[c.ID]
		if w == nil || !w.toplevelAlive() || !w.alive() {
			s.log.Debug().Uint64("id", uint64(c.ID)).Msg("configure missing window")
			return
		}
		if w.xdg != nil && !w.mapped && w.gen > 0 {
			// A configure core sent before the unmap reached it: the
			// next mapping starts from the bootstrap configure.
			s.log.Debug().Uint64("id", uint64(c.ID)).Msg("configure unmapped window")
			return
		}
		s.log.Info().Uint64("id", uint64(c.ID)).Int("w", c.Width).Int("h", c.Height).Bool("fullscreen", c.Fullscreen).Bool("activated", c.Activated).Stringer("demand", c.Demand).Msg("configure")
		// Callbacks move when the tree stops or starts being throttled or
		// displayed.
		visibilityChanged := w.hasLast && w.last.Demand != c.Demand
		scanoutChanged := !w.hasLast || w.last.Fullscreen != c.Fullscreen || w.last.Output != c.Output || w.last.Demand.Displayed() != c.Demand.Displayed()
		w.last, w.hasLast, w.lastGen = c, true, w.gen
		if visibilityChanged {
			s.relocateCallbacks(w.surf())
			s.dropFeedbacks(time.Now())
			s.wakePacer() // reconsider FIFO barriers at the new period
		}
		w.sendConfigure()
		s.syncKeyboardGrab()
		s.toplevelChanged(w)
		if scanoutChanged && w.surf() != nil {
			s.dmabuf.resendSurface(w.surf())
		}
		if surf := w.surf(); surf != nil && c.Output != "" {
			surf.sendTreeScale()
		}
		// Color preference follows core's configured output independently of
		// scanout eligibility, including the first assignment.
		s.notifyColorFeedback()
	case ports.SetContentRoutes:
		s.router.setRoutes(c.Routes)
	case ports.SetOutputs:
		s.setOutputs(c)
		off := map[string]bool{}
		for _, name := range c.Off {
			off[name] = true
		}
		s.setOutputsOff(off)
		// Acknowledge only when every wl_output global exists, so clients
		// started from now on can bind them. A missing one (AddGlobal failed,
		// logged) holds automatic terminals back rather than start them with
		// no monitor; a later layout that adds it acknowledges again.
		for _, p := range c.Outputs {
			if s.outputByNameExact(p.Info.Name) == nil {
				return
			}
		}
		s.emit(ports.OutputsApplied{Serial: c.Serial})
	case ports.CaptureSessionState:
		s.captureState(c)
	case ports.UserActivity:
		s.userActivity()
	case ports.ShortcutsInhibitState:
		s.setShortcutsInhibit(c)
	case ports.X11Active:
		s.x11Focus(c.ID)
	case ports.CloseWindow:
		w := s.windows[c.ID]
		if w == nil || !w.toplevelAlive() {
			s.log.Debug().Uint64("id", uint64(c.ID)).Msg("close missing window")
			return
		}
		w.sendClose()
	}
}
