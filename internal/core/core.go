package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bnema/neferwl/internal/core/layout"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

var ErrQuit = errors.New("quit requested")

var errSecurityChanged = errors.New("security epoch changed during input")

// Channels connects the owner to adapters. Scenes must have capacity 1: core is
// its only sender and may drain a stale set; consumers only receive. Each
// send holds one scene per output.
type Channels struct {
	// Control carries owner-serialized control requests; nil disables control.
	RuntimeOutputs chan<- ports.OutputRuntimeRequest
	// Continuous carries resolved continuous capture plans to the backend;
	// nil refuses ControlCapture.
	Continuous chan<- ports.ContinuousCaptureRequest
	Control    <-chan ports.ControlRequest
	Client     <-chan ports.ClientEvent // with Commands and Options.Terminal, must carry OutputsApplied: automatic terminals wait for it
	Input      <-chan ports.InputEvent
	Output     <-chan ports.OutputEvent
	Config     <-chan domain.ConfigChanged
	Commands   chan<- ports.ClientCommand
	Spawn      chan<- domain.SpawnRequest
	Scenes     chan []domain.Scene
	// Layouts, when set, receives the output layout whenever it changes,
	// latest first (capacity 1, drained like Scenes). Input and cursors use it.
	Layouts chan domain.Layout
	// Constraints, when set, receives the active pointer constraint in
	// global logical coordinates whenever it changes (capacity 1, drained
	// like Scenes). Input applies it to the pointer.
	Constraints  chan domain.PointerConstraint
	ConfigErrors chan<- error
	// State, when set, receives a snapshot for scripts whenever it changes,
	// latest first (capacity 1, drained like Scenes).
	State      chan domain.State
	Workspaces chan domain.Workspaces
	// Scales, when set, receives each scale a scale bind sets, to persist it.
	// Core does not wait: a full channel drops the change.
	Scales chan<- domain.ScaleChanged
	// Binds, when set, receives a record of each action input runs and of
	// each seat input reset, for the debug log. Core does not wait: a full
	// channel drops the record.
	Binds chan<- domain.InputTrace
	// Placements carries best-effort first-map diagnostics; core never blocks.
	Placements chan<- domain.PlacementTrace
	// Frames, when set, carries presented scene sequences. For a running
	// slide, each report advances it one step; idle reports only record the
	// sequence. Without frame reports slides move on a timer.
	Frames <-chan domain.OutputFrame
	// HintScans, when set, receives the scan request of each hint action
	// (capacity 1; core never waits: a full channel cancels the hint).
	// Hints carries the results back. With HintScans nil the hint action
	// does nothing.
	HintScans chan<- domain.HintScanRequest
	Hints     <-chan domain.HintScanResult
}

// Options are the services and policy core is constructed with.
type Options struct {
	// Security is the defensive session gate; nil preserves standalone operation.
	Security ports.SessionSecurity
	// Clock supplies every core timestamp and timer; it is required.
	Clock ports.Clock
	// Tokens supplies unique spawn placement tokens; it is required.
	Tokens ports.TokenSource
	// Terminal enables automatic terminal opening according to terminal.auto-open.
	Terminal bool
	// HintDisabled, when set, is called the first time the hint action runs
	// without a scanner (hint mode off). It must not block.
	HintDisabled func()
	// PlaceVirtuals lays unplaced virtual outputs out like physical ones
	// instead of isolating them (server mode). The zero value isolates.
	PlaceVirtuals bool
}

type binding struct {
	mods domain.Mods
	key  string
}
type Core struct {
	// routeHigh is the highest route generation issued to any screen.
	routeHigh        uint64
	runtimeWake      chan struct{}
	controlWaits     []controlWait
	outputWaits      []outputWait
	waitState        domain.State      // evalWaits scratch for Until predicates
	waitSeqs         map[string]uint64 // evalWaits scratch
	controlWaitTimer ports.Timer
	controlWaitC     <-chan time.Time
	presented        map[string]uint64 // highest presented scene sequence per output
	lineage          lineage
	placementPath    string
	hdrCaps          map[string]domain.OutputHDRCaps
	osd              osd
	help             help
	// overviewReal is publish's scratch map of the real layouts under an open overview.
	overviewReal map[WindowID]Placement
	// realBuf backs the layout read through at once by publish (each
	// workspace while overviewReal is filled) and by state(); never retained.
	realBuf             []Placement
	scratch             publishScratch
	security            domain.SecurityState
	lock                lockState
	inputKeys           map[string]bool
	inputActive         bool
	startup             [][]string
	nextWorkspaceID     uint64
	ch                  Channels
	opts                Options
	cfg                 domain.Config
	screens             []*screen
	focusScreen         int
	// stash is the session stash in global scope (stash_scope.go), lent to
	// stashLendee, the current workspace of the holder screen stashHolder
	// (a screen name; empty or gone falls back to the focused screen).
	stash       Stash
	stashLendee *Workspace
	stashHolder string
	inputNames          map[domain.InputDeviceID]string
	activeInputOutput   string
	lastInputBound      bool
	inputBindings       bool
	titleHistories      map[WindowID]*titleRuleHistory
	activePointerDevice domain.InputDeviceID
	lastUnboundOutput   string
	// offGone names outputs unplugged while turned off: a display that
	// reconnects from deep sleep comes back off, until the next input.
	offGone        map[string]bool
	// twins holds the EDID fingerprints two connected physical screens have
	// shared this session (noteTwins); never cleared.
	twins map[twinKey]bool
	// settleMoves is settleGuests' scratch.
	settleMoves []guestMove
	binds          map[binding]Action
	// weakBind is the default help bind (Config.Help.DefaultBind): it
	// yields to a bind or a "none" (unbound) on the key event's unshifted
	// or physical key. ok is false without one.
	weakBind struct {
		b  binding
		ok bool
	}
	unbound map[binding]bool
	modes          map[string]map[binding]Action // bind tables of declared modes
	mode           string                        // active bind mode, "" for default
	pressed        map[string]bool
	configures     configures
	pointer        WindowID
	hover          pendingHover
	dragHover      dragHover
	// dropWarned holds the drop axis warnings sent since the last change
	// of the drop config (sendDropWarnings).
	dropWarned map[string]bool
	hoverLocked    bool     // a non-pointer focus change holds hover focus
	hoverLock      WindowID // hover target the hold ignores: the window under the cursor, retargeted when layout changes what lies there
	focusByPointer bool     // set while focusPointer publishes, so syncFocus does not arm the hold
	grab           WindowID
	buttons        map[uint32]bool
	virtualButtons map[virtualButton]bool // admitted virtual presses, never global button ownership
	placed         map[WindowID]Rect
	// drag is the pointer drag in progress (drag.go); swallow holds the
	// buttons whose release no client must see. mods are the modifiers
	// held, cmdMod the one keyboard.cmd names. lastButton is the latest
	// press a client saw, the one xdg_toplevel.move's serial names.
	drag            *dragState
	pgrab           pointerGrab
	lastBorderClick struct {
		at time.Duration
		ws *Workspace
		b  Border
	}
	// dataDrag is the client data drag in progress (datadrag.go).
	dataDrag         *dataDragState
	swallow          map[uint32]bool
	lastButton       uint32
	mods             domain.Mods
	cmdMod           domain.Mods
	cursorX, cursorY float64 // global, logical
	pointerOutput    string  // output under the pointer at the last motion
	// bindCombo and bindSource describe what triggers the next runBind, for
	// its trace.
	bindCombo  string
	bindSource domain.BindSource
	// constrained is the constraint wayland activated; constraint is it
	// resolved to global coordinates, as last sent to input.
	constrained ports.PointerConstrained
	constraint  domain.PointerConstraint
	seq         uint64
	// layerChanged is set once layer state arrives from wayland.
	layerChanged bool
	sent         sentCache
	specs        []NamedWorkspace
	slots        map[slotKey]*slotState
	rules        []rule
	placement    spawnPlacement
	// toSpawn holds slots to start; Run sends them (apply has no context).
	toSpawn               []slotKey
	firstTerminalResolved bool
	windows               windowRegistry
	// popups are the placed xdg_popups; popupOrder stacks them, oldest first.
	popups     map[WindowID]*popupState
	popupOrder []WindowID
	// unmanaged are the mapped override-redirect windows, unmanagedOrder
	// stacks them, bottom to top (unmanaged.go).
	unmanaged      map[WindowID]*unmanagedState
	unmanagedOrder []WindowID
	keyboard       keyboard
	// x11 is the X11-active window (x11active.go).
	x11 x11Active
	// activity is when core last told wayland about user input
	// (ports.UserActivity), sent at most once per ActivityInterval.
	activity time.Time
	// swipe is the touchpad swipe in progress. frameC fires when no page
	// flip came in time to move a running slide; nil when not armed. It is
	// the channel of frameTimer, made once and reset per frame: an
	// animation frame allocates no timer.
	swipe *swipeGesture
	// gesture is the touchpad gesture forwarded to a client
	// (clientgesture.go).
	gesture clientGesture
	// ping carries watchdog probes (Ping); Run answers each one.
	ping chan chan struct{}
	// out queues the commands for c.ch.Commands; Run's sender drains it.
	out        outbox
	frameC     <-chan time.Time
	frameTimer ports.Timer
	// shots is the snapshot of what the screens show before an action
	// (transition.go), reused by every action.
	shots []viewShot
	// motionTime is the time of the last pointer motion; pointerAt is the
	// last position sent in the pointer's window.
	motionTime time.Duration
	pointerAt  [2]float64
	// capt is the capture state (capture.go, capindicator.go).
	capt              captureState
	flash             focusFlash
	positionHintTimer positionHintTimer
	// hint is keyboard hint mode (hint.go).
	hint hintState
	// keyState is the real modifier state of the latest key event, swallowed
	// keys included.
	keyState domain.ModState
	// synthetic is set while a hint click runs through the pointer handlers:
	// compositor modifier+button actions (window drag) do not apply to it.
	synthetic bool
	// switcher is the column switcher in progress: the screen it is on and
	// the timer that shows its cards (switcher.go).
	switcher struct {
		sc        *screen
		timerC    <-chan time.Time
		timerStop func() bool
	}
	// repeat is the held key that repeats a move (repeat.go); repeatC its
	// timer's channel, nil when no key repeats.
	repeat  keyRepeat
	repeatC <-chan time.Time
}

