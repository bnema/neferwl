package core

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"github.com/stretchr/testify/require"
)

func helpTable(t *testing.T, binds map[string]string) map[binding]Action {
	t.Helper()
	var cfg domain.Config
	cfg.Keyboard.CmdKey = "super"
	table, err := bindTable(binds, cfg)
	require.NoError(t, err)
	return table
}

func helpRows(h *domain.HelpContent) map[string]domain.HelpRow {
	out := map[string]domain.HelpRow{}
	for _, s := range h.Sections {
		for _, r := range s.Rows {
			out[s.Title+"/"+r.Action] = r
		}
	}
	return out
}

func TestHelpSheetMode(t *testing.T) {
	table := helpTable(t, map[string]string{"h": "set-column-width -1", "l": "set-column-width +1", "Return": "mode default"})
	h := helpSheet(table, "resize", domain.ModSuper, "super", binding{})
	require.Equal(t, "Mode resize", h.Title)
	rows := helpRows(h)
	require.Equal(t, "h l", rows["SIZE/width -/+"].Keys)
	require.Equal(t, "Return", rows["CUSTOM/mode default"].Keys)
	require.Equal(t, "Esc to close", h.Footer)
}

func TestHelpToggleAndEscape(t *testing.T) {
	c, _ := flashCore(t)
	c.cfg.Help.Enable, c.cfg.Help.Anchor = true, domain.AnchorBottomRight
	c.binds = helpTable(t, map[string]string{"Cmd+Shift+question": "toggle-help", "Cmd+h": "focus-column-left"})
	c.pressed = map[string]bool{}
	c.applyAction(ActionToggleHelp)
	require.True(t, c.help.shown)
	require.True(t, c.state().Help)
	o, ok := c.helpOverlay(c.cur())
	require.True(t, ok)
	require.Equal(t, domain.OverlayHelp, o.Kind)
	require.Equal(t, domain.AnchorBottomRight, o.Anchor)
	require.NotNil(t, o.Help)
	o2, _ := c.helpOverlay(c.cur())
	require.Equal(t, o, o2, "content is built once")

	esc := ports.KeyEvent{Keysym: "Escape", Pressed: true, Keycode: 1}
	handled, err := c.helpEscape(context.Background(), esc)
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, c.help.shown)
	require.True(t, c.pressed[heldKey(esc)], "the release is swallowed")
	handled, err = c.helpEscape(context.Background(), esc)
	require.NoError(t, err)
	require.False(t, handled, "closed sheet lets Escape through")

	c.applyAction(ActionToggleHelp)
	c.applyAction(ActionToggleHelp)
	require.False(t, c.help.shown, "toggle hides")

	c.cfg.Help.Enable = false
	c.applyAction(ActionToggleHelp)
	require.False(t, c.help.shown, "disabled")

	c.cfg.Help.Enable = true
	c.security.Protected = true
	c.applyAction(ActionToggleHelp)
	require.False(t, c.help.shown, "protected session")
}

func TestHelpOverlayFollowsMode(t *testing.T) {
	c, _ := flashCore(t)
	c.cfg.Help.Enable = true
	c.binds = helpTable(t, map[string]string{"Cmd+x": "toggle-help"})
	c.modes = map[string]map[binding]Action{"resize": helpTable(t, map[string]string{"h": "set-column-width -1"})}
	c.applyAction(ActionToggleHelp)
	o, _ := c.helpOverlay(c.cur())
	require.Equal(t, "Shortcuts", o.Help.Title)
	c.mode = "resize"
	o2, _ := c.helpOverlay(c.cur())
	require.Equal(t, "Mode resize", o2.Help.Title)
	require.NotEqual(t, o.Seq, o2.Seq)
	require.True(t, slices.ContainsFunc(o2.Help.Sections, func(s domain.HelpSection) bool { return s.Title == "SIZE" }))
}

