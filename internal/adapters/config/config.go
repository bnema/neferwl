// Package config reads the flat `key = value` config file (ADR 012).

package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"bnema.dev/kvconf"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
)

// maxVRRFlipGap bounds render.vrr-flip-gap below one refresh of a slow
// VRR panel (48 Hz: 20.8 ms).
const maxVRRFlipGap = 10 * time.Millisecond

// maxCursorHideAfter bounds cursor.hide-after.
const maxCursorHideAfter = time.Hour

// defaultHelpBind is the parsed combo of the default toggle-help bind.
const defaultHelpBind = "Cmd+Shift+question"

// defaultBinds use the config syntax and go through the same parser as user binds.
var defaultBinds = []struct{ combo, action string }{
	{"cmd+return", "spawn-terminal"},
	{"cmd+left", "focus-column-left"},
	{"cmd+right", "focus-column-right"},
	{"cmd+up", "focus-window-up"},
	{"cmd+down", "focus-window-down"},
	{"cmd+shift+left", "move-column-left"},
	{"cmd+shift+right", "move-column-right"},
	{"cmd+bracketleft", "consume-or-expel-window-left"},
	{"cmd+bracketright", "consume-or-expel-window-right"},
	{"cmd+r", "cycle-column-width"},
	{"cmd+f", "maximize-column"},
	{"cmd+t", "toggle-column-tabbed"},
	{"cmd+shift+bracketleft", "tab-window-left"},
	{"cmd+shift+bracketright", "tab-window-right"},
	{"cmd+shift+f", "toggle-fullscreen"},
	{"cmd+s", "toggle-stash-visible"},
	{"cmd+shift+s", "toggle-window-stash"},
	{"cmd+o", "toggle-overview"},
	{"cmd+tab", "switch-column-next"},
	{"cmd+shift+tab", "switch-column-prev"},
	{"cmd+q", "close-window"},
	{"ctrl+alt+backspace", "quit"},
	{"ctrl+cmd+space", "spawn fuzzel"},
	{"cmd+pageup", "focus-workspace-prev"},
	{"cmd+pagedown", "focus-workspace-next"},
	{"cmd+shift+pageup", "move-column-to-workspace-prev"},
	{"cmd+shift+pagedown", "move-column-to-workspace-next"},
	{"cmd+ctrl+left", "focus-monitor-left"},
	{"cmd+ctrl+right", "focus-monitor-right"},
	{"cmd+ctrl+up", "focus-monitor-up"},
	{"cmd+ctrl+down", "focus-monitor-down"},
	{"cmd+ctrl+shift+left", "move-workspace-to-monitor-left"},
	{"cmd+ctrl+shift+right", "move-workspace-to-monitor-right"},
	{"cmd+shift+up", "move-window-up"},
	{"cmd+shift+down", "move-window-down"},
	{"cmd+alt+left", "set-column-width -1"},
	{"cmd+alt+right", "set-column-width +1"},
	{"cmd+alt+up", "set-window-height -10%"},
	{"cmd+alt+down", "set-window-height +10%"},
	{"cmd+ctrl+shift+up", "move-workspace-prev"},
	{"cmd+ctrl+shift+down", "move-workspace-next"},
	{"cmd+shift+space", "toggle-floating"},
	{"cmd+shift+question", "toggle-help"},
}

// helpAnchors are the help.anchor values.
var helpAnchors = map[string]domain.OverlayAnchor{
	"top-left": domain.AnchorTopLeft, "top-center": domain.AnchorTopCenter, "top-right": domain.AnchorTopRight,
	"bottom-left": domain.AnchorBottomLeft, "bottom-center": domain.AnchorBottomCenter, "bottom-right": domain.AnchorBottomRight,
	"center": domain.AnchorCenter,
}
var color = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// columnStep is the +N or -N step of set-column-width, in cells, N from 1
// to 16; heightStep is the +N% or -N% step of set-window-height, N from 1
// to 100.
var (
	columnStep = regexp.MustCompile(`^[+-]([1-9]|1[0-6])$`)
	heightStep = regexp.MustCompile(`^[+-]([1-9][0-9]?|100)%$`)
)

// namedKeys maps lowercase names to xkb keysym names so binds are case-insensitive.
var namedKeys = map[string]string{
	"return": "Return", "enter": "Return", "space": "space", "tab": "Tab", "escape": "Escape", "esc": "Escape",
	"backspace": "BackSpace", "delete": "Delete", "insert": "Insert", "home": "Home", "end": "End",
	"pageup": "Prior", "prior": "Prior", "pagedown": "Next", "next": "Next", "print": "Print",
	"left": "Left", "right": "Right", "up": "Up", "down": "Down",
}

// Warning is a non-fatal problem at one line; the key keeps its default.
type Warning struct {
	Line int
	Msg  string
}

func (w Warning) String() string { return fmt.Sprintf("line %d: %s", w.Line, w.Msg) }

func DefaultPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			base = filepath.Join(home, ".config")
		}
	}
	return filepath.Join(base, "neferwl", "config")
}

func Defaults() domain.Config {
	var c domain.Config
	c.Keyboard.RepeatRate = 25
	c.Keyboard.RepeatDelay = 600
	c.Keyboard.CmdKey = "super"
	c.Terminal.Command = strings.Fields(os.Getenv("TERMINAL"))
	if len(c.Terminal.Command) == 0 {
		c.Terminal.Command = []string{"foot"}
	}
	c.Terminal.AutoOpen = "first"
	// Hint mode is off unless the config turns it on.
	c.Hint.Enable = false
	c.Hint.Sources = []domain.HintSource{domain.HintSourceATSPI, domain.HintSourceOCR}
	c.Hint.TextClick = domain.ModCtrl | domain.ModShift
	c.Hint.Detector = defaultHintDetector
	c.Hint.Model = defaultHintModel()
	c.Xwayland = domain.XwaylandConfig{Backend: domain.XwaylandBuiltin, Binary: "Xwayland", XSettings: true}
	c.Background.Color = "#111111"
	c.Floating.Dim = 0.3
	c.Stash.Width = 80
	c.Stash.Gap = 2
	c.Stash.Dim = 0.5
	c.Stash.Capture = true
	c.Stash.SpawnTerminal = true
	c.Border.Width = 2
	c.Border.Active = "#808080"
	c.Border.Inactive = "#111111"
	c.Layout.MaxColumns = 2
	c.Layout.Overflow = "cascade"
	c.Touchpad.Tap = true
	c.Touchpad.AccelProfile = domain.AccelAdaptive
	c.Touchpad.ScrollFactor = 1
	c.Mouse.AccelProfile = domain.AccelAdaptive
	c.Cursor.HideAfter = 5 * time.Second
	// Animations are on unless the config turns them off.
	c.Animations.On = true
	c.Animations.Slowdown = normalSlowdown
	c.Focus.FollowMouseDelay = 150 * time.Millisecond
	c.Focus.PositionHint = true
	c.OSD.Enable = true
	c.Help.Enable = true
	c.Help.Anchor = domain.AnchorBottomRight
	c.Help.DefaultBind = defaultHelpBind
	c.Focus.Flash = true
	c.Focus.FlashWidth = 2
	c.Focus.FlashOpacity = 0.6
	c.Focus.FlashDuration = 200 * time.Millisecond
	c.Binds = map[string]string{}
	for _, b := range defaultBinds {
		combos := []string{b.combo}
		// Every arrow bind has a vim twin: h j k l.
		for arrow, vim := range map[string]string{"left": "h", "down": "j", "up": "k", "right": "l"} {
			if base, ok := strings.CutSuffix(b.combo, "+"+arrow); ok {
				combos = append(combos, base+"+"+vim)
			}
		}
		for _, s := range combos {
			combo, err := parseCombo(s)
			if err != nil {
				panic(err)
			}
			c.Binds[combo] = b.action
		}
	}
	// Digits and zoom use physical keys (evdev codes 2-10, 12, 13), so they
	// work the same on AZERTY, QWERTZ or Dvorak.
	for combo, action := range map[string]string{"cmd+code:13": "scale-up", "cmd+code:12": "scale-down"} {
		canon, _ := parseCombo(combo)
		c.Binds[canon] = action
	}
	for n := 1; n <= 9; n++ {
		focus, _ := parseCombo(fmt.Sprintf("cmd+code:%d", n+1))
		move, _ := parseCombo(fmt.Sprintf("cmd+shift+code:%d", n+1))
		c.Binds[focus] = fmt.Sprintf("focus-workspace %d", n)
		c.Binds[move] = fmt.Sprintf("move-column-to-workspace %d", n)
	}
	c.Render.MultiGPU = "auto"
	c.Render.DirectScanout = true
	c.Render.Tearing = true
	c.Render.VRR = true
	c.Render.VRRFlipGap = time.Millisecond
	c.Performance.Realtime = true
	c.Log.Level = "info"
	c.Log.Debug = []string{}
	return c
}

// LoadDefault loads DefaultPath; a missing file means defaults.
func LoadDefault() (domain.Config, []Warning, error) {
	c, w, err := Load(DefaultPath())
	if errors.Is(err, fs.ErrNotExist) {
		return Defaults(), nil, nil
	}
	return c, w, err
}