// publishScratch is where publishState and publishWorkspaces build their
// snapshots each publish: owner goroutine storage, never sent (a snapshot
// is copied out of it when it changed).
type publishScratch struct {
	state      domain.State
	workspaces domain.Workspaces
	shown      map[WindowID]bool
	ids        []WindowID
	rects      []Rect
	rows       []Rect
	layout     domain.Layout
}

// sentCache is what core last sent to wayland and on its latest-only
// channels; an unchanged value is not sent again.
type sentCache struct {
	outputs ports.SetOutputs
	// outputsSerial numbers the layouts sent; outputsApplied is the last one
	// wayland acknowledged. outputsEpoch is the security epoch the latest
	// layout was queued under: wayland drops it once that epoch is gone.
	outputsSerial  uint64
	outputsApplied uint64
	outputsEpoch   domain.SecurityState
	state          domain.State
	workspaces     domain.Workspaces
}

func keyName(s string) string {
	if len(s) == 1 && unicode.IsLetter(rune(s[0])) {
		return strings.ToLower(s)
	}
	return s
}
func parseBind(s, cmd string) (binding, error) {
	parts := strings.Split(s, "+")
	b := binding{key: keyName(parts[len(parts)-1])}
	if b.key == "" {
		return b, fmt.Errorf("invalid bind %q", s)
	}
	for _, p := range parts[:len(parts)-1] {
		var m domain.Mods
		switch p {
		case "Cmd":
			switch cmd {
			case "super":
				m = domain.ModSuper
			case "alt":
				m = domain.ModAlt
			case "ctrl":
				m = domain.ModCtrl
			}
		case "Shift":
			m = domain.ModShift
		case "Ctrl":
			m = domain.ModCtrl
		case "Alt":
			m = domain.ModAlt
		case "Super":
			m = domain.ModSuper
		}
		if m == 0 || b.mods&m != 0 {
			return b, fmt.Errorf("invalid bind %q", s)
		}
		b.mods |= m
	}
	return b, nil
}

// bindTable parses one table of combo → action chain.
func bindTable(table map[string]string, cfg domain.Config) (map[binding]Action, error) {
	binds := map[binding]Action{}
	for combo, a := range table {
		b, e := parseBind(combo, cfg.Keyboard.CmdKey)
		if e != nil {
			return nil, e
		}
		if _, ok := binds[b]; ok {
			return nil, fmt.Errorf("duplicate bind %q", combo)
		}
		segments := domain.SplitActions(a)
		if len(segments) == 0 {
			return nil, fmt.Errorf("invalid action %q", a)
		}
		for _, seg := range segments {
			if e := validAction(Action(seg), cfg.Modes); e != nil {
				return nil, e
			}
		}
		if e := chainOrder(segments); e != nil {
			return nil, e
		}
		binds[b] = Action(strings.Join(segments, "; "))
	}
	return binds, nil
}

// validAction reports whether a is a single bind action core can run;
// "mode X" needs X to be default or one of modes.
func validAction(a Action, modes map[string]map[string]string) error {
	if name, ok := ModeArg(a); ok {
		if _, declared := modes[name]; name != "default" && !declared {
			return fmt.Errorf("invalid action %q: no mode %q", a, name)
		}
		return nil
	}
	if _, _, _, ok := MarkArg(a); ok {
		return nil
	}
	if _, _, ok := SpawnCommands(a); ok {
		return nil
	}
	if _, _, ok := StashCommands(a); ok {
		return nil
	}
	if a == ActionScaleUp || a == ActionScaleDown {
		return nil
	}
	if _, _, ok := WorkspaceArg(a); ok {
		return nil
	}
	if _, _, ok := ResizeArg(a); ok {
		return nil
	}
	if _, ok := NamedArg(a); ok {
		return nil
	}
	switch a {
	case "none", ActionSpawnTerminal, ActionFocusColumnLeft, ActionFocusColumnRight, ActionFocusWindowUp, ActionFocusWindowDown, ActionMoveColumnLeft, ActionMoveColumnRight, ActionCycleColumnWidth, ActionMaximizeColumn, ActionToggleFullscreen, ActionToggleWindowStash, ActionToggleStashVisible, ActionToggleOverview, ActionCloseWindow, ActionQuit, ActionFocusWorkspacePrev, ActionFocusWorkspaceNext, ActionMoveColumnToWorkspacePrev, ActionMoveColumnToWorkspaceNext, ActionMoveWindowToWorkspacePrev, ActionMoveWindowToWorkspaceNext, ActionFocusMonitorLeft, ActionFocusMonitorRight, ActionFocusMonitorUp, ActionFocusMonitorDown, ActionMoveWorkspaceLeft, ActionMoveWorkspaceRight, ActionMoveWorkspaceToMonitorUp, ActionMoveWorkspaceToMonitorDown, ActionConsumeOrExpelLeft, ActionConsumeOrExpelRight,
		ActionMoveWindowUp, ActionMoveWindowDown, ActionMoveWorkspacePrev, ActionMoveWorkspaceNext, ActionToggleFloating, ActionSwitchColumnNext, ActionSwitchColumnPrev, ActionHint, ActionOSDPin, ActionToggleHelp, ActionToggleColumnTabbed, ActionTabWindowLeft, ActionTabWindowRight, ActionFocusTabNext, ActionFocusTabPrev, ActionMoveTabNext, ActionMoveTabPrev:
	default:
		return fmt.Errorf("invalid action %q", a)
	}
	return nil
}