// The sheet shows on the focused screen only, and the scene keeps it until
// Escape, which windows never see.
func TestHelpSceneAndEscapeKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		commands := make(chan ports.ClientCommand, 64)
		c, _ := indicatorCoreWith(t, commands)
		c.cfg.Help.Enable, c.cfg.Help.Anchor = true, domain.AnchorBottomRight
		c.binds = helpTable(t, map[string]string{"Cmd+Shift+question": "toggle-help"})
		c.addScreen(domain.OutputInfo{Name: "B", Width: 300, Height: 200})
		helps := func() []string {
			if err := c.publish(context.Background()); err != nil {
				t.Fatal(err)
			}
			var on []string
			for _, s := range <-c.ch.Scenes {
				for _, o := range s.Overlays {
					if o.Kind == domain.OverlayHelp {
						on = append(on, s.Output)
					}
				}
			}
			return on
		}
		// A focused window: keys the sheet does not take reach it.
		c.clientEvent(context.Background(), ports.WindowMapped{ID: 4})
		require.NotZero(t, c.keyboardFocus())
		forwarded := func() []ports.KeyEvent {
			var keys []ports.KeyEvent
			for len(commands) > 0 {
				if fk, ok := (<-commands).(ports.ForwardKey); ok {
					keys = append(keys, fk.Key)
				}
			}
			return keys
		}
		forwarded()
		require.Empty(t, helps())
		require.NoError(t, c.keyEvent(context.Background(), ports.KeyEvent{Keysym: "question", Mods: domain.ModSuper | domain.ModShift, Pressed: true, Keycode: 53}))
		require.Equal(t, []string{c.cur().name()}, helps())
		esc := ports.KeyEvent{Keysym: "Escape", Pressed: true, Keycode: 1}
		require.NoError(t, c.keyEvent(context.Background(), esc))
		require.Empty(t, helps())
		esc.Pressed = false
		require.NoError(t, c.keyEvent(context.Background(), esc))
		require.Empty(t, forwarded(), "Escape press and release stay with the sheet")
		// With the sheet closed, Escape reaches the window.
		esc.Pressed = true
		require.NoError(t, c.keyEvent(context.Background(), esc))
		require.Equal(t, []ports.KeyEvent{esc}, forwarded())
	})
}

// Hint mode takes Escape before the sheet: the sheet steps aside while the
// labels show, so Escape dismisses what is visible, then the sheet returns.
func TestHelpStepsAsideForHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := indicatorCoreWith(t, make(chan ports.ClientCommand, 64))
		c.cfg.Help.Enable, c.cfg.Help.Anchor = true, domain.AnchorBottomRight
		c.binds = helpTable(t, nil)
		c.help.shown = true
		_, ok := c.helpOverlay(c.cur())
		require.True(t, ok)
		c.hint = hintState{phase: hintShown, output: c.cur().name()}
		_, ok = c.helpOverlay(c.cur())
		require.False(t, ok, "sheet over hint labels")
		esc := ports.KeyEvent{Keysym: "Escape", Pressed: true, Keycode: 1}
		require.NoError(t, c.keyEvent(context.Background(), esc))
		require.Equal(t, hintIdle, c.hint.phase)
		require.True(t, c.help.shown)
		_, ok = c.helpOverlay(c.cur())
		require.True(t, ok, "sheet back after the hints")
		// So does an open switcher.
		c.switcher.sc = c.cur()
		c.cur().mon.sw.ws = c.cur().mon.Current()
		_, ok = c.helpOverlay(c.cur())
		require.False(t, ok, "sheet over the switcher")
		c.cur().mon.sw.ws = nil
		_, ok = c.helpOverlay(c.cur())
		require.True(t, ok)
	})
}

// The default help bind yields to a user bind or "none" on the key event's
// unshifted or physical key, on any layout; it still opens the sheet
// otherwise, and an explicit help bind is ordinary.
func TestHelpDefaultBindYields(t *testing.T) {
	c, _ := flashCore(t)
	cfg := c.cfg
	cfg.Keyboard.CmdKey = "super"
	cfg.Help.Enable, cfg.Help.DefaultBind = true, "Cmd+Shift+question"
	cfg.Binds = map[string]string{
		"Cmd+Shift+question": "toggle-help",
		"Cmd+Shift+slash":    "toggle-overview", // US
		"Cmd+Shift+comma":    "maximize-column", // AZERTY
		"Cmd+Shift+code:58":  "close-window",
	}
	cfg.Unbound = []string{"Cmd+Shift+code:59"}
	require.NoError(t, c.apply(cfg))
	shift := domain.ModSuper | domain.ModShift
	key := func(base string, code uint32) ports.KeyEvent {
		return ports.KeyEvent{Keysym: "question", Base: base, Keycode: code, Mods: shift, Pressed: true}
	}
	for _, tc := range []struct {
		name  string
		key   ports.KeyEvent
		want  Action
		bound bool
	}{
		{"US slash bind", key("slash", 53), "toggle-overview", true},
		{"AZERTY comma bind", key("comma", 50), "maximize-column", true},
		{"physical bind", key("", 58), "close-window", true},
		{"none forwards", key("", 59), "", false},
		{"? unshifted, physical bind", key("question", 58), "close-window", true},
		{"? unshifted, physical none", key("question", 59), "", false},
		{"free key", key("apostrophe", 40), ActionToggleHelp, true},
	} {
		a, ok := c.lookupBind(c.binds, tc.key)
		require.Equal(t, tc.bound, ok, tc.name)
		require.Equal(t, tc.want, a, tc.name)
	}
	// The footer names a bind of the user's before the default, which a
	// bind on its key may shadow; alone, the default is named.
	weak, _ := parseBind("Cmd+Shift+question", "super")
	footer := func(binds map[string]string) string {
		return helpSheet(helpTable(t, binds), "", domain.ModSuper, "super", weak).Footer
	}
	require.Equal(t, "⌘ F1 or Esc to close", footer(map[string]string{"Cmd+Shift+question": "toggle-help", "Cmd+F1": "toggle-help"}))
	require.Equal(t, "⌘⇧ ? or Esc to close", footer(map[string]string{"Cmd+Shift+question": "toggle-help"}))
	// An explicit help bind keeps the keysym first.
	cfg.Help.DefaultBind = ""
	require.NoError(t, c.apply(cfg))
	a, _ := c.lookupBind(c.binds, key("slash", 53))
	require.Equal(t, ActionToggleHelp, a)
}