// Load reads a config file. The error is only for I/O; bad lines become warnings.
func Load(path string) (domain.Config, []Warning, error) {
	c, _, w, err := loadFile(path)
	if err != nil {
		return Defaults(), nil, err
	}
	return c, w, nil
}

// loadFile reads path without blocking on a FIFO or device, then parses it.
func loadFile(path string) (domain.Config, map[string]string, []Warning, error) {
	data, err := kvconf.ReadFile(path, kvconf.Options{MaxBytes: -1})
	if err != nil {
		return domain.Config{}, nil, nil, err
	}
	return parseBytes(data)
}

// maxOutputOffset bounds output.<name>.offset (logical px), far beyond any
// real layout but small enough that placement arithmetic cannot overflow.
const maxOutputOffset = 65536

// outputRelations lists the relation suffixes, tried in order.
var outputRelations = [...]struct {
	suffix string
	rel    domain.OutputRelation
}{
	{".right-of", domain.RelationRightOf},
	{".left-of", domain.RelationLeftOf},
	{".above", domain.RelationAbove},
	{".below", domain.RelationBelow},
}

// outputRelation splits "<output>.right-of" (left-of, above, below) into the
// relation and the output name.
func outputRelation(name string) (domain.OutputRelation, string, bool) {
	for _, r := range outputRelations {
		if base, ok := strings.CutSuffix(name, r.suffix); ok {
			return r.rel, base, true
		}
	}
	return domain.RelationNone, "", false
}

// checkOutputAnchors warns about an offset without a relation, then drops the
// relations that form a cycle (every output of the cycle, one warning each),
// and warns about outputs sharing the same relation, reference and offset.
// Core places a cycle automatically anyway; runtime overrides never create
// relations, so this is the only place to detect them.
func checkOutputAnchors(outputs []domain.OutputConfig, relKeys map[string]string, offsetLines, seen map[string]int) []Warning {
	var warnings []Warning
	for _, o := range outputs {
		if line, ok := offsetLines[o.Name]; ok && o.Anchor.Relation == domain.RelationNone {
			warnings = append(warnings, Warning{Line: line, Msg: fmt.Sprintf("output.%s.offset: ignored without a relation (right-of, left-of, above, below)", o.Name)})
		}
	}
	byName := make(map[string]*domain.OutputConfig, len(outputs))
	for i := range outputs {
		byName[outputs[i].Name] = &outputs[i]
	}
	var cycle []*domain.OutputConfig
	for i := range outputs {
		for cur, steps := &outputs[i], 0; steps <= len(outputs); steps++ {
			if cur.Anchor.Relation == domain.RelationNone {
				break
			}
			if cur = byName[cur.Anchor.To]; cur == nil {
				break
			}
			if cur == &outputs[i] {
				cycle = append(cycle, cur)
				break
			}
		}
	}
	for _, o := range cycle {
		key := relKeys[o.Name]
		warnings = append(warnings, Warning{Line: seen[key], Msg: fmt.Sprintf("%s: relation cycle, ignored", key)})
		o.Anchor.Relation, o.Anchor.To = domain.RelationNone, ""
	}
	// Two outputs with the same relation, reference and offset overlap.
	for i, o := range outputs {
		if o.Anchor.Relation == domain.RelationNone {
			continue
		}
		for _, prev := range outputs[:i] {
			if prev.Anchor == o.Anchor {
				warnings = append(warnings, Warning{Line: seen[relKeys[o.Name]], Msg: fmt.Sprintf("output.%s: same relation as output.%s; both get the same position", o.Name, prev.Name)})
				break
			}
		}
	}
	return warnings
}

// Parse reads `key = value` lines on top of the defaults.
func Parse(r io.Reader) (domain.Config, []Warning, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Defaults(), nil, err
	}
	c, _, w, err := parseBytes(data)
	return c, w, err
}