func (c *Core) apply(cfg domain.Config) error {
	if cfg.Layout.MaxColumns < 1 {
		return fmt.Errorf("invalid max columns")
	}
	if cfg.Layout.Gaps < 0 {
		return fmt.Errorf("invalid gaps")
	}
	if cfg.Keyboard.CmdKey != "super" && cfg.Keyboard.CmdKey != "alt" && cfg.Keyboard.CmdKey != "ctrl" {
		return fmt.Errorf("invalid cmd key")
	}
	binds, err := bindTable(cfg.Binds, cfg)
	if err != nil {
		return err
	}
	unbound := make(map[binding]bool, len(cfg.Unbound))
	for _, combo := range cfg.Unbound {
		b, err := parseBind(combo, cfg.Keyboard.CmdKey)
		if err != nil {
			return err
		}
		unbound[b] = true
	}
	var weak binding
	if cfg.Help.DefaultBind != "" {
		if weak, err = parseBind(cfg.Help.DefaultBind, cfg.Keyboard.CmdKey); err != nil {
			return err
		}
	}
	modes := make(map[string]map[binding]Action, len(cfg.Modes))
	for name, table := range cfg.Modes {
		if modes[name], err = bindTable(table, cfg); err != nil {
			return err
		}
	}
	overflow := func(v string) (Overflow, error) {
		if _, ok := layout.Lookup(Overflow(v)); ok {
			return Overflow(v), nil
		}
		return "", fmt.Errorf("invalid overflow %q", v)
	}
	if _, err := overflow(cfg.Layout.Overflow); err != nil {
		return err
	}
	// Normalize the global config value; empty output/workspace values still inherit.
	if len(cfg.Layout.Overflow) == 0 {
		cfg.Layout.Overflow = string(layout.Default)
	}
	for _, o := range cfg.Layout.Outputs {
		if _, err := overflow(o.Overflow); err != nil {
			return err
		}
		if o.Output == "" || o.MaxColumns < 0 {
			return fmt.Errorf("invalid layout for output %q", o.Output)
		}
	}
	named := make([]NamedWorkspace, 0, len(cfg.Workspaces))
	seen := map[string]bool{}
	for _, ws := range cfg.Workspaces {
		o, err := overflow(ws.Overflow)
		if err != nil {
			return err
		}
		if ws.Name == "" || seen[ws.Name] || ws.MaxColumns < 0 || ws.Size[0] < 0 || ws.Size[1] < 0 {
			return fmt.Errorf("invalid workspace %q", ws.Name)
		}
		seen[ws.Name] = true
		named = append(named, NamedWorkspace{Name: ws.Name, Monitor: ws.Monitor, MaxColumns: ws.MaxColumns, Overflow: o, Size: ws.Size, Drop: ws.Drop})
	}
	specs, err := parseSlots(cfg.Workspaces)
	if err != nil {
		return err
	}
	rules, err := parseRules(cfg.Rules)
	if err != nil {
		return err
	}
	// Reload is cold-path work; unrelated changes keep a scroll or gesture.
	type layoutAxes struct{ content, workspace layout.Axis }
	axes := make(map[*Monitor]layoutAxes, len(c.screens))
	for _, s := range c.screens {
		content, workspace := s.mon.Current().Engine().Axes()
		axes[s.mon] = layoutAxes{content, workspace}
	}
	if c.cfg.Hint.Size != cfg.Hint.Size {
		c.hintCancel()
	}
	if c.cfg.Keyboard.CmdKey != cfg.Keyboard.CmdKey {
		c.osdCancel()
	}
	if c.cfg.Focus.FollowMouse != cfg.Focus.FollowMouse || c.cfg.Focus.FollowMouseDelay != cfg.Focus.FollowMouseDelay {
		c.cancelHover()
	}
	if !sameDropWarnConfig(c.cfg, cfg) {
		clear(c.dropWarned)
	}
	c.cfg = cfg
	c.inputBindings = false
	for _, output := range cfg.Outputs {
		if len(output.Inputs) > 0 {
			c.inputBindings = true
			break
		}
	}
	if !cfg.Focus.FollowMouse {
		c.hoverLocked, c.hoverLock = false, 0
	}
	c.binds, c.modes, c.unbound = binds, modes, unbound
	c.weakBind.b, c.weakBind.ok = weak, cfg.Help.DefaultBind != ""
	// The sheet follows the new tables and settings on its next frame.
	c.help.content = nil
	if !cfg.Help.Enable {
		c.helpHide()
	}
	if !c.hasMode(c.mode) {
		c.setMode("")
	}
	c.cmdMod = map[string]domain.Mods{"super": domain.ModSuper, "alt": domain.ModAlt, "ctrl": domain.ModCtrl}[cfg.Keyboard.CmdKey]
	c.specs, c.rules = named, rules
	for id := range c.windows.records {
		c.matchWindowExpansion(id)
	}
	c.toSpawn = append(c.toSpawn, c.updateSlots(specs)...)
	c.named()
	for _, s := range c.screens {
		c.settings(s)
	}
	c.applyOutputConfig()
	for _, s := range c.screens {
		content, workspace := s.mon.Current().Engine().Axes()
		old, now := axes[s.mon], (layoutAxes{content, workspace})
		if old.content != now.content || old.workspace != now.workspace {
			s.mon.ov.dropScroll()
		}
	}
	// The config is in effect: warn, against the layouts now in place,
	// about the edge actions they cannot do.
	c.sendDropWarnings()
	return nil
}