func TestHelpReload(t *testing.T) {
	c, _ := flashCore(t)
	c.cfg.Help.Enable = true
	c.applyAction(ActionToggleHelp)
	require.True(t, c.help.shown)
	cfg := c.cfg
	cfg.Help.Enable = false
	require.NoError(t, c.apply(cfg))
	require.False(t, c.help.shown, "help.enable = off hides it")
	cfg.Help.Enable = true
	require.NoError(t, c.apply(cfg))
	c.applyAction(ActionToggleHelp)
	require.True(t, c.help.shown)
	c.help.content = &domain.HelpContent{}
	require.NoError(t, c.apply(cfg))
	require.Nil(t, c.help.content, "reload rebuilds the sheet")
}

// Two spellings of one workspace end the digit range before that number,
// whichever spelling the map yields: both keep their own rows.
func TestHelpDigitRowSpellings(t *testing.T) {
	keys := map[Action][]helpKey{
		"focus-workspace 1":  {{mods: "⌘", key: "1"}},
		"focus-workspace 2":  {{mods: "⌘", key: "2"}},
		"focus-workspace 3":  {{mods: "⌘", key: "3"}},
		"focus-workspace 03": {{mods: "⌘", key: "3"}},
	}
	row, ok := helpDigitRow(FocusWorkspace, keys)
	require.True(t, ok)
	require.Equal(t, "⌘ 1…2", row)
	require.Len(t, keys, 2)
	require.Contains(t, keys, Action("focus-workspace 3"))
	require.Contains(t, keys, Action("focus-workspace 03"))
}

// Every bind of a table shows exactly once: merged, grouped, split or
// custom.
func TestHelpSheetRows(t *testing.T) {
	table := helpTable(t, map[string]string{
		"Cmd+Left": "focus-column-left", "Cmd+Right": "focus-column-right", // merged
		"Cmd+Shift+Left": "move-column-left", "Cmd+Shift+Right": "move-column-right", "Cmd+Shift+h": "move-column-left", // split
		"Cmd+1": "focus-workspace 1", "Cmd+2": "focus-workspace 2", // grouped
		"Cmd+F5": "focus-workspace 5", // numbered, alone
		"Cmd+m":  "mark a; focus-column-left",
		"Cmd+b":  "spawn firefox",
	})
	h := helpSheet(table, "", domain.ModSuper, "super", binding{})
	require.Equal(t, []domain.HelpSection{
		{Title: "FOCUS", Rows: []domain.HelpRow{{Keys: "⌘ ← →", Action: "column"}}},
		{Title: "MOVE", Rows: []domain.HelpRow{{Keys: "⌘⇧ ← / ⌘⇧ h", Action: "move-column-left"}, {Keys: "⌘⇧ →", Action: "move-column-right"}}},
		{Title: "WORKSPACES", Rows: []domain.HelpRow{{Keys: "⌘ 1…2", Action: "go to"}}},
		{Title: "LAUNCH", Rows: []domain.HelpRow{{Keys: "⌘ b", Action: "firefox"}}},
		{Title: "CUSTOM", Rows: []domain.HelpRow{{Keys: "⌘ F5", Action: "focus-workspace 5"}, {Keys: "⌘ m", Action: "mark a; focus-column-left"}}},
	}, h.Sections)
}

func TestHelpNaturalOrder(t *testing.T) {
	keys := []string{"⌘ F10", "⌘ F2", "⌘ F1", "⌘ a", "⌘ F12", "⌘⇧ F1"}
	slices.SortFunc(keys, helpNatural)
	require.Equal(t, []string{"⌘ F1", "⌘ F2", "⌘ F10", "⌘ F12", "⌘ a", "⌘⇧ F1"}, keys)
}