// parseBytes also returns the effective key/value pairs, used to log what
// changed on reload.
func parseBytes(data []byte) (domain.Config, map[string]string, []Warning, error) {
	c := Defaults()
	var warnings []Warning
	raw := map[string]string{}
	seen := map[string]int{}
	outputs := map[string]int{}
	relKeys := map[string]string{}  // output -> key of its relation
	offsetLines := map[string]int{} // output -> line of its offset
	workspaces := map[string]int{}
	rules := map[string]*ruleEntry{}
	var ruleOrder []*ruleEntry
	// An invalid byte (a Latin-1 comment, say) costs a warning, not the
	// whole file: the rest still applies, like any other bad line.
	if !utf8.Valid(data) {
		line := 1
		for _, l := range bytes.Split(data, []byte("\n")) {
			if !utf8.Valid(l) {
				break
			}
			line++
		}
		data = bytes.ToValidUTF8(data, []byte("\uFFFD"))
		warnings = append(warnings, Warning{Line: line, Msg: "not valid UTF-8; invalid bytes replaced"})
	}
	// kvconf owns the line syntax; the values stay raw (neferwl has no
	// quoting) and repeated keys are reported below with their own wording.
	entries, lineWarnings, err := kvconf.ParseBytes(data, kvconf.Options{AllowDuplicates: true, RawValues: true, MaxBytes: -1, MaxLine: -1})
	if err != nil {
		return c, raw, nil, err
	}
	for _, w := range lineWarnings {
		warnings = append(warnings, Warning{Line: w.Line, Msg: w.Msg})
	}
	declared := declaredModes(entries)
	emptyModeWarned := map[string]bool{}
	for _, e := range entries {
		n, key, value := e.Line, e.Key, e.Value
		warn := func(format string, a ...any) {
			warnings = append(warnings, Warning{Line: n, Msg: fmt.Sprintf(format, a...)})
		}
		// bindEntry checks a bind line and, when record is set, records it
		// under prefix+canon.
		bindEntry := func(prefix, combo string, record bool) (canon, action string, ok bool) {
			canon, action, err := checkBindLine(combo, value, declared)
			if err != nil {
				warn("%s: %v", key, err)
				return "", "", false
			}
			if !record {
				return canon, action, true
			}
			k := prefix + canon
			if prev, dup := seen[k]; dup {
				warn("%s: overrides line %d", k, prev)
			}
			seen[k] = n
			raw[k] = action
			return canon, action, true
		}
		if combo, ok := strings.CutPrefix(key, "bind."); ok {
			if canon, action, ok := bindEntry("bind.", combo, true); ok {
				c.Binds[canon] = action
			}
			continue
		}
		if rest, ok := strings.CutPrefix(key, "mode."); ok {
			name, combo, ok := strings.Cut(rest, ".bind.")
			switch {
			case !ok:
				warn("%s: write mode.<name>.bind.<keys>", key)
				continue
			case name == "default":
				warn("%s: use bind.%s", key, combo)
				continue
			case !workspaceName.MatchString(name):
				warn("%s: mode name must be letters, digits, - or _", key)
				continue
			}
			canon, action, ok := bindEntry("mode."+name+".bind.", combo, declared[name])
			if !declared[name] {
				// Lines of a mode with no usable bind are not recorded.
				if !emptyModeWarned[name] {
					emptyModeWarned[name] = true
					warn("mode.%s: no binds left", name)
				}
				continue
			}
			if !ok {
				continue
			}
			if c.Modes == nil {
				c.Modes = map[string]map[string]string{}
			}
			if c.Modes[name] == nil {
				c.Modes[name] = map[string]string{}
			}
			c.Modes[name][canon] = action
			continue
		}
		override := func() {
			if prev, dup := seen[key]; dup {
				warn("%s: overrides line %d", key, prev)
			}
			seen[key] = n
			raw[key] = value
		}
		if name, ok := strings.CutPrefix(key, "output."); ok {
			entry := func() *domain.OutputConfig {
				if i, ok := outputs[name]; ok {
					return &c.Outputs[i]
				}
				outputs[name] = len(c.Outputs)
				c.Outputs = append(c.Outputs, domain.OutputSettingsEntry(name))
				return &c.Outputs[len(c.Outputs)-1]
			}
			if base, ok := strings.CutSuffix(name, ".input"); ok {
				if _, err := path.Match(value, ""); err != nil || value == "" {
					warn("%s: expected a non-empty device name glob (path.Match syntax)", key)
					continue
				}
				name = base
				// Unlike scalar keys, each valid input line adds one glob.
				seen[key], raw[key] = n, value
				e := entry()
				e.Inputs = append(e.Inputs, value)
				continue
			}
			if base, ok := strings.CutSuffix(name, ".primary"); ok {
				name = base
				b, err := onOff(value)
				if err != nil {
					warn("%s: %v", key, err)
					continue
				}
				override()
				entry().Primary = b
				continue
			}
			if base, ok := strings.CutSuffix(name, ".keep-focus"); ok {
				name = base
				b, err := onOff(value)
				if err != nil {
					warn("%s: %v", key, err)
					continue
				}
				override()
				entry().KeepFocus = b
				continue
			}
			if base, ok := strings.CutSuffix(name, ".hdr"); ok {
				name = base
				b, err := onOff(value)
				if err != nil {
					warn("%s: %v", key, err)
					continue
				}
				override()
				entry().HDR = b
				continue
			}
			handled := false
			for _, field := range []string{"sdr-expand", "sdr-expand-intensity", "sdr-expand-peak", "sdr-decode"} {
				if base, ok := strings.CutSuffix(name, "."+field); ok {
					handled = true
					var parsed domain.OutputConfig
					if err := setOutputExpansion(&parsed, field, value); err != nil {
						warn("%s: %v", key, err)
						break
					}
					name = base
					override()
					e := entry()
					switch field {
					case "sdr-expand":
						e.SDRExpand = parsed.SDRExpand
					case "sdr-expand-intensity":
						e.SDRExpandIntensity = parsed.SDRExpandIntensity
					case "sdr-expand-peak":
						e.SDRExpandPeak = parsed.SDRExpandPeak
					case "sdr-decode":
						e.SDRDecode = parsed.SDRDecode
					}
					break
				}
			}
			if handled {
				continue
			}
			if base, ok := strings.CutSuffix(name, ".sdr-brightness"); ok {
				name = base
				nits, err := strconv.Atoi(value)
				if err != nil || nits < 80 || nits > 1000 {
					warn("%s: must be between 80 and 1000", key)
					continue
				}
				override()
				entry().SDRBrightness = nits
				continue
			}
			if base, ok := strings.CutSuffix(name, ".offset"); ok {
				name = base
				off, err := strconv.Atoi(value)
				if err != nil || off < -maxOutputOffset || off > maxOutputOffset {
					warn("%s: must be an integer between -%d and %d", key, maxOutputOffset, maxOutputOffset)
					continue
				}
				override()
				entry().Anchor.Offset = off
				offsetLines[name] = n
				continue
			}
			if rel, base, ok := outputRelation(name); ok {
				name = base
				if value == "" {
					warn("%s: expected an output name", key)
					continue
				}
				if value == name {
					warn("%s: an output cannot be placed relative to itself", key)
					continue
				}
				if prev, ok := relKeys[name]; ok && prev != key {
					warn("%s: overrides line %d (%s)", key, seen[prev], prev)
					delete(raw, prev)
					// Stale lines of the other relation keys must not trigger a
					// second override warning from override() or a later switch.
					delete(seen, prev)
					delete(seen, key)
				}
				override()
				relKeys[name] = key
				a := &entry().Anchor
				a.Relation, a.To = rel, value
				continue
			}
			if base, ok := strings.CutSuffix(name, ".scale"); ok {
				name = base
				s, err := parseScale(value)
				if err != nil {
					warn("%s: %v", key, err)
					continue
				}
				override()
				entry().Scale = s
				continue
			}
			if base, ok := strings.CutSuffix(name, ".transform"); ok {
				name = base
				t, err := parseTransform(value)
				if err != nil {
					warn("%s: %v", key, err)
					continue
				}
				override()
				entry().Transform = t
				continue
			}
			o := domain.OutputConfig{Name: name}
			if fields := strings.Fields(value); len(fields) > 0 && fields[0] == "virtual" {
				if !domain.ValidOutputName(name) {
					warn("%s: virtual output name must be letters, digits, ., _ or - and not . or ..", key)
					continue
				}
				if len(fields) != 2 {
					warn("%s: expected virtual WxH[@Hz]", key)
					continue
				}
				if _, err := domain.ParseOutputMode(fields[1]); err != nil {
					warn("%s: virtual %v", key, err)
					continue
				}
				o.Virtual, o.Mode = true, fields[1]
			} else if value == "off" {
				o.Off = true
			} else if _, _, _, err := ParseMode(value); err != nil {
				warn("%s: %v", key, err)
				continue
			} else if value != "preferred" {
				o.Mode = value
			}
			override()
			e := entry()
			o.Scale, o.Transform, o.Primary, o.HDR, o.SDRBrightness, o.Anchor = e.Scale, e.Transform, e.Primary, e.HDR, e.SDRBrightness, e.Anchor
			o.SDRExpand, o.SDRExpandIntensity, o.SDRExpandPeak, o.SDRDecode = e.SDRExpand, e.SDRExpandIntensity, e.SDRExpandPeak, e.SDRDecode
			o.Inputs, o.KeepFocus = e.Inputs, e.KeepFocus
			*e = o
			continue
		}
		if rest, ok := strings.CutPrefix(key, "workspace."); ok {
			name, field, _ := strings.Cut(rest, ".")
			if !workspaceName.MatchString(name) {
				warn("%s: workspace name must be letters, digits, - or _", key)
				continue
			}
			var ws domain.WorkspaceConfig
			if i, ok := workspaces[name]; ok {
				ws = c.Workspaces[i]
			}
			if err := setWorkspace(&ws, field, value); err != nil {
				warn("%s: %v", key, err)
				continue
			}
			override()
			if i, ok := workspaces[name]; ok {
				c.Workspaces[i] = ws
			} else {
				ws.Name = name
				workspaces[name] = len(c.Workspaces)
				c.Workspaces = append(c.Workspaces, ws)
			}
			continue
		}
		if rest, ok := strings.CutPrefix(key, "rule."); ok {
			name, field, _ := strings.Cut(rest, ".")
			if !workspaceName.MatchString(name) {
				warn("%s: rule name must be letters, digits, - or _", key)
				continue
			}
			if field == "monitor" {
				warn("%s: renamed to rule.%s.output", key, name)
				continue
			}
			e := rules[name]
			if e == nil {
				e = &ruleEntry{rule: domain.WindowRule{Name: name}, line: n}
				rules[name] = e
				ruleOrder = append(ruleOrder, e)
			}
			if err := setRule(&e.rule, field, value); err != nil {
				warn("%s: %v", key, err)
				// Like any key, an invalid duplicate keeps the earlier value.
				if _, dup := seen[key]; !dup && !errors.Is(err, errUnknownRuleField) {
					e.dropped = true
				}
				continue
			}
			override()
			continue
		}
		if err := set(&c, key, value); err != nil {
			warn("%s: %v", key, err)
			continue
		}
		if key == "startup" {
			// Repeatable: each line adds a command.
			raw[fmt.Sprintf("startup.%d", len(c.Startup))] = value
			continue
		}
		if key == "font" && c.Font != "" {
			// Kept anyway: the file may appear before the next reload.
			if fi, err := os.Stat(c.Font); err != nil {
				warn("font: %v; the built-in font is used", err)
			} else if !fi.Mode().IsRegular() {
				warn("font: %s is not a regular file; the built-in font is used", c.Font)
			}
		}
		override()
	}
	warnings = append(warnings, checkOutputAnchors(c.Outputs, relKeys, offsetLines, seen)...)
	var ruleWarnings []Warning
	c.Rules, ruleWarnings = finishRules(ruleOrder, c.Workspaces, seen)
	warnings = append(warnings, ruleWarnings...)
	if len(c.Rules) > 0 {
		// Rules merge in file order: moving one is a change.
		names := make([]string, len(c.Rules))
		for i, r := range c.Rules {
			names[i] = r.Name
		}
		raw["rules"] = strings.Join(names, ",")
	}
	// A user bind on a digit (cmd+1, even "none") replaces the default bound
	// to the same physical key (cmd+code:2), so older configs keep working.
	for combo := range c.Binds {
		if seen["bind."+combo] == 0 {
			continue
		}
		parts := strings.Split(combo, "+")
		key := parts[len(parts)-1]
		if len(key) != 1 || key[0] < '0' || key[0] > '9' {
			continue
		}
		code := int(key[0]-'0') + 1
		if key == "0" {
			code = 11
		}
		parts[len(parts)-1] = "code:" + strconv.Itoa(code)
		if physical := strings.Join(parts, "+"); seen["bind."+physical] == 0 {
			delete(c.Binds, physical)
		}
	}
	// help.enable = off drops the default help bind, so its keys reach apps.
	if !c.Help.Enable {
		for combo, a := range c.Binds {
			if a == "toggle-help" && seen["bind."+combo] == 0 {
				delete(c.Binds, combo)
			}
		}
	}
	// Cmd resolves first, "none" lines included: a none on super+x with
	// keyboard.cmd = super removes the default cmd+x, and the later line
	// wins between two spellings of the same keys.
	warnings = append(warnings, resolveCmdCollisions(c.Binds, "bind.", c.Keyboard.CmdKey, seen, raw)...)
	// "none" only removes a default bind; core still needs the user's to
	// let a key event skip the default help bind.
	for combo, a := range c.Binds {
		if a == "none" {
			delete(c.Binds, combo)
			if seen["bind."+combo] != 0 {
				c.Unbound = append(c.Unbound, combo)
			}
		}
	}
	slices.Sort(c.Unbound)
	// A mode has no defaults: "none" there binds nothing.
	for _, binds := range c.Modes {
		for combo, a := range binds {
			if a == "none" {
				delete(binds, combo)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Modes)) {
		warnings = append(warnings, resolveCmdCollisions(c.Modes[name], "mode."+name+".bind.", c.Keyboard.CmdKey, seen, raw)...)
	}
	// The default help bind matches "?" before the unshifted or physical
	// key (slash on US, comma on AZERTY): core lets a user bind on those
	// win. A user line on the default combo makes it an ordinary bind.
	if c.Binds[defaultHelpBind] != "toggle-help" || seen["bind."+defaultHelpBind] != 0 {
		c.Help.DefaultBind = ""
	}
	warnings = append(warnings, checkModesEntered(c, seen)...)
	warnings = append(warnings, checkWorkspaceBinds(c, seen)...)
	sort.SliceStable(warnings, func(i, j int) bool { return warnings[i].Line < warnings[j].Line })
	return c, raw, warnings, nil
}

// resolveCmdCollisions resolves Cmd in binds, whose keys are prefix+combo in
// seen and raw, and drops binds that then collide. As for any key, the
// later line wins; defaults (no line) lose to every user line.
func resolveCmdCollisions(binds map[string]string, prefix string, cmdKey string, seen map[string]int, raw map[string]string) []Warning {
	combos := make([]string, 0, len(binds))
	for combo := range binds {
		combos = append(combos, combo)
	}
	order := func(combo string) int {
		if n := seen[prefix+combo]; n > 0 {
			return -n
		}
		return math.MaxInt
	}
	sort.Slice(combos, func(i, j int) bool {
		a, b := order(combos[i]), order(combos[j])
		return a < b || a == b && combos[i] < combos[j]
	})
	var warnings []Warning
	resolved := map[string]string{}
	for _, combo := range combos {
		r, err := expandCmd(combo, cmdKey)
		if prev, dup := resolved[r]; err == nil && dup {
			err = fmt.Errorf("overridden by %s%s (same keys with keyboard.cmd = %s)", prefix, prev, cmdKey)
		}
		if err != nil {
			if n := seen[prefix+combo]; n > 0 {
				warnings = append(warnings, Warning{Line: n, Msg: fmt.Sprintf("%s%s: %v", prefix, combo, err)})
			}
			delete(binds, combo)
			delete(raw, prefix+combo)
			continue
		}
		resolved[r] = combo
	}
	return warnings
}

// expandCmd replaces Cmd with the configured modifier and re-sorts.
func expandCmd(combo, cmd string) (string, error) {
	parts := strings.Split(combo, "+")
	key := parts[len(parts)-1]
	// cmd is super, alt or ctrl; its modifier name is the capitalized form.
	cmdName := strings.ToUpper(cmd[:1]) + cmd[1:]
	seen := map[string]bool{}
	for _, m := range parts[:len(parts)-1] {
		if m == "Cmd" {
			m = cmdName
		}
		if seen[m] {
			return "", fmt.Errorf("%s is already cmd (keyboard.cmd = %s)", strings.ToLower(m), cmd)
		}
		seen[m] = true
	}
	mods := make([]string, 0, len(seen))
	for m := range seen {
		mods = append(mods, m)
	}
	sort.Strings(mods)
	return strings.Join(append(mods, key), "+"), nil
}

// set applies one scalar key. Unknown keys and invalid values are errors.
func set(c *domain.Config, key, v string) error {
	switch key {
	case "lineage.shells":
		var shells []string
		for _, name := range strings.Split(v, ",") {
			name = strings.TrimSpace(name)
			if name == "" || len(name) > 16 || strings.ContainsAny(name, "/\t\n") {
				return fmt.Errorf("must be comma-separated process names of 1 to 16 bytes")
			}
			shells = append(shells, name)
		}
		c.LineageShells = shells
	case "keyboard.layout":
		c.Keyboard.Layout = v
	case "keyboard.variant":
		c.Keyboard.Variant = v
	case "keyboard.options":
		c.Keyboard.Options = v
	case "keyboard.repeat-rate":
		return positive(&c.Keyboard.RepeatRate, v, 1000)
	case "keyboard.repeat-delay":
		return positive(&c.Keyboard.RepeatDelay, v, 10000)
	case "keyboard.cmd":
		if v != "super" && v != "alt" && v != "ctrl" {
			return fmt.Errorf("must be super, alt or ctrl")
		}
		c.Keyboard.CmdKey = v
	case "startup":
		commands := domain.SplitCommands(v)
		if len(commands) == 0 {
			return fmt.Errorf("must not be empty")
		}
		c.Startup = append(c.Startup, commands...)
	case "terminal":
		argv := strings.Fields(v)
		if len(argv) == 0 {
			return fmt.Errorf("must not be empty")
		}
		c.Terminal.Command = argv
	case "terminal.auto-open":
		if v != "first" && v != "all" && v != "off" {
			return fmt.Errorf("must be first, all or off")
		}
		c.Terminal.AutoOpen = v
	case "xwayland":
		xs := c.Xwayland.XSettings // independent of the backend
		switch {
		case v == "off":
			c.Xwayland = domain.XwaylandConfig{Backend: domain.XwaylandOff, XSettings: xs}
		case v == "satellite":
			c.Xwayland = domain.XwaylandConfig{Backend: domain.XwaylandSatellite, Binary: "xwayland-satellite", XSettings: xs}
		case v == "builtin":
			c.Xwayland = domain.XwaylandConfig{Backend: domain.XwaylandBuiltin, Binary: "Xwayland", XSettings: xs}
		case v == "" || strings.ContainsAny(v, " \t"):
			return fmt.Errorf("must be off, satellite, builtin or a satellite program")
		default:
			c.Xwayland = domain.XwaylandConfig{Backend: domain.XwaylandSatellite, Binary: v, XSettings: xs}
		}
	case "xwayland.xsettings":
		switch v {
		case "on":
			c.Xwayland.XSettings = true
		case "off":
			c.Xwayland.XSettings = false
		default:
			return fmt.Errorf("must be on or off")
		}
	case "font":
		// Read when applied (overlaydraw.LoadFont): a bad file falls back.
		c.Font = expandHome(v)
	case "background":
		if !color.MatchString(v) {
			return fmt.Errorf("must be #rrggbb")
		}
		c.Background.Color = v
	case "floating.dim":
		dim, err := strconv.ParseFloat(v, 64)
		if err != nil || !(dim >= 0 && dim <= 1) {
			return fmt.Errorf("must be between 0 and 1")
		}
		c.Floating.Dim = dim
	case "stash.width":
		n, err := strconv.Atoi(strings.TrimSuffix(v, "%"))
		if err != nil || n < 10 || n > 90 {
			return fmt.Errorf("must be between 10 and 90")
		}
		c.Stash.Width = n
	case "stash.gap":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 10 {
			return fmt.Errorf("must be between 0 and 10")
		}
		c.Stash.Gap = n
	case "stash.dim":
		dim, err := strconv.ParseFloat(v, 64)
		if err != nil || !(dim >= 0 && dim <= 1) {
			return fmt.Errorf("must be between 0 and 1")
		}
		c.Stash.Dim = dim
	case "stash.capture":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Stash.Capture = b
	case "stash.spawn-terminal":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Stash.SpawnTerminal = b
	case "stash.scope":
		scope, ok := domain.ParseStashScope(v)
		if !ok {
			return fmt.Errorf("must be workspace, output or global")
		}
		c.Stash.Scope = scope
	case "border.radius":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 64 {
			return fmt.Errorf("must be between 0 and 64")
		}
		c.Border.Radius = n
	case "border.width":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 32 {
			return fmt.Errorf("must be between 0 and 32")
		}
		c.Border.Width = n
	case "border.active":
		if !color.MatchString(v) {
			return fmt.Errorf("must be #rrggbb")
		}
		c.Border.Active = v
	case "border.inactive":
		if v != "" && !color.MatchString(v) {
			return fmt.Errorf("must be #rrggbb or empty (none)")
		}
		c.Border.Inactive = v
	case "layout.gaps":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 200 {
			return fmt.Errorf("must be between 0 and 200")
		}
		c.Layout.Gaps = n
	case "layout.default-width":
		return fmt.Errorf("replaced by layout.max-columns (column widths are cells of 1/max-columns)")
	case "layout.max-columns":
		return setLayoutRule(&c.Layout.LayoutRules, "max-columns", v)
	case "layout.overflow":
		return setLayoutRule(&c.Layout.LayoutRules, "overflow", v)
	case "touchpad.tap":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Touchpad.Tap = b
	case "touchpad.scroll-factor":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f > 0 && f <= 10) {
			return fmt.Errorf("must be above 0 and at most 10")
		}
		c.Touchpad.ScrollFactor = f
	case "cursor.hide-after":
		if v == "off" {
			c.Cursor.HideAfter = 0
			return nil
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < 100*time.Millisecond || d > maxCursorHideAfter {
			return fmt.Errorf("must be off or a duration between 100ms and %s, e.g. 5s", maxCursorHideAfter)
		}
		c.Cursor.HideAfter = d
	case "animations":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Animations.On = b
	case "animations.speed":
		f, ok := animationSpeeds[v]
		if !ok {
			var err error
			f, err = strconv.ParseFloat(v, 64)
			if err != nil || !(f >= 0.1 && f <= 10) {
				return fmt.Errorf("must be slow, normal, fast or a number between 0.1 and 10")
			}
		}
		// Core stretches springs by a duration factor: the inverse.
		c.Animations.Slowdown = normalSlowdown / f
	case "focus.follow-move":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Focus.FollowMove = b
	case "focus.follow-mouse":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Focus.FollowMouse = b
	case "focus.follow-mouse-delay":
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return fmt.Errorf("must be a non-negative duration, e.g. 150ms (0 for immediate)")
		}
		c.Focus.FollowMouseDelay = d
	case "focus.position-hint":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Focus.PositionHint = b
	case "osd.enable":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.OSD.Enable = b
	case "help.enable":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Help.Enable = b
	case "help.anchor":
		a, ok := helpAnchors[v]
		if !ok {
			return fmt.Errorf("must be top-left, top-center, top-right, bottom-left, bottom-center, bottom-right or center")
		}
		c.Help.Anchor = a
	case "navigation.edge":
		switch v {
		case "screen":
			c.Navigation.Edge = domain.NavEdgeScreen
		case "workspace":
			c.Navigation.Edge = domain.NavEdgeWorkspace
		default:
			return fmt.Errorf("must be screen or workspace")
		}
	case "focus.flash":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Focus.Flash = b
	case "control.desktop":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Control.Desktop = b
	case "hint.enable":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Hint.Enable = b
	case "hint.capture":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Hint.Capture = b
	case "hint.size":
		if v == "auto" {
			c.Hint.Size = 0
			break
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(n) || n < 6 || n > 72 {
			return fmt.Errorf("must be auto or a number from 6 to 72 (logical pixels)")
		}
		c.Hint.Size = n
	case "hint.background", "hint.foreground":
		if v != "" && !color.MatchString(v) {
			return fmt.Errorf("must be #rrggbb or empty (derived)")
		}
		if key == "hint.background" {
			c.Hint.Background = v
		} else {
			c.Hint.Foreground = v
		}
	case "hint.targets":
		switch v {
		case "clickable":
			c.Hint.LinksOnly = false
		case "links":
			c.Hint.LinksOnly = true
		default:
			return fmt.Errorf("must be clickable or links")
		}
	case "hint.text-click":
		m, err := parseTextClick(v)
		if err != nil {
			return err
		}
		c.Hint.TextClick = m
	case "hint.sources":
		sources := []domain.HintSource{domain.HintSourceATSPI, domain.HintSourceOCR}
		if v != "" {
			sources = nil
			seen := map[domain.HintSource]bool{}
			for _, name := range strings.Split(v, ",") {
				var source domain.HintSource
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "atspi":
					source = domain.HintSourceATSPI
				case "ocr":
					source = domain.HintSourceOCR
				case "detector":
					source = domain.HintSourceDetector
				default:
					return fmt.Errorf("unknown hint source %q", name)
				}
				if seen[source] {
					return fmt.Errorf("duplicate hint source %q", name)
				}
				seen[source] = true
				sources = append(sources, source)
			}
		}
		c.Hint.Sources = sources
	case "hint.detector":
		if v == "" {
			v = defaultHintDetector
		}
		c.Hint.Detector = expandHome(v)
	case "hint.model":
		if v == "" {
			c.Hint.Model = defaultHintModel()
			break
		}
		c.Hint.Model = expandHome(v)
	case "hint.threshold":
		if v == "" {
			c.Hint.Threshold = 0
			break
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(n) || n < 0.01 || n > 0.99 {
			return fmt.Errorf("must be a number from 0.01 to 0.99")
		}
		c.Hint.Threshold = n
	case "focus.flash-width":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 8 {
			return fmt.Errorf("must be an integer between 1 and 8")
		}
		c.Focus.FlashWidth = n
	case "focus.flash-opacity":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f >= 0.1 && f <= 1) {
			return fmt.Errorf("must be between 0.1 and 1")
		}
		c.Focus.FlashOpacity = f
	case "focus.flash-duration":
		d, err := time.ParseDuration(v)
		if err != nil || d < 50*time.Millisecond || d > time.Second {
			return fmt.Errorf("must be a duration between 50ms and 1s, e.g. 200ms")
		}
		c.Focus.FlashDuration = d
	case "focus.flash-color":
		if v != "" && !color.MatchString(v) {
			return fmt.Errorf("must be #rrggbb or empty (border.active)")
		}
		c.Focus.FlashColor = v
	case "drm.devices", "drm.ignore":
		var devices []string
		if strings.TrimSpace(v) != "" {
			seen := map[string]bool{}
			for _, name := range strings.Split(v, ",") {
				name = strings.TrimSpace(name)
				if name == "" {
					return fmt.Errorf("DRM device must not be empty")
				}
				if seen[name] {
					return fmt.Errorf("duplicate DRM device %q", name)
				}
				seen[name] = true
				devices = append(devices, name)
			}
		}
		if key == "drm.devices" {
			c.DRM.Devices = devices
		} else {
			c.DRM.Ignore = devices
		}
	case "render.device":
		c.Render.Device = strings.TrimSpace(v)
	case "render.multi-gpu":
		switch v {
		case "auto", "direct", "off":
			c.Render.MultiGPU = v
		default:
			return fmt.Errorf("must be auto, direct or off")
		}
	case "render.direct-scanout":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Render.DirectScanout = b
	case "render.tearing":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Render.Tearing = b
	case "render.vrr":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Render.VRR = b
	case "render.vrr-flip-gap":
		d, err := time.ParseDuration(v)
		if v == "0" {
			d, err = 0, nil
		}
		if err != nil || d < 0 || d > maxVRRFlipGap {
			return fmt.Errorf("must be a duration between 0 and %s, e.g. 1ms", maxVRRFlipGap)
		}
		c.Render.VRRFlipGap = d
	case "performance.realtime":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		c.Performance.Realtime = b
	case "log.level":
		if v != "debug" && v != "info" && v != "warn" && v != "error" {
			return fmt.Errorf("must be debug, info, warn or error")
		}
		c.Log.Level = v
	case "log.debug":
		// The logger owns the component and category names.
		list := splitList(v)
		if _, err := logging.ParseDebug(strings.Join(list, ",")); err != nil {
			return err
		}
		c.Log.Debug = list
	default:
		if rest, ok := strings.CutPrefix(key, "touchpad."); ok {
			return parsePointerKey(rest, v, &c.Touchpad.PointerConfig)
		}
		if rest, ok := strings.CutPrefix(key, "mouse."); ok {
			return parsePointerKey(rest, v, &c.Mouse)
		}
		if rest, ok := strings.CutPrefix(key, "drop."); ok {
			return setDropKey(c, rest, v)
		}
		if rest, ok := strings.CutPrefix(key, "layout."); ok {
			if i := strings.LastIndex(rest, "."); i > 0 {
				return setOutputLayout(c, rest[:i], rest[i+1:], v)
			}
		}
		return fmt.Errorf("unknown key")
	}
	return nil
}