// spawnSlots starts the slots queued by config. With shown set (the user
// just switched to another workspace), it also refills the empty slots of
// the workspace now on screen.
func (c *Core) spawnSlots(ctx context.Context, shown bool) error {
	if c.protectionRequested() {
		return nil
	}
	keys := c.toSpawn
	c.toSpawn = nil
	if shown {
		keys = append(keys, c.refill()...)
	}
	started := map[slotKey]bool{}
	for i, key := range keys {
		if c.protectionRequested() {
			c.toSpawn = append(c.toSpawn, keys[i:]...)
			return nil
		}
		st, ok := c.slots[key]
		// A key can be queued twice (new slot on the workspace on screen).
		if !ok || started[key] || st.window != 0 {
			continue
		}
		started[key] = true
		req := c.spawnSlot(key)
		if err := ctx.Err(); err != nil || c.protectionRequested() {
			c.placement.dropSlot(key)
			st.stale = false
			c.toSpawn = append(c.toSpawn, keys[i:]...)
			return err
		}
		if !c.trySpawn(ctx, req) {
			c.placement.dropSlot(key)
			st.stale = false
			c.toSpawn = append(c.toSpawn, keys[i:]...)
			return ctx.Err()
		}
	}
	return nil
}
func New(cfg domain.Config, ch Channels, opts Options) (*Core, error) {
	if opts.Clock == nil {
		return nil, fmt.Errorf("clock is required")
	}
	if opts.Tokens == nil {
		return nil, fmt.Errorf("tokens are required")
	}
	if cap(ch.Scenes) != 1 || (ch.Layouts != nil && cap(ch.Layouts) != 1) || (ch.Constraints != nil && cap(ch.Constraints) != 1) || (ch.State != nil && cap(ch.State) != 1) || (ch.Workspaces != nil && cap(ch.Workspaces) != 1) {
		return nil, fmt.Errorf("scenes, layouts, constraints, state and workspaces must have capacity 1")
	}
	if opts.Terminal && ch.Commands != nil && ch.Client == nil {
		return nil, fmt.Errorf("automatic terminals need client events: they wait for OutputsApplied")
	}
	// A placeholder screen holds windows until the first output arrives.
	c := &Core{inputKeys: map[string]bool{}, slots: map[slotKey]*slotState{}, placement: newSpawnPlacement(opts.Tokens), windows: newWindowRegistry(), popups: map[WindowID]*popupState{}, unmanaged: map[WindowID]*unmanagedState{}, unmanagedOrder: make([]WindowID, 0, 32), ch: ch, opts: opts, pressed: map[string]bool{}, buttons: map[uint32]bool{}, swallow: map[uint32]bool{}, configures: newConfigures(), placed: map[WindowID]Rect{}, ping: make(chan chan struct{}), out: newOutbox(opts.Clock)}
	c.screens = []*screen{{mon: newMonitorWithIDs("", "", &c.nextWorkspaceID), scale: 1, cfgScale: 1}}
	if err := c.apply(cfg); err != nil {
		return nil, err
	}
	return c, nil
}

// newTimer makes a timer on the required clock.
func newTimer(clock ports.Clock, d time.Duration) (<-chan time.Time, func() bool) {
	t := clock.NewTimer(d)
	return t.C(), t.Stop
}

func (c *Core) now() time.Time { return c.opts.Clock.Now() }

// command queues v for the wayland goroutine and never blocks: a busy
// display must not stall keyboard, scenes or frame wakes. The sender
// goroutine of Run delivers the queue in order.
func (c *Core) command(ctx context.Context, v ports.ClientCommand) error {
	_, err := c.queue(ctx, v)
	return err
}

// queue pushes v to the outbox and returns its sequence number (0: not
// queued).
func (c *Core) queue(ctx context.Context, v ports.ClientCommand) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if c.inputEpochChanged() {
		return 0, errSecurityChanged
	}
	if c.ch.Commands == nil {
		// Nobody receives: queueing would only grow without bound.
		return 0, nil
	}
	seq := c.out.push(c.ch.Commands, v, c.security, c.opts.Security != nil)
	if c.out.backlog() > outboxLimit {
		if err := c.out.flush(ctx, c.ch.Commands, seq-outboxLimit); err != nil {
			return seq, err
		}
	}
	// The queued command keeps the epoch it was made under, so a display
	// that has moved on drops it. Report the change all the same: the rest
	// of the event was decided under the old epoch and must not go on.
	if c.inputEpochChanged() {
		return seq, errSecurityChanged
	}
	return seq, nil
}

// clientRect is the placement minus the border on its inset sides.
// The renderer applies the same inset (domain.Border).
func (c *Core) clientRect(p Placement) Rect {
	if p.Fullscreen {
		return p.Rect
	}
	return p.Rect.Inset(p.Inset, c.cfg.Border.Width)
}

// viewport is where a workspace is seen: frame is the whole viewport,
// usable the part exclusive layers (panels) leave to the tiles.
type viewport struct{ frame, usable Rect }

// whole is a viewport with no panel: all of r is usable.
func whole(r Rect) viewport { return viewport{frame: r, usable: r} }

// area is where p can be seen, drawn and pointed at. A tile lives in the
// usable area and is cut at its edge (Scene.TileInset), so a cascade band
// or a column scrolled under a panel is not seen; a float, a fullscreen
// window and an overview preview are placed against the frame.
func (v viewport) area(p Placement) Rect {
	if p.Floating || p.Fullscreen || p.Preview > 0 {
		return v.frame
	}
	return v.usable
}

// shows reports whether the user sees p: not hidden, and overlapping its
// area.
func (v viewport) shows(p Placement) bool {
	return !p.Hidden && p.Rect.Overlaps(v.area(p))
}

// floatDim is the veil opacity of a layout: dim only when a float is
// drawn above the tiles, never for a demoted covering float alone nor for
// an overview preview. A leaving float (fading out after it closed or hid)
// drops the veil at once: a veil that fades changes Scene.Dim every frame,
// which redraws the whole output for the length of the fade, where the
// float's own fade redraws only its rect.
func floatDim(layout []Placement, v viewport, dim float64) float64 {
	for _, p := range layout {
		if p.Floating && !p.Below && p.Preview == 0 && v.shows(p) {
			if p.Fullscreen {
				return 0
			}
			return dim
		}
	}
	return 0
}

// visible reports whether the window, layer surface or popup is on screen
// on any output.
func (c *Core) visible(id WindowID) bool {
	_, _, ok := c.windowRect(id)
	return ok
}

// windowFocus is the focused window of each output.
func (c *Core) windowFocus() map[*screen]WindowID {
	m := make(map[*screen]WindowID, len(c.screens))
	for _, sc := range c.screens {
		m[sc], _ = sc.mon.Focused()
	}
	return m
}

// keyboardFocus is the surface holding the keyboard (see keyboard.focus).
func (c *Core) keyboardFocus() WindowID {
	if c.security.Protected {
		return c.lockKeyboardFocus()
	}
	var exclusive WindowID
	for _, sc := range c.screens {
		for _, l := range sc.layers {
			if l.Keyboard == 1 && (l.Layer == domain.LayerTop || l.Layer == domain.LayerOverlay) && l.ID > exclusive {
				exclusive = l.ID
			}
		}
	}
	window, _ := c.cur().mon.Focused()
	return c.keyboard.focus(keyboardCandidates{
		exclusive: exclusive,
		grab:      c.grabFocus(),
		window:    window,
		layerShown: func(id WindowID) bool {
			return c.onDemand(id) && c.visible(id)
		},
		windows: c.windowFocus,
	})
}

// setLayers splits the mapped layer surfaces by output. A surface without an
// output, or on an unknown one, goes to the focused output.
func (c *Core) setLayers(all []domain.LayerSurface) {
	previous := make(map[WindowID]bool)
	for _, sc := range c.screens {
		for _, l := range sc.layers {
			previous[l.ID] = true
		}
		sc.layers = nil
	}
	for _, l := range all {
		delete(previous, l.ID)
		sc := c.cur()
		if i := c.screenIndex(l.Output); i >= 0 {
			sc = c.screens[i]
		}
		sc.layers = append(sc.layers, l)
	}
	for id := range previous {
		c.windows.layerGone(id)
	}
	c.pruneRetained()
	c.clampCaptureKeyboard()
	for _, sc := range c.screens {
		sc.arrange()
	}
}

