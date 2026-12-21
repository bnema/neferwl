package domain

import (
	"image"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// DefaultSDRBrightness is the BT.2408 SDR reference white in HDR, in nits.
const DefaultSDRBrightness = 203

// OutputConfig configures one connector. Name is the connector (e.g. "DP-2").
// Mode is "WxH" (highest refresh) or "WxH@Hz" (closest refresh); empty picks the
// monitor's preferred mode. Off disables the connector.
// Every connected output that is not off is used.
// Placement, by precedence: Pos (set at runtime by wlr-output-management),
// then Anchor against another connected output, then automatic: right of
// everything placed so far (never left of 0), at y=0, in config order, then in
// connection order.
// Scale is the output scale (0 means 1); layout works in logical pixels,
// physical = logical × Scale. Placement and offsets use the transformed
// logical size.
// Primary gets the focus and the pointer at startup, wherever it is placed.
// ScaleOnly marks an entry set only by output.<name> subkeys: it
// does not select the connector.
type OutputConfig struct {
	// Virtual declares an SDR virtual output; Mode is required, with 60 Hz when refresh is omitted.
	Virtual bool
	Name    string
	Mode    string
	Off     bool
	Scale   float64
	// Transform is output.<name>.transform; logical size swaps for 90/270.
	Transform BufferTransform
	// Pos is an explicit logical placement set at runtime; nil uses Anchor, else automatic layout.
	Pos *image.Point
	// Anchor places the output against another connected one.
	Anchor        OutputAnchor // RelationNone: automatic
	Primary       bool
	HDR           bool // opt-in to HDR10 on capable outputs
	SDRBrightness int  // nits; default DefaultSDRBrightness

	SDRExpand          SDRExpandMode
	SDRExpandIntensity float64 // default DefaultSDRExpandIntensity; explicit zero disables gain
	SDRExpandPeak      float64 // nits; zero resolves from EDID
	SDRDecode          SDRDecode
	ScaleOnly          bool
	// Inputs binds devices by name using path.Match globs, one per config line.
	Inputs []string
	// KeepFocus keeps an X11 window of this output X11-active (input focus,
	// _NET_ACTIVE_WINDOW) while a native window holds the keyboard elsewhere.
	KeepFocus bool
	// EDIDID gives a virtual output a monitor identity (OutputInfo.EDIDID).
	// Runtime-only (output add --edid-id); never parsed from the config file.
	EDIDID string
}

// OutputSettingsEntry is the entry an output.<name>.<key> line starts
// before any key applies: settings only, with the default SDR values.
func OutputSettingsEntry(name string) OutputConfig {
	return OutputConfig{Name: name, ScaleOnly: true, SDRBrightness: DefaultSDRBrightness, SDRExpandIntensity: DefaultSDRExpandIntensity}
}

// OutputAnchor places an output against another connected one, named by To.
// Offset is in logical pixels, along the shared edge: y for right-of and
// left-of (positive is down), x for above and below (positive is right).
type OutputAnchor struct {
	Relation OutputRelation
	To       string
	Offset   int
}

// LayoutRules are the layout settings shared by the defaults, screens and
// named workspaces. Zero MaxColumns and an empty Overflow inherit.
type LayoutRules struct {
	// MaxColumns is how many columns share the screen at once.
	MaxColumns int
	// Overflow is "scroll" (horizontal scrolling), "fixed" (spiral splits),
	// or "cascade" (vertically scrolling bands of columns).
	Overflow string
}

// Over fills the unset rules of r from base.
func (r LayoutRules) Over(base LayoutRules) LayoutRules {
	if r.MaxColumns == 0 {
		r.MaxColumns = base.MaxColumns
	}
	if r.Overflow == "" {
		r.Overflow = base.Overflow
	}
	return r
}

// OutputLayout is the layout of one screen, matched by connector (DP-2) or
// monitor key.
type OutputLayout struct {
	Output string
	LayoutRules
}

// NavEdge selects the destination of directional focus past a content edge.
type NavEdge uint8

const (
	// NavEdgeScreen limits edge navigation to neighboring screens (the default).
	NavEdgeScreen NavEdge = iota
	// NavEdgeWorkspace also permits workspace hops on the layout's workspace axis.
	NavEdgeWorkspace
)

// Config is the parsed compositor configuration (see the config adapter for keys).
type Config struct {
	// LineageShells extends generic shell/wrapper meeting-point exclusions.
	LineageShells []string
	Keyboard      struct {
		Layout, Variant, Options string
		RepeatRate               int
		RepeatDelay              int
		CmdKey                   string
	}
	Terminal struct {
		Command  []string
		AutoOpen string
	}
	// Xwayland selects the X11 launcher.
	Xwayland XwaylandConfig
	// Startup are commands run once when the session starts, in order.
	// One startup line may hold several, split by SplitCommands.
	Startup    [][]string
	Background struct{ Color string }
	// Font is the path of a TrueType/OpenType font for all compositor-drawn
	// text (tab titles, drop and hint labels); empty is the built-in font.
	Font string
	// FontGen is the generation of the font the app loaded for Font
	// (overlaydraw.FontGen), never read from the file: a reload that
	// loads the same path again (a retry) still changes the config.
	FontGen  uint64
	Floating struct{ Dim float64 }
	// Stash is the strip of windows set aside by toggle-window-stash:
	// Width is the width of its selected window (10 to 90) and Gap the
	// space between it and its neighbors (0 to 10), in percent of the
	// usable width; Dim darkens the neighbors, 0 to 1. Capture puts new
	// windows in the stash while it is shown. SpawnTerminal makes
	// toggle-stash-visible on an empty stash open the terminal in it.
	// Scope says who owns a stash: each workspace, each output or the
	// whole session.
	Stash struct {
		Width, Gap    int
		Dim           float64
		Capture       bool
		SpawnTerminal bool
		Scope         StashScope
	}
	// Border is drawn inside the window edge; Width 0 disables it. Radius is
	// in logical pixels, >= 0 (at most 64 from the file): it rounds floats
	// always and tiles when gaps > 0; the renderer uses SceneWindow.Radius.
	Border struct {
		Radius   int
		Width    int
		Active   string
		Inactive string
	}
	Layout struct {
		Gaps int
		// LayoutRules are the defaults; Outputs override them per screen and
		// named workspaces override them again.
		LayoutRules
		Outputs []OutputLayout
	}
	// InputDevicesConfig holds Touchpad and Mouse, promoted.
	InputDevicesConfig
	// Cursor.HideAfter hides the pointer cursor after this long without
	// motion; the next motion shows it. 0 never hides it.
	Cursor struct{ HideAfter time.Duration }
	// Animations: On enables motion (off lands everything instantly);
	// Slowdown scales every spring's duration, 0.1 to
	// 10 (the config's animations.speed maps to it).
	Animations struct {
		On       bool
		Slowdown float64
	}
	// Navigation is global: edge decisions span workspaces and screens.
	Navigation struct{ Edge NavEdge }
	Focus      struct {
		// FollowMove shows the target workspace after a column or window
		// moves to it.
		FollowMove bool
		// FollowMouse focuses the window the pointer moves into; keyboard
		// focus changes hold until the pointer enters another window.
		FollowMouse      bool
		FollowMouseDelay time.Duration
		// Flash briefly draws an inner border on the entity an action changed
		// (window or column). FlashWidth is in logical pixels (1 to 8),
		// FlashOpacity the starting opacity (0.1 to 1), FlashDuration the fade
		// (50ms to 1s, not scaled by Animations.Slowdown), FlashColor #rrggbb or
		// empty for Border.Active.
		PositionHint  bool
		Flash         bool
		FlashWidth    int
		FlashOpacity  float64
		FlashDuration time.Duration
		FlashColor    string
	}
	// OSD is the window info overlay: holding the cmd key shows it,
	// double-tapping cmd or the osd-pin action keeps it shown.
	OSD struct {
		// Enable (osd.enable) turns the hold, the double tap and osd-pin on.
		Enable bool
	}
	// Help is the keyboard shortcut sheet shown by toggle-help.
	Help struct {
		// Enable (help.enable) turns toggle-help and its default bind on.
		Enable bool
		// Anchor (help.anchor) is where the sheet sits on the output.
		Anchor OverlayAnchor
		// DefaultBind is the combo of the default toggle-help bind, in
		// Binds, when the user did not set it; empty otherwise. It yields
		// to a user bind on the same key event's unshifted key or physical
		// key, whatever the layout puts "?" on.
		DefaultBind string
	}
	// Control configures the control socket. Desktop opens the DRM
	// desktop session's socket (control.desktop); it is off by default and
	// read at startup only: a reload keeps the startup value. Headless
	// sessions ignore it.
	Control struct{ Desktop bool }
	// Hint configures keyboard hint mode (action hint).
	Hint struct {
		// Enable turns hint mode on (hint.enable). It is
		// read at startup: a reload keeps the startup value.
		Enable    bool
		Sources   []HintSource // ordered startup-only chain
		LinksOnly bool         // hint.targets
		TextClick Mods         // hint.text-click
		// Capture shows the labels in the captures requested by Wayland
		// clients (hint.capture); the compositor's own scans never see them.
		Capture                bool
		Size                   float64 // logical pixels; zero selects automatic density sizing
		Background, Foreground string  // empty derives from Border.Active
		// Detector is the nefer-hints binary (hint.detector): a path, or a
		// name looked up in PATH. Model is the directory of its model files
		// (hint.model), with a leading ~/ already expanded. Threshold is the
		// minimum detection score (hint.threshold, 0.01 to 0.99); zero leaves
		// it unset, using model.json or the runner default. All three
		// are read at startup.
		Detector, Model string
		Threshold       float64
	}
	// Workspaces are declared with workspace.<name>.* keys, in first-seen order.
	Workspaces []WorkspaceConfig
	// Rules are the window rules (rule.<name>.* keys), in first-seen order.
	Rules []WindowRule
	// Outputs selects and configures physical displays (drm backend).
	Outputs []OutputConfig
	Binds   map[string]string
	// Unbound are the combos set to "none" in the default table, sorted:
	// a key event matching one also skips Help.DefaultBind.
	Unbound []string
	// Modes are the bind modes (mode.<name>.bind.* keys): mode name, then
	// combo to action chain, like Binds.
	Modes map[string]map[string]string
	// DRM selects devices at startup; changes require a restart.
	DRM    struct{ Devices, Ignore []string }
	Render struct {
		// Device and MultiGPU are startup-only; changes require a restart.
		Device, MultiGPU string
		DirectScanout    bool
		// Tearing honours wp_tearing_control_v1 in direct scanout; VRR
		// turns variable refresh on while a buffer is scanned out.
		Tearing, VRR bool
		// VRRFlipGap is the minimum time between a game frame's flip and
		// the next frame commit under VRR (0: off). It works around
		// flips that land at the panel's slowest refresh.
		VRRFlipGap time.Duration
	}
	Performance struct{ Realtime bool }
	// Drop is the tile drag-and-drop policy (drop.* keys): global, then per
	// output (drop.<output>.* keys, in first-seen order).
	Drop struct {
		DropPolicy
		Outputs []OutputDrop
	}
	Log struct {
		Level string
		Debug []string
	}
}

// PointerConfig holds the settings mice and touchpads share. NaturalScroll
// moves the content with the fingers or the wheel instead of against them.
// AccelSpeed (-1 to 1) and AccelProfile (AccelAdaptive or AccelFlat) set the
// pointer speed. LeftHanded swaps the left and right buttons.
type PointerConfig struct {
	NaturalScroll bool
	AccelSpeed    float64
	AccelProfile  string
	LeftHanded    bool
}

// TouchpadConfig configures touchpads: the shared pointer settings
// (NaturalScroll also applies to two-finger scroll and swipes), plus Tap,
// which clicks on a tap (one finger left, two right, three middle), and
// ScrollFactor, which multiplies two-finger scroll.
type TouchpadConfig struct {
	PointerConfig
	Tap          bool
	ScrollFactor float64
}

// InputDevicesConfig is the live configuration of the input devices, sent to
// the input adapter as one value. It is comparable.
type InputDevicesConfig struct {
	Touchpad TouchpadConfig
	Mouse    PointerConfig
}

// Pointer acceleration profiles, for mice and touchpads.
const (
	AccelAdaptive = "adaptive"
	AccelFlat     = "flat"
)

// WorkspaceConfig declares a bind-only named workspace, outside the numbered list.
// Zero MaxColumns and an empty Overflow use the layout.* defaults.
type WorkspaceConfig struct {
	Name string
	// Monitor is the home monitor: a connector name (DP-2) or a monitor key
	// ("make model serial"); empty follows the focused output when shown.
	Monitor string
	// Size overrides the workspace's logical width and height. Zero inherits
	// the monitor; its scale is always inherited.
	Size [2]int
	// Slots are the declared columns (workspace.<name>.column.N), by N.
	Slots []SlotConfig
	LayoutRules
	// Drop overrides the drop policy (workspace.<name>.drop.* keys).
	Drop DropPolicy
}

// OutputDrop is the drop policy of outputs matching Output.
type OutputDrop struct {
	Output string
	DropPolicy
}

// CommandSeparator separates startup commands and bind action chains:
// "startup = waybar; mako" starts both, without waiting, and
// "bind.x = a; b" runs action a then action b.
const CommandSeparator = ";"

// SplitCommands splits v on CommandSeparator, then each command on
// whitespace. Empty commands are skipped; no shell is involved.
func SplitCommands(v string) [][]string {
	var commands [][]string
	for part := range strings.SplitSeq(v, CommandSeparator) {
		if argv := strings.Fields(part); len(argv) > 0 {
			commands = append(commands, argv)
		}
	}
	return commands
}

// SplitActions splits a bind action chain on CommandSeparator. Each action
// is trimmed; empty actions are dropped.
func SplitActions(v string) []string {
	var actions []string
	for part := range strings.SplitSeq(v, CommandSeparator) {
		if a := strings.TrimSpace(part); a != "" {
			actions = append(actions, a)
		}
	}
	return actions
}

// SlotConfig reserves column N of a workspace for the window of one command.
// neferwl spawns the command at startup; the window it opens goes to the
// slot. Cells is its width in cells, a cell being one max-columns-th of
// the usable width (1 to 16; 0 shares the width with the other columns).
type SlotConfig struct {
	Index int
	Cells int
	Argv  []string
}

// WindowRule places the windows whose app ID it matches when they first map.
// Matching rules merge in config order, a later rule winning per field.
type WindowRule struct {
	SDRExpand          *SDRExpandRule
	SDRExpandIntensity *float64
	SDRExpandPeak      *float64
	SDRDecode          *SDRDecode

	Name string
	// AppID matches the whole app ID (the config anchors it).
	AppID *regexp.Regexp
	// Title optionally matches the window title (unanchored).
	Title *regexp.Regexp
	// Floating forces a window to float (true) or to tile (false); nil leaves it.
	Floating *bool
	// Workspace is a 1-based number of a numbered workspace or the name of a
	// declared one; empty leaves it.
	Workspace string
	// Output is a connector (DP-2) or a monitor key ("make model serial").
	Output string
	// Cells is the width in cells of the new column of a tiled window
	// (1 to 16; 0 leaves it automatic).
	Cells int
}

// OutputRelation is the side of another output where an output is placed.
type OutputRelation uint8

const (
	RelationNone OutputRelation = iota
	RelationRightOf
	RelationLeftOf
	RelationAbove
	RelationBelow
)

// Equal reports value equality. Nil and empty collections are distinct.
// Pointer-valued configuration is compared by its value, not its address.
func (c Config) Equal(o Config) bool {
	if !equalSlice(c.LineageShells, o.LineageShells) || !equalSlice(c.Terminal.Command, o.Terminal.Command) ||
		!equalSliceFunc(c.Startup, o.Startup, equalSlice[[]string]) ||
		!equalSlice(c.Layout.Outputs, o.Layout.Outputs) ||
		!equalSlice(c.Drop.Outputs, o.Drop.Outputs) ||
		!equalSlice(c.Hint.Sources, o.Hint.Sources) ||
		!equalSliceFunc(c.Workspaces, o.Workspaces, workspaceConfigEqual) ||
		!equalSliceFunc(c.Rules, o.Rules, windowRuleEqual) ||
		!equalSliceFunc(c.Outputs, o.Outputs, outputConfigEqual) ||
		((c.Binds == nil) != (o.Binds == nil) || !maps.Equal(c.Binds, o.Binds)) ||
		((c.Modes == nil) != (o.Modes == nil) || !maps.EqualFunc(c.Modes, o.Modes, maps.Equal[map[string]string])) ||
		!equalSlice(c.Unbound, o.Unbound) ||
		!equalSlice(c.DRM.Devices, o.DRM.Devices) ||
		!equalSlice(c.DRM.Ignore, o.DRM.Ignore) ||
		!equalSlice(c.Log.Debug, o.Log.Debug) {
		return false
	}
	// Compare scalar groups and the scalar parts of collection-bearing groups.
	return c.Keyboard == o.Keyboard && c.Terminal.AutoOpen == o.Terminal.AutoOpen &&
		c.Xwayland == o.Xwayland && c.Background == o.Background && c.Font == o.Font && c.FontGen == o.FontGen && c.Floating == o.Floating &&
		c.Stash == o.Stash && c.Control == o.Control && c.Border == o.Border && c.Layout.Gaps == o.Layout.Gaps &&
		c.Layout.LayoutRules == o.Layout.LayoutRules && c.InputDevicesConfig == o.InputDevicesConfig &&
		c.Cursor == o.Cursor && c.Animations == o.Animations && c.Navigation == o.Navigation && c.Focus == o.Focus && c.OSD == o.OSD && c.Help == o.Help &&
		hintConfigScalars(c) == hintConfigScalars(o) && c.Render == o.Render &&
		c.Performance == o.Performance && c.Drop.DropPolicy == o.Drop.DropPolicy && c.Log.Level == o.Log.Level
}

func hintConfigScalars(c Config) struct {
	Enable, LinksOnly, Capture              bool
	TextClick                               Mods
	Size                                    float64
	Background, Foreground, Detector, Model string
	Threshold                               float64
} {
	return struct {
		Enable, LinksOnly, Capture              bool
		TextClick                               Mods
		Size                                    float64
		Background, Foreground, Detector, Model string
		Threshold                               float64
	}{c.Hint.Enable, c.Hint.LinksOnly, c.Hint.Capture, c.Hint.TextClick, c.Hint.Size,
		c.Hint.Background, c.Hint.Foreground, c.Hint.Detector, c.Hint.Model, c.Hint.Threshold}
}

func workspaceConfigEqual(a, b WorkspaceConfig) bool {
	return a.Name == b.Name && a.Monitor == b.Monitor && a.Size == b.Size &&
		a.LayoutRules == b.LayoutRules && a.Drop == b.Drop && equalSliceFunc(a.Slots, b.Slots, func(a, b SlotConfig) bool {
		return a.Index == b.Index && a.Cells == b.Cells && equalSlice(a.Argv, b.Argv)
	})
}

func windowRuleEqual(a, b WindowRule) bool {
	if (a.AppID == nil) != (b.AppID == nil) {
		return false
	}
	if a.AppID != nil && a.AppID.String() != b.AppID.String() {
		return false
	}
	if (a.Title == nil) != (b.Title == nil) {
		return false
	}
	if a.Title != nil && a.Title.String() != b.Title.String() {
		return false
	}
	if !equalPointer(a.Floating, b.Floating) {
		return false
	}
	if !equalPointer(a.SDRExpand, b.SDRExpand) || !equalPointer(a.SDRExpandIntensity, b.SDRExpandIntensity) || !equalPointer(a.SDRExpandPeak, b.SDRExpandPeak) || !equalPointer(a.SDRDecode, b.SDRDecode) {
		return false
	}
	a.SDRExpand, b.SDRExpand = nil, nil
	a.SDRExpandIntensity, b.SDRExpandIntensity = nil, nil
	a.SDRExpandPeak, b.SDRExpandPeak = nil, nil
	a.SDRDecode, b.SDRDecode = nil, nil
	a.AppID, b.AppID = nil, nil
	a.Title, b.Title = nil, nil
	a.Floating, b.Floating = nil, nil
	return a == b
}

func outputConfigEqual(a, b OutputConfig) bool {
	return equalPointer(a.Pos, b.Pos) && equalSlice(a.Inputs, b.Inputs) &&
		a.Virtual == b.Virtual && a.Name == b.Name && a.Mode == b.Mode && a.Off == b.Off &&
		a.Scale == b.Scale && a.Transform == b.Transform && a.Anchor == b.Anchor &&
		a.Primary == b.Primary && a.HDR == b.HDR && a.SDRBrightness == b.SDRBrightness &&
		a.SDRExpand == b.SDRExpand && a.SDRExpandIntensity == b.SDRExpandIntensity &&
		a.SDRExpandPeak == b.SDRExpandPeak && a.SDRDecode == b.SDRDecode &&
		a.ScaleOnly == b.ScaleOnly && a.KeepFocus == b.KeepFocus && a.EDIDID == b.EDIDID
}

func equalPointer[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalSlice[S ~[]E, E comparable](a, b S) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}
func equalSliceFunc[S ~[]E, E any](a, b S, equal func(E, E) bool) bool {
	return (a == nil) == (b == nil) && slices.EqualFunc(a, b, equal)
}

// XwaylandBackend selects how X11 clients are served.
type XwaylandBackend uint8

const (
	XwaylandOff XwaylandBackend = iota
	XwaylandSatellite
	XwaylandBuiltin
)

// XwaylandConfig selects the launcher and its executable.
type XwaylandConfig struct {
	Backend XwaylandBackend
	Binary  string
	// XSettings (xwayland.xsettings) turns the XSETTINGS manager of the
	// built-in XWM on.
	XSettings bool
}

// XwaylandSettings is the plain data the built-in XWM publishes to X11
// clients; the app fills it from the config and the environment.
type XwaylandSettings struct {
	// XSettings turns the XSETTINGS manager on.
	XSettings bool
	// CursorTheme and CursorSize are XCURSOR_THEME and XCURSOR_SIZE
	// (published as Gtk/CursorThemeName and Gtk/CursorThemeSize).
	CursorTheme string
	CursorSize  int
	// RootCursor sets a cursor on the X root window. Cursor is its image
	// (premultiplied ARGB8888, little-endian); empty uses the X "left_ptr" glyph.
	RootCursor bool
	Cursor     CursorImage
}

// ConfigWarning is a non-fatal diagnostic about an applied configuration:
// the config is in effect, a part of it does nothing. Component names the
// subsystem that logs it.
type ConfigWarning struct {
	Component, Msg string
}

func (w ConfigWarning) Error() string { return w.Msg }