// parsePointerKey applies one pointer key shared by touchpads and mice, with
// the touchpad. or mouse. prefix already removed. Touchpad-only keys are
// handled before; anything else is unknown. On an error p is left unchanged.
func parsePointerKey(key, v string, p *domain.PointerConfig) error {
	switch key {
	case "natural-scroll":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		p.NaturalScroll = b
	case "left-handed":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		p.LeftHanded = b
	case "accel-speed":
		s, err := strconv.ParseFloat(v, 64)
		if err != nil || !(s >= -1 && s <= 1) {
			return fmt.Errorf("must be between -1 and 1")
		}
		p.AccelSpeed = s
	case "accel-profile":
		if v != domain.AccelAdaptive && v != domain.AccelFlat {
			return fmt.Errorf("must be adaptive or flat")
		}
		p.AccelProfile = v
	default:
		return fmt.Errorf("unknown key")
	}
	return nil
}

// setOutputLayout applies one layout.<output>.<field> key.
func setOutputLayout(c *domain.Config, output, field, v string) error {
	i := slices.IndexFunc(c.Layout.Outputs, func(o domain.OutputLayout) bool { return o.Output == output })
	o := domain.OutputLayout{Output: output}
	if i >= 0 {
		o = c.Layout.Outputs[i]
	}
	if err := setLayoutRule(&o.LayoutRules, field, v); err != nil {
		return err
	}
	if i < 0 {
		c.Layout.Outputs = append(c.Layout.Outputs, o)
	} else {
		c.Layout.Outputs[i] = o
	}
	return nil
}