func (c *Core) publish(ctx context.Context) error { return c.publishFrame(ctx, nil) }

// publishFrame publishes the scenes. only is the screen whose page flip
// moved the springs (nil: any, or none moved): only a flip's own screen gets
// a fresh Seq for its animation, so another output keeps its Seq while it draws the same.
func (c *Core) publishFrame(ctx context.Context, only *screen) error {
	defer c.observeLineageFocus()
	if c.inputEpochChanged() {
		return errSecurityChanged
	}
	c.lendStashes()
	c.syncSecurity()
	c.updatePositionHints(only)
	c.hintValidate()
	if c.security.Protected {
		if err := c.osdWatch(ctx); err != nil {
			return err
		}
		return c.publishProtected(ctx)
	}
	if c.switching() && c.switcherStale() {
		// Another workspace came on screen under the switcher: it is over.
		c.cancelSwitcher()
	}
	for _, sc := range c.screens {
		// The overview's selection is provisional: it focuses nothing yet.
		if !sc.mon.ov.open {
			// A switcher's selection is provisional too.
			sc.mon.Current().Settle(!sc.mon.previewing())
		}
	}
	if c.pgrab != nil && !c.pgrab.valid() {
		if err := c.abortPointerGrab(ctx); err != nil {
			return err
		}
	}
	c.refreshShown()
	c.captureExpire()
	capture, err := c.captureEvaluate(ctx)
	if err != nil {
		return err
	}
	// The workspace a session renders off screen keeps its real layout for
	// the configures, popups and CaptureScene of this publish.
	c.captureTrack(capture)
	if err := c.closeHiddenPopups(ctx); err != nil {
		return err
	}
	// Clients learn outputs and scales before the configures sized for them.
	if err := c.syncOutputs(ctx); err != nil {
		return err
	}
	// Output layout must be known before an automatic terminal can map.
	if err := c.spawnEmpty(ctx); err != nil {
		return err
	}
	focus := c.keyboardFocus()
	// Before the scenes: the held window's configure is Activated.
	x11 := c.decideX11Active(focus)
	if err := c.osdWatch(ctx); err != nil {
		return err
	}
	c.advanceFlash(only)
	// Like the flash: a flip of another output leaves the preview as it is.
	if c.drag != nil && (only == nil || only == c.drag.target.screen || only == c.drag.anim.screen) {
		c.advanceDropPreview(c.now())
	}
	scenes := make([]domain.Scene, 0, len(c.screens))
	// Before the first output (and after the last is unplugged) the
	// placeholder's scene has no output name: no renderer draws it.
	for i, sc := range c.screens {
		scene, err := c.sceneFor(ctx, i, sc, only, capture)
		if err != nil {
			return err
		}
		scenes = append(scenes, scene)
	}
	c.configures.prune()
	// A workspace switch can hide the window under the pointer; it must not get
	// clicks. The next motion re-runs hit-testing.
	if c.pointer != 0 && !c.visible(c.pointer) {
		c.pointer = 0
		if c.grab == 0 {
			if err := c.pointerFocus(ctx, ports.PointerFocus{}); err != nil {
				return err
			}
		}
	}
	if err := c.syncFocus(ctx, focus); err != nil {
		return err
	}
	if err := c.syncX11Active(ctx, x11); err != nil {
		return err
	}
	if err := c.updateInhibit(ctx); err != nil {
		return err
	}
	c.resolveConstraint()
	if c.inputEpochChanged() {
		return errSecurityChanged
	}
	if c.syncSecurity() {
		return c.publishFrame(ctx, only)
	}
	if err := c.syncRoutes(ctx, scenes); err != nil {
		return err
	}
	for i, sc := range c.screens {
		sc.last = scenes[i]
	}
	latest(c.ch.Scenes, scenes)
	c.publishState()
	c.publishWorkspaces()
	stashChanged := false
	for _, sc := range c.screens {
		shown := sc.mon.Current().StashShown()
		stashChanged = stashChanged || shown != sc.publishedStashShown
		sc.publishedStashShown = shown
	}
	if stashChanged {
		// Stash modality changes immediately, even under a stationary
		// cursor. rehit preserves active grabs and drags.
		if err := c.rehit(ctx); err != nil {
			return err
		}
	}
	c.armCaptureTimer()
	// A running slide moves on the next flip, or on the fallback timer.
	if c.animating() {
		if c.frameC == nil {
			c.armFrame()
		}
	} else {
		c.stopFrame()
	}
	return nil
}

// step moves the running slides of only (nil: every screen) to now and
// publishes the frame.
func (c *Core) step(ctx context.Context, only *screen) error {
	// The fallback timer guards every animating output: a flip of one keeps
	// it running while another still animates, or that one could starve.
	if only == nil || !c.animatingOther(only) {
		c.stopFrame()
	}
	c.animate(c.now(), only)
	return c.slidFrame(ctx, false, only)
}

// animatingOther reports whether a spring runs on a screen
// other than only.
func (c *Core) animatingOther(only *screen) bool {
	for _, sc := range c.screens {
		if sc != only && (sc.springing() || c.flashing(sc) || c.positionHintAnimating(sc) || c.dropAnimating(sc)) {
			return true
		}
	}
	return false
}

// slid publishes a moved view; shown reports another workspace came on
// screen.
func (c *Core) slid(ctx context.Context, shown bool) error {
	return c.slidFrame(ctx, shown, nil)
}

// slidFrame is slid for the page flip of only (nil: any screen).
func (c *Core) slidFrame(ctx context.Context, shown bool, only *screen) error {
	if err := c.workspaceVisible(ctx, shown); err != nil {
		return err
	}
	if err := c.publishFrame(ctx, only); err != nil {
		return err
	}
	return c.rehit(ctx)
}

// rehit points the pointer at what now lies under a still cursor, as
// windows slide under it. A held button keeps its grab.
func (c *Core) rehit(ctx context.Context) error {
	if c.dataDrag != nil {
		// The drag target follows the layout too.
		return c.dataDragRetarget(ctx, c.motionTime)
	}
	if c.grab != 0 || c.pointerBusy() {
		return nil
	}
	id, x, y := c.hit(c.cursorX, c.cursorY)
	if id != c.pointer {
		c.cancelHover()
		if c.hoverLocked {
			c.hoverLock = id
		}
		c.pointer, c.pointerAt = id, [2]float64{x, y}
		return c.pointerFocus(ctx, ports.PointerFocus{ID: id, X: x, Y: y})
	}
	if id == 0 || c.pointerAt == [2]float64{x, y} {
		return nil
	}
	c.pointerAt = [2]float64{x, y}
	// The same window moved under the cursor: it moves in the window. No
	// relative motion: the device did not move. The input clock is the
	// device's; the last motion's time is the closest core knows.
	return c.command(ctx, ports.PointerMotionTo{ID: id, X: x, Y: y, Time: c.motionTime})
}

// updateInhibit makes the shortcuts inhibitor of the keyboard focus the
// active one and tells wayland when it changes.
func (c *Core) updateInhibit(ctx context.Context) error {
	if c.security.Protected {
		return nil
	}
	f := c.keyboardFocus()
	release, activate, changed := c.keyboard.inhibit(f, c.windows.lookup(f).inhibitShortcuts)
	if !changed {
		return nil
	}
	if release != 0 {
		if err := c.command(ctx, ports.ShortcutsInhibitState{Window: release}); err != nil {
			return err
		}
	}
	if activate != 0 {
		return c.command(ctx, ports.ShortcutsInhibitState{Window: activate, Active: true})
	}
	return nil
}

