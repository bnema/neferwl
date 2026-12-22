package core

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	workspacedomain "github.com/bnema/neferwl/internal/core/workspace"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

const overlayIDHelp uint64 = 1 << 60

// helpMargin is the sheet's distance from the output edges it is anchored to.
const helpMargin = 24

// help is the owner's shortcut sheet state. content is built when the sheet
// is shown and dropped whenever the bind tables or the mode change.
type help struct {
	shown   bool
	seq     uint64
	content *domain.HelpContent
	mode    string // mode content was built for
}

// helpToggle shows or hides the sheet; disabled or protected sessions only hide it.
func (c *Core) helpToggle() {
	if c.help.shown || !c.cfg.Help.Enable || c.security.Protected {
		c.helpHide()
		return
	}
	c.help.shown = true
}

func (c *Core) helpHide() {
	c.help.shown, c.help.content = false, nil
}

// helpEscape closes the shown sheet on Escape, before modes, the overview
// and windows see it; its release goes nowhere either.
func (c *Core) helpEscape(ctx context.Context, key ports.KeyEvent) (bool, error) {
	if !c.help.shown || !key.Pressed || key.Keysym != "Escape" {
		return false, nil
	}
	c.pressed[heldKey(key)] = true
	c.helpHide()
	return true, c.publish(ctx)
}

// helpOverlay is the sheet on the focused screen, nil when hidden.
func (c *Core) helpOverlay(sc *screen) (domain.Overlay, bool) {
	if !c.help.shown || sc != c.cur() {
		return domain.Overlay{}, false
	}
	// Hint mode and the switcher take the keys first, Escape included:
	// the sheet steps aside while they run, then comes back.
	if c.hint.phase != hintIdle || c.switching() {
		return domain.Overlay{}, false
	}
	if c.help.content == nil || c.help.mode != c.mode {
		var weak binding
		if c.mode == "" && c.weakBind.ok {
			weak = c.weakBind.b
		}
		c.help.content, c.help.mode = helpSheet(c.activeBinds(), c.mode, c.cmdMod, c.cfg.Keyboard.CmdKey, weak), c.mode
		c.help.seq++
	}
	return domain.Overlay{ID: overlayIDHelp, Seq: c.help.seq, Kind: domain.OverlayHelp, Anchor: c.cfg.Help.Anchor, Rect: domain.Rect{X: helpMargin, Y: helpMargin}, Style: osdStyle, Help: c.help.content}, true
}

// Sheet sections, in reading order.
const (
	helpFocus = iota
	helpMove
	helpSize
	helpWindow
	helpWorkspaces
	helpMonitors
	helpLaunch
	helpSystem
	helpCustom
	helpSections
)

var helpSectionTitles = [helpSections]string{"FOCUS", "MOVE", "SIZE", "WINDOW", "WORKSPACES", "MONITORS", "LAUNCH", "SYSTEM", "CUSTOM"}

// helpItem is one known row: actions whose keys are merged into one line,
// in the order the keys are written (left before right).
type helpItem struct {
	section int
	label   string
	actions []Action
}