// dropSides maps the side names of drop.* keys.
var dropSides = map[string]domain.DropSide{
	"center": domain.DropSideCenter, "left": domain.DropSideLeft, "right": domain.DropSideRight,
	"top": domain.DropSideTop, "bottom": domain.DropSideBottom,
}

// splitDrop splits the part of a drop key after "drop." into an output
// name (empty for the global policy) and a known suffix, stripped from the
// right so output names may contain dots. An output name ending in a
// window or edge segment is a misspelt key, not an output: unknown.
func splitDrop(rest string) (output, suffix string, ok bool) {
	if rest == "gap" {
		return "", rest, true
	}
	if out, found := strings.CutSuffix(rest, ".gap"); found && out != "" {
		return out, "gap", dropOutputName(out)
	}
	i := strings.LastIndex(rest, ".")
	if i < 0 {
		return "", "", false
	}
	side, head := rest[i+1:], rest[:i]
	j := strings.LastIndex(head, ".")
	kind := head[j+1:]
	if kind != "window" && kind != "edge" {
		return "", "", false
	}
	if j >= 0 {
		output = head[:j]
		if output == "" || !dropOutputName(output) {
			return "", "", false
		}
	}
	return output, kind + "." + side, true
}

// dropOutputName reports whether out may name an output in a drop key:
// it does not end in a policy kind (window, edge) nor in a policy field
// (<window|edge>.<side>).
func dropOutputName(out string) bool {
	i := strings.LastIndex(out, ".")
	last := out[i+1:]
	if last == "window" || last == "edge" {
		return false
	}
	if _, side := dropSides[last]; side && i > 0 {
		head := out[:i]
		kind := head[strings.LastIndex(head, ".")+1:]
		return kind != "window" && kind != "edge"
	}
	return true
}