// resolveConstraint turns the active constraint into global coordinates
// and sends it to input when it changed. A hidden window holds nothing.
func (c *Core) resolveConstraint() {
	var g domain.PointerConstraint
	if full, vis, ok := c.shownClient(c.constrained.ID); ok {
		r := full
		if w := c.constrained.Rect; w.W > 0 && w.H > 0 {
			// The region is window-local: placed from the full client origin,
			// clipped to the window, then to what the viewport shows.
			x0, y0 := max(full.X, full.X+w.X), max(full.Y, full.Y+w.Y)
			x1, y1 := min(full.X+full.W, full.X+w.X+w.W), min(full.Y+full.H, full.Y+w.Y+w.H)
			if x1 > x0 && y1 > y0 {
				r = Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
			}
		}
		r = intersect(r, vis)
		if r.W > 0 && r.H > 0 {
			g = domain.PointerConstraint{Mode: c.constrained.Mode, Rect: r}
		} else {
			// The region lies outside the viewport: hold the visible client.
			g = domain.PointerConstraint{Mode: c.constrained.Mode, Rect: vis}
		}
	}
	// The cursor follows core; input resyncs to it only on a change.
	if g.Mode == c.constraint.Mode && g.Rect == c.constraint.Rect {
		return
	}
	// A layout change must not leave a locked cursor off its window.
	c.cursorX, c.cursorY = g.Clamp(c.cursorX, c.cursorY)
	g.X, g.Y = c.cursorX, c.cursorY
	c.constraint = g
	if c.ch.Constraints != nil {
		latest(c.ch.Constraints, g)
	}
}

// intersect is the overlap of a and b, empty (zero size) when disjoint.
func intersect(a, b Rect) Rect {
	x0, y0 := max(a.X, b.X), max(a.Y, b.Y)
	x1, y1 := min(a.X+a.W, b.X+b.W), min(a.Y+a.H, b.Y+b.H)
	if x1 <= x0 || y1 <= y0 {
		return Rect{}
	}
	return Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

// shownClient is the global logical client rectangle of a window drawn on
// its output, whole (window-local coordinates start at its origin), and the
// part of it inside the workspace viewport, which alone takes the pointer.
// ok is false when it is hidden, a preview or entirely outside the viewport.
func (c *Core) shownClient(id WindowID) (full, visible Rect, ok bool) {
	if id == 0 {
		return Rect{}, Rect{}, false
	}
	s, _ := c.screenOf(id)
	if s == nil {
		return Rect{}, Rect{}, false
	}
	for _, p := range s.shownLayout() {
		if p.ID != id || p.Hidden || p.Preview > 0 {
			continue
		}
		r := c.clientRect(p)
		full = Rect{X: r.X + s.x, Y: r.Y + s.y, W: r.W, H: r.H}
		visible = intersect(r, s.mon.viewport().area(p))
		visible.X, visible.Y = visible.X+s.x, visible.Y+s.y
		if visible.W <= 0 || visible.H <= 0 {
			return Rect{}, Rect{}, false
		}
		return full, visible, true
	}
	return Rect{}, Rect{}, false
}

// shownClientRect is the visible part of shownClient.
func (c *Core) shownClientRect(id WindowID) (Rect, bool) {
	_, vis, ok := c.shownClient(id)
	return vis, ok
}

// warpPointer moves the cursor to a window-local point of the window under
// it (wp_pointer_warp_v1). Input takes the new position, and the window
// gets the motion; the active constraint still bounds the point.
func (c *Core) warpPointer(ctx context.Context, v ports.PointerWarp) error {
	if v.ID == 0 || v.ID != c.pointer || c.grab != 0 && c.grab != v.ID {
		return nil
	}
	full, vis, ok := c.shownClient(v.ID)
	if !ok || v.X < 0 || v.Y < 0 || v.X >= float64(full.W) || v.Y >= float64(full.H) {
		return nil
	}
	// Local to the whole client, and refused outside the viewport.
	gx, gy := float64(full.X)+v.X, float64(full.Y)+v.Y
	if gx < float64(vis.X) || gy < float64(vis.Y) || gx >= float64(vis.X+vis.W) || gy >= float64(vis.Y+vis.H) {
		return nil
	}
	c.cursorX, c.cursorY = c.constraint.Clamp(gx, gy)
	if c.ch.Constraints != nil {
		g := c.constraint
		g.X, g.Y, g.Warp = c.cursorX, c.cursorY, true
		latest(c.ch.Constraints, g)
	}
	// A locked pointer moved: the client knows where it put it.
	if c.constraint.Mode == domain.ConstraintLock {
		return nil
	}
	return c.rehit(ctx)
}

// syncOutputs sends the output layout when it changed, or again under a new
// security epoch while wayland has not acknowledged it (wayland drops
// commands of a past epoch). Input learns the geometry only when the
// outputs themselves moved.
func (c *Core) syncOutputs(ctx context.Context) error {
	// Built in the scratch every publish, copied only when sent.
	c.scratch.layout = c.layoutInto(c.scratch.layout)
	v := ports.SetOutputs{Outputs: c.scratch.layout, Focused: c.cur().name(), Off: c.offOutputs()}
	if sameOutputs(v, c.sent.outputs) && (c.layoutApplied() || c.sent.outputsEpoch == c.security) {
		return nil
	}
	v.Outputs = append(make(domain.Layout, 0, len(v.Outputs)), v.Outputs...)
	v.Serial = c.sent.outputsSerial + 1
	seq, err := c.queue(ctx, v)
	if seq == 0 && err != nil {
		return err // not queued: the next publish sends it
	}
	if seq != 0 { // queued (none without a command channel)
		c.sent.outputsSerial, c.sent.outputsEpoch = v.Serial, c.security
	}
	if c.ch.Layouts != nil && !slices.EqualFunc(v.Outputs, c.sent.outputs.Outputs, domain.OutputPlacement.Equal) {
		latest(c.ch.Layouts, v.Outputs)
	}
	c.sent.outputs = v
	return err
}

// syncFocus tells wayland the keyboard focus when it changed.
func (c *Core) syncFocus(ctx context.Context, focus WindowID) error {
	if focus == c.keyboard.sent {
		return nil
	}
	if !c.focusByPointer {
		c.cancelHover()
		c.hoverLocked, c.hoverLock = true, c.pointer
	}
	if err := c.command(ctx, ports.FocusWindow{ID: focus}); err != nil {
		return err
	}
	c.keyboard.sent = focus
	return nil
}

// latest replaces any unread value: only the owner sends and drains;
// consumers only receive.
func latest[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- v:
		default:
		}
	}
}

func sameOutputs(a, b ports.SetOutputs) bool {
	return a.Focused == b.Focused && slices.EqualFunc(a.Outputs, b.Outputs, domain.OutputPlacement.Equal) && slices.Equal(a.Off, b.Off)
}

// allLayers lists the layer surfaces of every output.
func (c *Core) allLayers() []domain.LayerSurface {
	var all []domain.LayerSurface
	for _, sc := range c.screens {
		all = append(all, sc.layers...)
	}
	return all
}

func (c *Core) acceptsInput(id WindowID, x, y float64) bool {
	return c.windows.acceptsInput(id, x, y)
}