var helpCatalog = []helpItem{
	{helpFocus, "column", []Action{ActionFocusColumnLeft, ActionFocusColumnRight}},
	{helpFocus, "window", []Action{ActionFocusWindowUp, ActionFocusWindowDown}},
	{helpFocus, "tab", []Action{ActionFocusTabPrev, ActionFocusTabNext}},
	{helpFocus, "last column", []Action{ActionSwitchColumnNext, ActionSwitchColumnPrev}},
	{helpMove, "column", []Action{ActionMoveColumnLeft, ActionMoveColumnRight}},
	{helpMove, "window", []Action{ActionMoveWindowUp, ActionMoveWindowDown}},
	{helpMove, "join / leave", []Action{ActionConsumeOrExpelLeft, ActionConsumeOrExpelRight}},
	{helpMove, "into tab", []Action{ActionTabWindowLeft, ActionTabWindowRight}},
	{helpMove, "tab", []Action{ActionMoveTabPrev, ActionMoveTabNext}},
	{helpSize, "width -/+", []Action{"set-column-width -1", "set-column-width +1"}},
	{helpSize, "height -/+", []Action{"set-window-height -10%", "set-window-height +10%"}},
	{helpSize, "cycle width", []Action{ActionCycleColumnWidth}},
	{helpSize, "scale -/+", []Action{ActionScaleDown, ActionScaleUp}},
	{helpWindow, "max column", []Action{ActionMaximizeColumn}},
	{helpWindow, "fullscreen", []Action{ActionToggleFullscreen}},
	{helpWindow, "floating", []Action{ActionToggleFloating}},
	{helpWindow, "tabbed", []Action{ActionToggleColumnTabbed}},
	{helpWindow, "stash", []Action{ActionToggleStashVisible, ActionToggleWindowStash}},
	{helpWindow, "close", []Action{ActionCloseWindow}},
	{helpWorkspaces, "prev / next", []Action{ActionFocusWorkspacePrev, ActionFocusWorkspaceNext}},
	{helpWorkspaces, "send column", []Action{ActionMoveColumnToWorkspacePrev, ActionMoveColumnToWorkspaceNext}},
	{helpWorkspaces, "send window", []Action{ActionMoveWindowToWorkspacePrev, ActionMoveWindowToWorkspaceNext}},
	{helpWorkspaces, "swap", []Action{ActionMoveWorkspacePrev, ActionMoveWorkspaceNext}},
	{helpWorkspaces, "overview", []Action{ActionToggleOverview}},
	{helpMonitors, "focus", []Action{ActionFocusMonitorLeft, ActionFocusMonitorRight, ActionFocusMonitorUp, ActionFocusMonitorDown}},
	{helpMonitors, "send workspace", []Action{ActionMoveWorkspaceLeft, ActionMoveWorkspaceRight, ActionMoveWorkspaceToMonitorUp, ActionMoveWorkspaceToMonitorDown}},
	{helpLaunch, "terminal", []Action{ActionSpawnTerminal}},
	{helpSystem, "hint", []Action{ActionHint}},
	{helpSystem, "pin window info", []Action{ActionOSDPin}},
	{helpSystem, "this help", []Action{ActionToggleHelp}},
	{helpSystem, "reset displays", []Action{ActionResetOutputs}},
	{helpSystem, "quit", []Action{ActionQuit}},
}

// helpDigits are the numbered workspace actions shown as one "1…9" row.
var helpDigits = []struct {
	op    workspacedomain.WorkspaceOp
	label string
}{{FocusWorkspace, "go to"}, {MoveColumnToWorkspace, "send column"}, {MoveWindowToWorkspace, "send window"}}

// helpKey is one bound key, ready to print.
type helpKey struct {
	mods string // modifier symbols, "" when none
	key  string
	rank int // arrows first, so that pairs line up
}

func (k helpKey) String() string {
	if k.mods == "" {
		return k.key
	}
	return k.mods + " " + k.key
}