// setDropKey applies one drop.[<output>.]<suffix> key, finding or appending
// the output's policy like setOutputLayout.
func setDropKey(c *domain.Config, rest, v string) error {
	output, suffix, ok := splitDrop(rest)
	if !ok {
		return errUnknownDrop
	}
	if output == "" {
		return setDrop(&c.Drop.DropPolicy, suffix, v)
	}
	i := slices.IndexFunc(c.Drop.Outputs, func(o domain.OutputDrop) bool { return o.Output == output })
	o := domain.OutputDrop{Output: output}
	if i >= 0 {
		o = c.Drop.Outputs[i]
	}
	if err := setDrop(&o.DropPolicy, suffix, v); err != nil {
		return err
	}
	if i < 0 {
		c.Drop.Outputs = append(c.Drop.Outputs, o)
	} else {
		c.Drop.Outputs[i] = o
	}
	return nil
}

var errUnknownDrop = errors.New("unknown key (window.<side>, gap, edge.<side>)")

// setDrop applies one drop suffix (window.<side>, gap or edge.<side>) to p.
// On an error p is left unchanged.
func setDrop(p *domain.DropPolicy, suffix, v string) error {
	kind, sideName, _ := strings.Cut(suffix, ".")
	side, known := dropSides[sideName]
	var zone domain.DropZoneKind
	switch {
	case suffix == "gap":
		zone = domain.DropZoneGap
	case kind == "window" && known:
		zone = domain.DropZoneWindow
	case kind == "edge" && known && side != domain.DropSideCenter:
		zone = domain.DropZoneEdge
	default:
		return errUnknownDrop
	}
	a, ok := domain.ParseDropAction(v)
	if !ok || !domain.DropAllowed(zone, side, a) {
		var allowed []string
		for x := range domain.DropActionCount {
			if domain.DropAllowed(zone, side, x) {
				allowed = append(allowed, x.String())
			}
		}
		return fmt.Errorf("invalid value %q (allowed: %s)", v, strings.Join(allowed, ", "))
	}
	switch kind {
	case "window":
		p.SetWindow(side, a)
	case "edge":
		p.SetEdge(side, a)
	default:
		p.SetGap(a)
	}
	return nil
}

// setLayoutRule applies max-columns or overflow, for layout.*,
// layout.<output>.* and workspace.<name>.*.
func setLayoutRule(r *domain.LayoutRules, field, v string) error {
	switch field {
	case "max-columns":
		return positive(&r.MaxColumns, v, 16)
	case "overflow":
		if v != "scroll" && v != "fixed" && v != "cascade" {
			return fmt.Errorf("must be scroll, fixed or cascade")
		}
		r.Overflow = v
		return nil
	}
	return fmt.Errorf("unknown key (max-columns, overflow)")
}

// checkWorkspaceBinds warns about a `workspace <name>` bind to an undeclared
// workspace (it does nothing) and a named workspace no bind reaches.
func checkWorkspaceBinds(c domain.Config, seen map[string]int) []Warning {
	declared := map[string]bool{}
	for _, w := range c.Workspaces {
		declared[w.Name] = true
	}
	bound := map[string]bool{}
	var warnings []Warning
	for key, chain := range allBinds(c) {
		for _, a := range domain.SplitActions(chain) {
			name, ok := strings.CutPrefix(a, "workspace ")
			if !ok {
				continue
			}
			name = strings.TrimSpace(name)
			bound[name] = true
			if !declared[name] {
				warnings = append(warnings, Warning{Line: seen[key], Msg: fmt.Sprintf("%s: no workspace.%s.* declared", key, name)})
			}
		}
	}
	for _, w := range c.Workspaces {
		// The config only knows the monitor as written: a connector home
		// does not match a key rule, and the reverse.
		rules := c.Layout.LayoutRules
		for _, o := range c.Layout.Outputs {
			if w.Monitor != "" && o.Output == w.Monitor {
				rules = o.Over(rules)
			}
		}
		if !bound[w.Name] {
			line := 0
			for key, n := range seen {
				if strings.HasPrefix(key, "workspace."+w.Name+".") && (line == 0 || n < line) {
					line = n
				}
			}
			warnings = append(warnings, Warning{Line: line, Msg: fmt.Sprintf("workspace.%s: no bind shows it (add bind.<keys> = workspace %s)", w.Name, w.Name)})
		}
	}
	sort.Slice(warnings, func(i, j int) bool { return warnings[i].Line < warnings[j].Line })
	return warnings
}

// allBinds yields every bind of c, default and mode, by its config key
// (bind.<combo> or mode.<name>.bind.<combo>).
func allBinds(c domain.Config) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for combo, chain := range c.Binds {
			if !yield("bind."+combo, chain) {
				return
			}
		}
		for name, binds := range c.Modes {
			for combo, chain := range binds {
				if !yield("mode."+name+".bind."+combo, chain) {
					return
				}
			}
		}
	}
}

// checkBindLine checks the keys and action chain of a bind line; a
// "mode X" action needs X to be default or a declared mode.
func checkBindLine(combo, value string, declared map[string]bool) (canon, action string, err error) {
	if strings.HasSuffix(combo, "+") && strings.HasPrefix(value, "=") {
		return "", "", fmt.Errorf("write %sequal instead of %s=", combo, combo)
	}
	if canon, err = parseCombo(combo); err != nil {
		return "", "", err
	}
	if action, err = checkAction(value); err != nil {
		return "", "", err
	}
	for _, a := range domain.SplitActions(action) {
		if name, ok := modeName(a); ok && name != "default" && !declared[name] {
			return "", "", fmt.Errorf("no mode.%s.* declared", name)
		}
	}
	return canon, action, nil
}

// declaredModes returns the modes with at least one usable bind: the last
// valid line on its keys (valid name, keys and actions, every mode it
// enters declared) is not "none".
// It starts from every candidate mode and removes modes until stable.
func declaredModes(entries []kvconf.Entry) map[string]bool {
	type line struct{ combo, value string }
	lines := map[string][]line{}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Key, "mode.")
		if !ok {
			continue
		}
		name, combo, ok := strings.Cut(rest, ".bind.")
		if !ok || name == "default" || !workspaceName.MatchString(name) {
			continue
		}
		lines[name] = append(lines[name], line{combo, e.Value})
	}
	all := map[string]bool{}
	for name := range lines {
		all[name] = true
	}
	declared := maps.Clone(all)
	for changed := true; changed; {
		changed = false
		for name := range declared {
			// As in parsing, the last valid line on the same keys wins.
			last := map[string]string{}
			for _, l := range lines[name] {
				if canon, action, err := checkBindLine(l.combo, l.value, declared); err == nil {
					last[canon] = action
				}
			}
			usable := false
			for _, action := range last {
				usable = usable || action != "none"
			}
			if !usable {
				delete(declared, name)
				changed = true
			}
		}
	}
	return declared
}

// checkModesEntered warns about modes no bind enters; a mode's own binds
// do not enter it.
func checkModesEntered(c domain.Config, seen map[string]int) []Warning {
	entered := map[string]bool{}
	for key, chain := range allBinds(c) {
		for _, a := range domain.SplitActions(chain) {
			if name, ok := modeName(a); ok && !strings.HasPrefix(key, "mode."+name+".") {
				entered[name] = true
			}
		}
	}
	var warnings []Warning
	for name := range c.Modes {
		if !entered[name] {
			warnings = append(warnings, Warning{Line: firstLine(seen, "mode."+name+"."), Msg: fmt.Sprintf("mode.%s: no bind enters it (add bind.<keys> = mode %s)", name, name)})
		}
	}
	return warnings
}

// modeName returns the mode of a "mode <name>" action.
func modeName(a string) (string, bool) {
	rest, ok := strings.CutPrefix(a, "mode ")
	return strings.TrimSpace(rest), ok
}

// firstLine is the first line of a key starting with prefix, 0 for none.
func firstLine(seen map[string]int, prefix string) int {
	line := 0
	for key, n := range seen {
		if strings.HasPrefix(key, prefix) && (line == 0 || n < line) {
			line = n
		}
	}
	return line
}

var workspaceName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ruleEntry is a rule.<name>.* group while the file is read.
type ruleEntry struct {
	rule domain.WindowRule
	line int // of its first key
	// dropped is set by an invalid value with no valid one before it: the
	// whole rule is ignored.
	dropped bool
}

var errUnknownRuleField = errors.New("unknown key (app-id, title, floating, workspace, output, width)")