// hit returns the surface under the global logical point and the point in
// its surface coordinates: popups, then overlay and top layers, then
// windows (last visible placement is topmost), then bottom and
// background layers.
func (c *Core) hit(x, y float64) (WindowID, float64, float64) {
	return c.hitForDevice(x, y, c.activePointerDevice)
}

func (c *Core) hitForDevice(x, y float64, device domain.InputDeviceID) (WindowID, float64, float64) {
	if c.security.Protected {
		return c.lockHit(x, y)
	}
	i := c.pointerScreenAt(x, y, device)
	if i < 0 {
		return 0, 0, 0
	}
	sc := c.screens[i]
	lx, ly := x-float64(sc.x), y-float64(sc.y)
	// Unmanaged windows are over everything, popups included; a locked
	// pointer keeps its focus (a mouse-look game).
	if id, px, py := c.unmanagedAt(sc, lx, ly); id != 0 {
		return id, px, py
	}
	// Layer popups are over everything; window popups are over the windows
	// only, under the top and overlay layers (as drawn).
	if id, px, py := c.popupAt(sc, lx, ly, true); id != 0 {
		return id, px, py
	}
	if id, px, py := c.layerAt(sc, lx, ly, true); id != 0 {
		return id, px, py
	}
	if id, px, py := c.popupAt(sc, lx, ly, false); id != 0 {
		return id, px, py
	}
	if sc.mon.previewing() {
		// Previews and the layers under them take no input: a click
		// picks a preview (overviewClick, switcherClick).
		return 0, 0, 0
	}
	if !sc.mon.frameHas(lx, ly) {
		return c.layerAt(sc, lx, ly, false)
	}
	var id WindowID
	var sx, sy float64
	blocked := false
	view := sc.mon.viewport()
	// A tab bar is over the demoted floats under it: they never take
	// the bar's clicks.
	_, overBar := tabAt(sc, lx, ly)
	for _, p := range sc.shownLayout() {
		if overBar && p.Below {
			continue
		}
		r := c.clientRect(p)
		// A peek is clickable wherever it shows, border included: it may
		// be narrower than its border. The point is clamped to its client.
		box, lx, ly := r, lx, ly
		if p.Peek {
			box = p.Rect
		}
		// Only what is drawn takes the pointer: a tile not over a panel.
		box = intersect(box, view.area(p))
		if !p.Hidden && r.W > 0 && r.H > 0 && lx >= float64(box.X) && lx < float64(box.X+box.W) && ly >= float64(box.Y) && ly < float64(box.Y+box.H) {
			if p.Peek {
				lx, ly = min(max(lx, float64(r.X)), float64(r.X+r.W-1)), min(max(ly, float64(r.Y)), float64(r.Y+r.H-1))
			}
			if c.dataDrag == nil && p.ID != c.grab && sc.mon.Current().InputBlocked(p.ID) {
				// A blocked tile still occludes bottom/background layers:
				// clicking it dismisses the stash, never clicks through it.
				id, blocked = 0, true
			} else if c.acceptsInput(p.ID, lx-float64(r.X), ly-float64(r.Y)) {
				// Layout is bottom to top, including fullscreen and floats.
				id, sx, sy = p.ID, lx-float64(r.X), ly-float64(r.Y)
			}
		}
	}
	if id == 0 {
		// A tab bar takes the pointer from what is under it: no client
		// gets it (pointerButton handles its clicks).
		if blocked || overBar {
			return 0, 0, 0
		}
		return c.layerAt(sc, lx, ly, false)
	}
	return id, sx, sy
}

// Ping returns once Run handled a probe, or once ctx ends: the watchdog
// uses it to detect a stuck owner loop.
func (c *Core) Ping(ctx context.Context) {
	ack := make(chan struct{})
	select {
	case c.ping <- ack:
	case <-ctx.Done():
		return
	}
	select {
	case <-ack:
	case <-ctx.Done():
	}
}

// CommandStats returns the command outbox counters since the last call.
// Any goroutine may call it.
func (c *Core) CommandStats() CommandStats { return c.out.takeStats() }