// helpSheet builds the sheet of one bind table. Every entry of the table
// appears in exactly one row; rows are sorted, so equal tables give equal
// sheets. weak is the default help bind (zero without one): the footer names
// it only when no other bind toggles the sheet.
func helpSheet(table map[binding]Action, mode string, cmdMod domain.Mods, cmdKey string, weak binding) *domain.HelpContent {
	keys := map[Action][]helpKey{}
	for b, a := range table {
		keys[a] = append(keys[a], helpKeyOf(b, cmdMod))
	}
	for _, ks := range keys {
		slices.SortFunc(ks, func(x, y helpKey) int {
			return cmp.Or(cmp.Compare(x.rank, y.rank), cmp.Compare(len(x.mods), len(y.mods)), cmp.Compare(x.mods, y.mods), cmp.Compare(x.key, y.key))
		})
	}
	var sections [helpSections][]domain.HelpRow
	add := func(section int, ks []string, label string) {
		sections[section] = append(sections[section], domain.HelpRow{Keys: strings.Join(ks, " / "), Action: label})
	}
	for _, it := range helpCatalog {
		var bound []Action
		for _, a := range it.actions {
			if len(keys[a]) > 0 {
				bound = append(bound, a)
			}
		}
		if len(bound) == 0 {
			continue
		}
		if merged, ok := helpMerge(bound, keys); ok {
			add(it.section, merged, it.label)
		} else {
			for _, a := range bound {
				add(it.section, helpStrings(keys[a]), string(a))
			}
		}
		for _, a := range bound {
			delete(keys, a)
		}
	}
	for _, d := range helpDigits {
		if row, ok := helpDigitRow(d.op, keys); ok {
			add(helpWorkspaces, []string{row}, d.label)
		}
	}
	// What is left: commands, numbered or named workspaces, other steps,
	// modes, marks and chains.
	var rest []domain.HelpRow
	var launch []domain.HelpRow
	for a, ks := range keys {
		row := domain.HelpRow{Keys: strings.Join(helpStrings(ks), " / "), Action: string(a)}
		if !strings.Contains(string(a), domain.CommandSeparator) {
			if cmd, ok := strings.CutPrefix(string(a), "spawn "); ok {
				row.Action = strings.TrimSpace(cmd)
				launch = append(launch, row)
				continue
			}
			if _, _, ok := StashCommands(a); ok {
				launch = append(launch, row)
				continue
			}
		}
		rest = append(rest, row)
	}
	byKeys := func(x, y domain.HelpRow) int {
		return cmp.Or(helpNatural(x.Keys, y.Keys), cmp.Compare(x.Action, y.Action))
	}
	slices.SortFunc(launch, byKeys)
	slices.SortFunc(rest, byKeys)
	sections[helpLaunch] = append(sections[helpLaunch], launch...)
	sections[helpCustom] = append(sections[helpCustom], rest...)
	out := &domain.HelpContent{Title: "Shortcuts", Note: string(domain.HelpCmd) + " = " + helpCmdName(cmdKey), Footer: "Esc to close"}
	if mode != "" {
		out.Title = "Mode " + mode
	}
	// The first toggle bind in key order, so equal tables give equal sheets;
	// a bind of the user's before the default, which another bind on its
	// key can shadow.
	var toggles []string
	for b, a := range table {
		if a == ActionToggleHelp && b != weak {
			toggles = append(toggles, helpKeyOf(b, cmdMod).String())
		}
	}
	if len(toggles) == 0 && table[weak] == ActionToggleHelp {
		toggles = append(toggles, helpKeyOf(weak, cmdMod).String())
	}
	if len(toggles) > 0 {
		out.Footer = slices.Min(toggles) + " or " + out.Footer
	}
	for i, rows := range sections {
		if len(rows) > 0 {
			out.Sections = append(out.Sections, domain.HelpSection{Title: helpSectionTitles[i], Rows: rows})
		}
	}
	return out
}

// helpMerge writes the keys of several actions on one line: the n-th key of
// each action side by side ("⌘ ← → / ⌘ h l"). Actions with different key
// counts are not merged.
func helpMerge(actions []Action, keys map[Action][]helpKey) ([]string, bool) {
	n := len(keys[actions[0]])
	for _, a := range actions[1:] {
		if len(keys[a]) != n {
			return nil, false
		}
	}
	out := make([]string, 0, n)
	for i := range n {
		mods := keys[actions[0]][i].mods
		for _, a := range actions {
			if keys[a][i].mods != mods {
				mods = "\x00"
			}
		}
		if mods == "\x00" {
			parts := make([]string, len(actions))
			for j, a := range actions {
				parts[j] = keys[a][i].String()
			}
			out = append(out, strings.Join(parts, " / "))
			continue
		}
		parts := make([]string, len(actions))
		for j, a := range actions {
			parts[j] = keys[a][i].key
		}
		out = append(out, helpKey{mods: mods, key: strings.Join(parts, " ")}.String())
	}
	return out, true
}