// setRule applies one rule.<name>.<field> key.
func setRule(r *domain.WindowRule, field, v string) error {
	switch field {
	case "sdr-expand":
		value, ok := domain.ParseSDRExpandRule(v)
		if !ok {
			return fmt.Errorf("must be game, on or off")
		}
		r.SDRExpand = &value
	case "sdr-expand-intensity", "sdr-expand-peak":
		value, err := expansionNumber(field, v)
		if err != nil {
			return err
		}
		if field == "sdr-expand-intensity" {
			r.SDRExpandIntensity = &value
		} else {
			r.SDRExpandPeak = &value
		}
	case "sdr-decode":
		value, ok := domain.ParseSDRDecode(v)
		if !ok {
			return fmt.Errorf("must be gamma22 or srgb")
		}
		r.SDRDecode = &value
	case "title":
		if v == "" {
			return fmt.Errorf("needs a regular expression")
		}
		re, err := regexp.Compile(v)
		if err != nil {
			return fmt.Errorf("invalid regular expression: %w", err)
		}
		r.Title = re
	case "app-id":
		if v == "" {
			return fmt.Errorf("needs a regular expression")
		}
		// Compiled alone first, so a value cannot close the anchoring
		// group ("a)|(b").
		if _, err := regexp.Compile(v); err != nil {
			return fmt.Errorf("invalid regular expression: %w", err)
		}
		// The whole app ID must match: "steam" does not match "steam_app_1".
		// A value can still break the wrapping ("\Qsteam" quotes the ")").
		re, err := regexp.Compile("^(?:" + v + ")$")
		if err != nil {
			return fmt.Errorf("invalid regular expression: %w", err)
		}
		r.AppID = re
	case "floating":
		b, err := onOff(v)
		if err != nil {
			return err
		}
		r.Floating = &b
	case "workspace":
		if n, err := strconv.Atoi(v); err == nil {
			if n < 1 || n > maxRuleWorkspace {
				return fmt.Errorf("workspace number must be between 1 and %d", maxRuleWorkspace)
			}
		} else if !workspaceName.MatchString(v) {
			return fmt.Errorf("must be a workspace number or the name of a declared workspace")
		}
		r.Workspace = v
	case "output":
		if v == "" {
			return fmt.Errorf("needs a connector (DP-2) or a monitor key")
		}
		r.Output = v
	case "width":
		n, ok := cells(v)
		if !ok {
			return errCells
		}
		r.Cells = n
	default:
		return errUnknownRuleField
	}
	return nil
}

// maxRuleWorkspace bounds rule.<name>.workspace; core clamps it to the
// workspaces that exist.
const maxRuleWorkspace = 1000

// finishRules keeps the valid rules in file order, warning about those
// without an app-id (dropped) and about named workspaces nobody declared
// (kept: core falls back to the default place).
func finishRules(entries []*ruleEntry, workspaces []domain.WorkspaceConfig, seen map[string]int) ([]domain.WindowRule, []Warning) {
	var rules []domain.WindowRule
	var warnings []Warning
	for _, e := range entries {
		if e.dropped {
			continue
		}
		if e.rule.AppID == nil {
			warnings = append(warnings, Warning{Line: e.line, Msg: fmt.Sprintf("rule.%s: no app-id, rule ignored", e.rule.Name)})
			continue
		}
		if w := e.rule.Workspace; w != "" {
			if _, err := strconv.Atoi(w); err != nil && !slices.ContainsFunc(workspaces, func(c domain.WorkspaceConfig) bool { return c.Name == w }) {
				warnings = append(warnings, Warning{Line: seen["rule."+e.rule.Name+".workspace"], Msg: fmt.Sprintf("rule.%s.workspace: no workspace.%s.* declared", e.rule.Name, w)})
			}
		}
		rules = append(rules, e.rule)
	}
	return rules, warnings
}

// setWorkspace applies one workspace.<name>.<field> key.
func setWorkspace(w *domain.WorkspaceConfig, field, v string) error {
	switch field {
	case "monitor":
		if v == "" {
			return fmt.Errorf("needs a connector (DP-2) or a monitor key")
		}
		w.Monitor = v
	case "size":
		if v == "inherit" {
			w.Size = [2]int{}
			return nil
		}
		width, height, _, err := ParseMode(v)
		if err != nil || width == 0 || strings.Contains(v, "@") {
			return fmt.Errorf("must be inherit or WxH in logical pixels")
		}
		w.Size = [2]int{width, height}
	case "max-columns", "overflow":
		return setLayoutRule(&w.LayoutRules, field, v)
	default:
		if suffix, ok := strings.CutPrefix(field, "drop."); ok {
			return setDrop(&w.Drop, suffix, v)
		}
		n, ok := strings.CutPrefix(field, "column.")
		if !ok {
			return fmt.Errorf("unknown key (monitor, size, max-columns, overflow, column.N, drop.*)")
		}
		index, err := strconv.Atoi(n)
		if err != nil || index < 1 || index > 16 {
			return fmt.Errorf("column number must be between 1 and 16")
		}
		size, cmd, _ := strings.Cut(v, ",")
		size = strings.TrimSpace(size)
		argv := strings.Fields(cmd)
		count, ok := cells(size)
		if !ok || len(argv) == 0 {
			return fmt.Errorf("must be <cells>, <command> like 2, foot (cells from 1 to 16)")
		}
		slot := domain.SlotConfig{Index: index, Cells: count, Argv: argv}
		i := sort.Search(len(w.Slots), func(i int) bool { return w.Slots[i].Index >= index })
		if i < len(w.Slots) && w.Slots[i].Index == index {
			w.Slots[i] = slot
		} else {
			w.Slots = slices.Insert(w.Slots, i, slot)
		}
	}
	return nil
}

func positive(dst *int, v string, max int) error {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || n > max {
		return fmt.Errorf("must be between 1 and %d", max)
	}
	*dst = n
	return nil
}

// normalSlowdown is the spring duration factor of animations.speed =
// normal (1): a view move lands in about 180 ms.
const normalSlowdown = 0.7

// animationSpeeds are the named animations.speed values, relative to
// normal: a view move lands in about 260 ms at slow and 130 ms at fast.
var animationSpeeds = map[string]float64{"slow": 0.7, "normal": 1, "fast": 1.4}

func onOff(v string) (bool, error) {
	switch v {
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("must be on or off")
}

func splitList(v string) []string {
	list := []string{}
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			list = append(list, s)
		}
	}
	return list
}

// checkAction checks a bind value, a chain of actions separated by
// domain.CommandSeparator, and returns it canonicalised as "a; b".
func checkAction(v string) (string, error) {
	parts := domain.SplitActions(v)
	if len(parts) == 0 {
		return "", fmt.Errorf("empty action")
	}
	for i, p := range parts {
		err := checkOneAction(p)
		if err == nil && len(parts) > 1 {
			switch {
			case p == "none":
				err = fmt.Errorf("none cannot be chained")
			case (p == "switch-column-next" || p == "switch-column-prev") && i < len(parts)-1:
				err = fmt.Errorf("%s must be the last action", p)
			}
		}
		if err == nil {
			continue
		}
		if i > 0 && (strings.HasPrefix(parts[i-1], "spawn ") || strings.HasPrefix(parts[i-1], "stash ")) {
			if spec, ok := domain.LookupCommand(p); !ok || (spec.Kind != domain.CommandAction && spec.Kind != domain.CommandActionArg) {
				verb, _, _ := strings.Cut(parts[i-1], " ")
				err = fmt.Errorf("unknown action %q: start each program with its own %s (\"%s %s\")", p, verb, verb, p)
			}
		}
		if len(parts) > 1 {
			return "", fmt.Errorf("action %d: %w", i+1, err)
		}
		return "", err
	}
	return strings.Join(parts, domain.CommandSeparator+" "), nil
}

// checkMarkAction validates a mark action; handled is false for any other
// action. A bare unmark clears the focused window's marks.
func checkMarkAction(v string) (handled bool, err error) {
	if v == "unmark" {
		return true, nil
	}
	for _, op := range []string{"mark", "toggle-mark", "unmark", "focus-mark", "swap-mark", "move-to-mark"} {
		rest, ok := strings.CutPrefix(v, op+" ")
		if !ok && v != op {
			continue
		}
		var fields []string
		if ok {
			fields = strings.Fields(rest)
		}
		if op == "unmark" && (len(fields) > 1 || len(fields) == 1 && !domain.ValidMarkName(fields[0])) {
			return true, fmt.Errorf("unmark takes an optional name (letters, digits, - or _; at most 64)")
		}
		if len(fields) == 0 || !domain.ValidMarkName(fields[0]) {
			return true, fmt.Errorf("%s needs a name (letters, digits, - or _; at most 64)", op)
		}
		if len(fields) > 1 && op != "focus-mark" {
			return true, fmt.Errorf("%s takes only a name", op)
		}
		return true, nil
	}
	return false, nil
}

// cutMarkFlag strips a leading "--mark NAME" from the command of a spawn
// or stash action, checking the name.
func cutMarkFlag(verb, rest string) (string, error) {
	fields := strings.Fields(rest)
	if len(fields) == 0 || fields[0] != "--mark" {
		return rest, nil
	}
	if len(fields) < 2 || !domain.ValidMarkName(fields[1]) {
		return "", fmt.Errorf("%s --mark needs a name", verb)
	}
	_, after, _ := strings.Cut(rest, "--mark")
	_, after, _ = strings.Cut(after, fields[1])
	return after, nil
}