func (c *Core) Run(ctx context.Context) error {
	// The sender stops with Run, not only with ctx: Run also returns on
	// quit and on errors. Run waits for it so nothing sends after Run.
	sendCtx, stopSender := context.WithCancel(ctx)
	senderDone := make(chan struct{})
	if c.ch.Commands != nil {
		c.out.start()
	}
	go func() {
		defer close(senderDone)
		if c.ch.Commands != nil {
			c.out.run(sendCtx, c.ch.Commands)
		}
	}()
	defer func() {
		stopSender()
		<-senderDone
	}()
	c.syncSecurity()
	defer c.stopControlWaitTimer()
	defer c.stopFrame()
	defer c.stopCaptureTimer()
	defer c.stopFlashTimer()
	defer c.stopPositionHintTimer()
	defer c.cancelHover()
	defer c.stopDragHover()
	defer c.cancelSwitcher()
	defer c.stopRepeat()
	// Startup commands run once per session. Full launcher queues retain a
	// bounded remainder, selectable alongside owner events without polling.
	c.startup = make([][]string, len(c.cfg.Startup))
	for i, argv := range c.cfg.Startup {
		c.startup[i] = slices.Clone(argv)
	}
	c.spawnStartup(ctx)
	if c.spawnSlots(ctx, false) != nil {
		return nil
	}
	c.publishState()
	c.publishWorkspaces()
	for {
		if c.securityCheckpoint(ctx) != nil {
			return nil
		}
		c.evalWaits()
		startupC, startupRequest := c.pendingStartup()
		select {
		case <-ctx.Done():
			return nil
		case <-c.runtimeWake:
			continue
		case <-c.controlWaitC:
			continue
		case startupC <- startupRequest:
			// Successful transfer consumes startup once. Only the receiver can
			// decide execution admission; a later gate read cannot infer it.
			c.startup = c.startup[1:]
			continue
		case r, ok := <-c.ch.Control:
			if !ok {
				c.ch.Control = nil
				continue
			}
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if err := c.control(ctx, r); err != nil {
				if errors.Is(err, errSecurityChanged) {
					continue
				}
				return err
			}
		case ev, ok := <-c.ch.Client:
			if !ok {
				c.ch.Client = nil
				continue
			}
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if c.blockProtected(ev) {
				continue
			}
			publish, stop := c.clientEvent(ctx, ev)
			if stop {
				return nil
			}
			if publish {
				if c.publish(ctx) != nil {
					return nil
				}
				if c.dataDrag != nil && dataDragHitChanged(ev) && c.dataDragRetarget(ctx, c.motionTime) != nil {
					return nil
				}
			}
		case f, ok := <-c.ch.Frames:
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if !ok {
				c.ch.Frames = nil
				continue
			}
			if c.presented == nil {
				c.presented = make(map[string]uint64)
			}
			c.presented[f.Output] = max(c.presented[f.Output], f.SceneSeq)
			if i := c.screenIndex(f.Output); i >= 0 && c.sliding(f.Output) && c.step(ctx, c.screens[i]) != nil {
				return nil
			}
			continue
		case ack := <-c.ping:
			close(ack)
			continue
		case <-c.frameC:
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			c.frameC = nil
			if c.step(ctx, nil) != nil {
				return nil
			}
			continue
		case <-c.dragHover.timerC:
			if c.securityCheckpoint(ctx) != nil || c.dragHoverTick(ctx) != nil {
				return nil
			}
			continue
		case <-c.hover.timerC:
			if c.securityCheckpoint(ctx) != nil || c.hoverTick(ctx) != nil {
				return nil
			}
			continue
		case <-c.positionHintTimer.timerC:
			c.positionHintTimer.timerC = nil
			if c.securityCheckpoint(ctx) != nil || c.publish(ctx) != nil {
				return nil
			}
			continue
		case <-c.flash.timerC:
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if c.flashTick() && c.publish(ctx) != nil {
				return nil
			}
			continue
		case <-c.switcher.timerC:
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if c.switcherTick() && (c.publish(ctx) != nil || c.rehit(ctx) != nil) {
				return nil
			}
			continue
		case <-c.osd.key.holdC:
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if !c.cfg.OSD.Enable || c.keyboard.inhibited(c.keyboardFocus()) {
				c.osdReset()
				continue
			}
			if c.osdApply(c.osd.key.holdFired()) && c.publish(ctx) != nil {
				return nil
			}
			continue
		case <-c.repeatC:
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if !c.repeatLive() {
				continue
			}
			// A held key is activity, as its press was: idle timers
			// must not fire while it repeats.
			if err := c.userActivity(ctx); err != nil {
				return nil
			}
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if err := c.repeatTick(ctx); err != nil {
				if errors.Is(err, errSecurityChanged) {
					continue
				}
				return err
			}
			continue
		case <-c.capt.timerC:
			c.capt.timerC, c.capt.timerStop = nil, nil
			if c.captureFlashTick() && c.publish(ctx) != nil {
				return nil
			}
			continue
		case res, ok := <-c.ch.Hints:
			if !ok {
				c.ch.Hints = nil
				continue
			}
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			if c.hintResult(res) && c.publish(ctx) != nil {
				return nil
			}
		case ev, ok := <-c.ch.Output:
			if !ok {
				c.ch.Output = nil
				continue
			}
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			switch v := ev.(type) {
			case ports.OutputHDRCaps:
				if c.screenIndex(v.Output) < 0 {
					continue
				}
				if c.hdrCaps == nil {
					c.hdrCaps = make(map[string]domain.OutputHDRCaps)
				}
				c.hdrCaps[v.Output] = v.OutputHDRCaps
			case ports.OutputAdded:
				c.noteOutputWaits(v.Info.Name, false)
				c.addScreen(v.Info)
				// A drop.<output> entry may apply now.
				c.sendDropWarnings()
				if c.layerChanged {
					c.setLayers(c.allLayers())
				}
				c.cursorX, c.cursorY = c.clampPointer(c.cursorX, c.cursorY, c.cursorX, c.cursorY)
			case ports.OutputRemoved:
				// A drop target may be on the output going away.
				c.abortDrag()
				c.noteOutputWaits(v.Name, true)
				c.removeScreen(v.Name)
				if c.layerChanged {
					c.setLayers(c.allLayers())
				}
				c.cursorX, c.cursorY = c.clampPointer(c.cursorX, c.cursorY, c.cursorX, c.cursorY)
			}
			if c.workspaceVisible(ctx, false) != nil {
				return nil
			}
			if err := c.publish(ctx); err != nil {
				return nil
			}
		case ev, ok := <-c.ch.Config:
			if !ok {
				c.ch.Config = nil
				continue
			}
			if c.securityCheckpoint(ctx) != nil {
				return nil
			}
			// A new keymap quarantines held keys: their release never
			// comes, so neither repeat nor OSD recognition may outlive a reload.
			c.stopRepeat()
			c.osdCancel()
			if err := c.apply(ev.Config); err != nil {
				select {
				case c.ch.ConfigErrors <- err:
				default:
				}
				continue
			}
			if !c.animOn() {
				c.stopAnimations()
			}
			// A rotation can shrink the layout under a still pointer.
			c.cursorX, c.cursorY = c.clampPointer(c.cursorX, c.cursorY, c.cursorX, c.cursorY)
			c.retargetDrag()
			if c.workspaceVisible(ctx, false) != nil {
				return nil
			}
			if err := c.publish(ctx); err != nil {
				return nil
			}
		case ev, ok := <-c.ch.Input:
			if !ok {
				c.ch.Input = nil
				continue
			}
			if err := c.inputEvent(ctx, ev); err != nil {
				if errors.Is(err, errSecurityChanged) {
					continue
				}
				return err
			}
		}
	}
}

// workspaceVisible settles guests and refills slots on a show. Publication
// subsequently decides whether visible empty workspaces need terminals.
func (c *Core) workspaceVisible(ctx context.Context, shown bool) error {
	c.releaseSlots()
	c.settleGuests()
	return c.spawnSlots(ctx, shown)
}

// layoutApplied reports whether wayland applied the last layout sent, so a
// client started now can bind every output in it.
func (c *Core) layoutApplied() bool {
	return c.ch.Commands == nil || c.sent.outputsApplied == c.sent.outputsSerial
}

// outputsApplied records wayland's acknowledgement of a layout and reports
// whether it is the one terminals waited for.
func (c *Core) outputsApplied(v ports.OutputsApplied) bool {
	if v.Serial != c.sent.outputsSerial || c.sent.outputsApplied == v.Serial {
		return false
	}
	c.sent.outputsApplied = v.Serial
	return true
}

// spawnEmpty requests terminals for visible empty workspaces once wayland
// applied the output layout: a terminal started before its wl_output
// exists finds no monitor and exits. OutputsApplied publishes again.
func (c *Core) spawnEmpty(ctx context.Context) error {
	if c.protectionRequested() || !c.layoutApplied() {
		return nil
	}
	first := c.firstTerminalResolved
	terms := c.fillEmpty()
	issued, err := c.dispatch(ctx, terms)
	if len(terms) > 0 && issued == 0 {
		c.firstTerminalResolved = first
	}
	return err
}

// dispatch sends reqs to the launcher and reports how many it issued.
// From the first request that is not issued (context ended, or the gate
// suppressed the send), the rest are not sent and their claims are cancelled.
func (c *Core) dispatch(ctx context.Context, reqs []domain.SpawnRequest) (issued int, err error) {
	for i, req := range reqs {
		err = ctx.Err()
		if err != nil || !c.trySpawn(ctx, req) {
			for _, suppressed := range reqs[i:] {
				c.cancelClaim(suppressed)
			}
			return i, err
		}
	}
	return len(reqs), err
}

// activate brings a window forward for a valid xdg-activation token. The
// token proves a user action in the requesting client (a click on a link,
// a notification), so unlike other client requests it may move the user
// (the exception to the ADR 011 golden rule).
func (c *Core) activate(ctx context.Context, id WindowID) error {
	before := c.cur().mon.Current()
	if !c.raise(id) {
		return nil
	}
	return c.workspaceVisible(ctx, c.cur().mon.Current() != before)
}

// raise shows the workspace of id on its screen, focuses id there and
// focuses that screen; the caller reports the workspace change. It
// reports false, doing nothing, for a popup or a window on no screen.
func (c *Core) raise(id WindowID) bool {
	s, w := c.screenOf(id)
	if s == nil || c.popups[id] != nil {
		return false
	}
	if w != s.mon.Current() {
		s.mon.show(w)
	}
	w.Activate(id)
	c.focusScreen = c.screenIndex(s.name())
	return true
}

// heldKey names a key for press tracking: by physical key, since Shift
// may be released before the key.
func heldKey(key ports.KeyEvent) string {
	if key.Keycode != 0 {
		return "#" + strconv.FormatUint(uint64(key.Keycode), 10)
	}
	return keyName(key.Keysym)
}