// helpDigitRow takes the actions op 1 to n, n ≥ 2, bound each to one key that
// is its digit with the same modifiers, removes them from keys and returns
// their row ("⌘ 1…9"); false when there is no such row.
func helpDigitRow(op workspacedomain.WorkspaceOp, keys map[Action][]helpKey) (string, bool) {
	// Two spellings of one number ("2" and "02") end the range there, so
	// the row does not depend on map order.
	var byN [10]Action
	var dup [10]bool
	for a := range keys {
		if n, o, ok := WorkspaceArg(a); ok && o == op && n >= 1 && n <= 9 {
			dup[n] = dup[n] || byN[n] != ""
			byN[n] = a
		}
	}
	n := 0
	var mods string
	for i := 1; i <= 9; i++ {
		ks := keys[byN[i]]
		if byN[i] == "" || dup[i] || len(ks) != 1 || ks[0].key != strconv.Itoa(i) || i > 1 && ks[0].mods != mods {
			break
		}
		mods, n = ks[0].mods, i
	}
	if n < 2 {
		return "", false
	}
	for i := 1; i <= n; i++ {
		delete(keys, byN[i])
	}
	return helpKey{mods: mods, key: "1…" + strconv.Itoa(n)}.String(), true
}

// helpNatural compares a and b with digit runs as numbers: F2 before F10.
func helpNatural(a, b string) int {
	for a != "" && b != "" {
		da, db := helpDigitRun(a), helpDigitRun(b)
		if da > 0 && db > 0 {
			na, _ := strconv.Atoi(a[:da])
			nb, _ := strconv.Atoi(b[:db])
			if c := cmp.Compare(na, nb); c != 0 {
				return c
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

// helpDigitRun is the length of s's leading digit run, up to 9 digits.
func helpDigitRun(s string) int {
	n := 0
	for n < len(s) && n < 9 && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

func helpStrings(ks []helpKey) []string {
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = k.String()
	}
	return out
}

func helpCmdName(cmdKey string) string {
	switch cmdKey {
	case "alt":
		return "Alt"
	case "ctrl":
		return "Ctrl"
	}
	return "Super"
}

// helpKeyNames are the printed names of keysyms and physical keys.
var helpKeyNames = map[string]string{
	"Left": "←", "Right": "→", "Up": "↑", "Down": "↓",
	"Return": "Return", "space": "Space", "Tab": "Tab", "Escape": "Esc", "BackSpace": "Backspace",
	"Prior": "PgUp", "Next": "PgDn",
	"bracketleft": "[", "bracketright": "]", "braceleft": "{", "braceright": "}",
	"parenleft": "(", "parenright": ")", "question": "?", "slash": "/", "backslash": "\\",
	"comma": ",", "period": ".", "semicolon": ";", "colon": ":", "apostrophe": "'", "quotedbl": "\"",
	"grave": "`", "minus": "-", "equal": "=", "plus": "+", "numbersign": "#", "exclam": "!",
	"at": "@", "dollar": "$", "percent": "%", "asciicircum": "^", "ampersand": "&", "asterisk": "*",
	"underscore": "_", "less": "<", "greater": ">", "bar": "|", "asciitilde": "~",
	// Physical keys: the digit row and the two keys after it, by their US
	// labels.
	"code:2": "1", "code:3": "2", "code:4": "3", "code:5": "4", "code:6": "5",
	"code:7": "6", "code:8": "7", "code:9": "8", "code:10": "9", "code:11": "0",
	"code:12": "-", "code:13": "=",
}

func helpKeyOf(b binding, cmdMod domain.Mods) helpKey {
	k := helpKey{key: b.key, rank: 1}
	if name, ok := helpKeyNames[b.key]; ok {
		k.key = name
	}
	switch b.key {
	case "Left", "Right", "Up", "Down":
		k.rank = 0
	}
	var m strings.Builder
	if b.mods&cmdMod != 0 {
		m.WriteRune(domain.HelpCmd)
	}
	for _, s := range [...]struct {
		mod  domain.Mods
		name string
	}{{domain.ModCtrl, string(domain.HelpCtrl)}, {domain.ModAlt, string(domain.HelpAlt)}, {domain.ModShift, string(domain.HelpShift)}} {
		if b.mods&s.mod != 0 && s.mod != cmdMod {
			m.WriteString(s.name)
		}
	}
	// Super has no symbol of its own: it is written out when it is not cmd.
	if b.mods&domain.ModSuper != 0 && cmdMod != domain.ModSuper {
		k.key = "Super+" + k.key
	}
	k.mods = m.String()
	return k
}