func checkOneAction(v string) error {
	if v == "spawn" || v == "stash" {
		return fmt.Errorf("%s needs a command", v)
	}
	if rest, ok := strings.CutPrefix(v, "spawn "); ok {
		rest, err := cutMarkFlag("spawn", rest)
		if err != nil {
			return err
		}
		if len(domain.SplitCommands(rest)) == 0 {
			return fmt.Errorf("spawn needs a command")
		}
		return nil
	}
	if rest, ok := strings.CutPrefix(v, "stash "); ok {
		rest, err := cutMarkFlag("stash", rest)
		if err != nil {
			return err
		}
		if len(domain.SplitCommands(rest)) == 0 {
			return fmt.Errorf("stash needs a command")
		}
		return nil
	}
	if handled, err := checkMarkAction(v); handled {
		return err
	}
	if rest, ok := strings.CutPrefix(v, "mode "); ok {
		if !workspaceName.MatchString(strings.TrimSpace(rest)) {
			return fmt.Errorf("mode needs a name (letters, digits, - or _)")
		}
		return nil
	}
	if rest, ok := strings.CutPrefix(v, "workspace "); ok {
		if !workspaceName.MatchString(strings.TrimSpace(rest)) {
			return fmt.Errorf("workspace needs a name (letters, digits, - or _)")
		}
		return nil
	}
	for _, prefix := range []string{"focus-workspace ", "move-column-to-workspace ", "move-window-to-workspace "} {
		if rest, ok := strings.CutPrefix(v, prefix); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(rest)); err != nil || n < 1 || n > 99 {
				return fmt.Errorf("%snumber must be between 1 and 99", prefix)
			}
			return nil
		}
	}
	if rest, ok := strings.CutPrefix(v, "set-column-width "); ok {
		if !columnStep.MatchString(strings.TrimSpace(rest)) {
			return fmt.Errorf("set-column-width needs +N or -N cells (1-16)")
		}
		return nil
	}
	if rest, ok := strings.CutPrefix(v, "set-window-height "); ok {
		if !heightStep.MatchString(strings.TrimSpace(rest)) {
			return fmt.Errorf("set-window-height needs +N%% or -N%% (1-100)")
		}
		return nil
	}
	for old, repl := range map[string]string{"-workspace-up": "-workspace-prev", "-workspace-down": "-workspace-next"} {
		if base, ok := strings.CutSuffix(v, old); ok {
			if spec, found := domain.LookupCommand(base + repl); !found || spec.Kind != domain.CommandAction {
				continue
			}
			return fmt.Errorf("action %q was renamed to %q", v, base+repl)
		}
	}
	if spec, ok := domain.LookupCommand(v); !ok || spec.Kind != domain.CommandAction {
		return fmt.Errorf(`unknown action %q (or "spawn <command>", "stash <command>", "workspace <name>")`, v)
	}
	return nil
}

const defaultHintDetector = "nefer-hints"

// defaultHintModel is $XDG_DATA_HOME/nefer-hints/models, or
// ~/.local/share/nefer-hints/models when XDG_DATA_HOME is unset.
func defaultHintModel() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "nefer-hints", "models")
}

// expandHome replaces a leading ~/ with the home directory.
func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return p
}

// parseCombo turns `ctrl+cmd+é` into the canonical `Cmd+Ctrl+eacute`:
// modifiers sorted, the key as an xkb keysym name.
func parseCombo(s string) (string, error) {
	parts := strings.Split(s, "+")
	key := parts[len(parts)-1]
	if len(parts) > 1 && key == "" {
		// "cmd++" means the + key.
		if len(parts) > 2 && parts[len(parts)-2] == "" {
			parts, key = parts[:len(parts)-1], "+"
		} else {
			return "", fmt.Errorf("missing key")
		}
	}
	if key == "" {
		return "", fmt.Errorf("missing key")
	}
	seen := map[string]bool{}
	for _, m := range parts[:len(parts)-1] {
		var name string
		switch strings.ToLower(m) {
		case "cmd":
			name = "Cmd"
		case "shift":
			name = "Shift"
		case "ctrl":
			name = "Ctrl"
		case "alt":
			name = "Alt"
		case "super":
			name = "Super"
		default:
			return "", fmt.Errorf("unknown modifier %q", m)
		}
		if seen[name] {
			return "", fmt.Errorf("duplicate modifier %q", m)
		}
		seen[name] = true
	}
	mods := make([]string, 0, len(seen))
	for m := range seen {
		mods = append(mods, m)
	}
	sort.Strings(mods)
	name, err := keysym(key)
	if err != nil {
		return "", err
	}
	return strings.Join(append(mods, name), "+"), nil
}

// keysym maps a written key to its xkb keysym name.
func keysym(k string) (string, error) {
	// code:N is the physical key (evdev code), the same on every layout.
	if rest, ok := strings.CutPrefix(strings.ToLower(k), "code:"); ok {
		if n, err := strconv.Atoi(rest); err == nil && n > 0 && n < 768 {
			// One spelling per key (code:053 is code:53), as key
			// events are looked up.
			return "code:" + strconv.Itoa(n), nil
		}
		return "", fmt.Errorf("code must be an evdev key code like code:2")
	}
	if r := []rune(k); len(r) == 1 {
		// Binds match the unshifted keysym, so É means é.
		if name, ok := runeKeysyms[unicode.ToLower(r[0])]; ok {
			return name, nil
		}
		if r[0] > unicode.MaxASCII {
			return "", fmt.Errorf("write %q by its xkb keysym name", k)
		}
		return strings.ToLower(k), nil
	}
	if name, ok := namedKeys[strings.ToLower(k)]; ok {
		return name, nil
	}
	if len(k) <= 3 && (k[0] == 'f' || k[0] == 'F') {
		if n, err := strconv.Atoi(k[1:]); err == nil && n >= 1 && n <= 24 {
			return "F" + k[1:], nil
		}
	}
	return k, nil
}

// parseTransform accepts the wl_output.transform names.
func parseTransform(v string) (domain.BufferTransform, error) {
	switch v {
	case "normal":
		return 0, nil
	case "90":
		return 1, nil
	case "180":
		return 2, nil
	case "270":
		return 3, nil
	case "flipped":
		return 4, nil
	case "flipped-90":
		return 5, nil
	case "flipped-180":
		return 6, nil
	case "flipped-270":
		return 7, nil
	}
	return 0, fmt.Errorf("invalid transform %q (normal, 90, 180, 270, flipped, flipped-90, flipped-180, flipped-270)", v)
}

// parseScale accepts a decimal (1.5) or a fraction (4/3) between 1 and 4.
func parseScale(v string) (float64, error) {
	var s float64
	var err error
	if num, den, ok := strings.Cut(v, "/"); ok {
		var n, d float64
		n, err = strconv.ParseFloat(strings.TrimSpace(num), 64)
		if err == nil {
			d, err = strconv.ParseFloat(strings.TrimSpace(den), 64)
		}
		if err == nil && d != 0 {
			s = n / d
		}
	} else {
		s, err = strconv.ParseFloat(v, 64)
	}
	if err != nil || !(s >= 1 && s <= 4) {
		return 0, fmt.Errorf("must be between 1 and 4, like 1.5 or 4/3")
	}
	return s, nil
}

// ParseMode parses "WxH" or "WxH@Hz" ("preferred" is accepted); hz is 0 when omitted.
func ParseMode(s string) (w, h int, hz float64, err error) {
	if s == "preferred" {
		return 0, 0, 0, nil
	}
	size, rate, hasRate := strings.Cut(s, "@")
	ws, hs, ok := strings.Cut(size, "x")
	w, e1 := strconv.Atoi(ws)
	h, e2 := strconv.Atoi(hs)
	if !ok || e1 != nil || e2 != nil || w <= 0 || h <= 0 {
		return 0, 0, 0, fmt.Errorf("must be off, preferred, WxH or WxH@Hz, got %q", s)
	}
	if hasRate {
		if hz, err = strconv.ParseFloat(rate, 64); err != nil || hz <= 0 {
			return 0, 0, 0, fmt.Errorf("invalid refresh rate in %q", s)
		}
	}
	return w, h, hz, nil
}

// errCells is the error of a width that is not a cell count.
var errCells = fmt.Errorf("must be a cell count from 1 to 16")

// cells parses a column width in cells: an integer from 1 to 16.
func cells(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 1 && n <= 16
}

// parseTextClick parses hint.text-click: `+`-separated modifier names as in
// binds, or none. cmd is an alias of super here (it is not resolved through
// keyboard.cmd, so the result does not depend on key order).
func parseTextClick(v string) (domain.Mods, error) {
	if strings.ToLower(v) == "none" {
		return 0, nil
	}
	var mods domain.Mods
	for _, p := range strings.Split(v, "+") {
		var m domain.Mods
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "shift":
			m = domain.ModShift
		case "ctrl":
			m = domain.ModCtrl
		case "alt":
			m = domain.ModAlt
		case "super", "cmd":
			m = domain.ModSuper
		default:
			return 0, fmt.Errorf("unknown modifier %q (use shift, ctrl, alt, super or cmd joined by +, or none)", p)
		}
		if mods&m != 0 {
			return 0, fmt.Errorf("duplicate modifier %q", p)
		}
		mods |= m
	}
	return mods, nil
}
