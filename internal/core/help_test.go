package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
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

// helpDefaults is a copy of the default binds, in canonical config form.
func helpDefaults() map[string]string {
	binds := map[string]string{
		"Cmd+Return": "spawn-terminal", "Cmd+Ctrl+space": "spawn fuzzel", "Cmd+q": "close-window",
		"Cmd+bracketleft": "consume-or-expel-window-left", "Cmd+bracketright": "consume-or-expel-window-right",
		"Cmd+r": "cycle-column-width", "Cmd+f": "maximize-column", "Cmd+t": "toggle-column-tabbed",
		"Cmd+Shift+bracketleft": "tab-window-left", "Cmd+Shift+bracketright": "tab-window-right",
		"Cmd+Shift+f": "toggle-fullscreen", "Cmd+Shift+space": "toggle-floating",
		"Cmd+s": "toggle-stash-visible", "Cmd+Shift+s": "toggle-window-stash", "Cmd+o": "toggle-overview",
		"Cmd+Tab": "switch-column-next", "Cmd+Shift+Tab": "switch-column-prev",
		"Cmd+Prior": "focus-workspace-prev", "Cmd+Next": "focus-workspace-next",
		"Cmd+Shift+Prior": "move-column-to-workspace-prev", "Cmd+Shift+Next": "move-column-to-workspace-next",
		"Cmd+code:12": "scale-down", "Cmd+code:13": "scale-up", "Alt+Ctrl+BackSpace": "quit",
		"Cmd+Shift+question": "toggle-help",
	}
	arrows := map[string]string{"Left": "h", "Down": "j", "Up": "k", "Right": "l"}
	for mods, actions := range map[string][4]string{
		"Cmd":            {"focus-column-left", "focus-window-down", "focus-window-up", "focus-column-right"},
		"Cmd+Shift":      {"move-column-left", "move-window-down", "move-window-up", "move-column-right"},
		"Alt+Cmd":        {"set-column-width -1", "set-window-height +10%", "set-window-height -10%", "set-column-width +1"},
		"Cmd+Ctrl":       {"focus-monitor-left", "focus-monitor-down", "focus-monitor-up", "focus-monitor-right"},
		"Cmd+Ctrl+Shift": {"move-workspace-to-monitor-left", "move-workspace-next", "move-workspace-prev", "move-workspace-to-monitor-right"},
	} {
		for i, arrow := range []string{"Left", "Down", "Up", "Right"} {
			binds[mods+"+"+arrow], binds[mods+"+"+arrows[arrow]] = actions[i], actions[i]
		}
	}
	for n := 1; n <= 9; n++ {
		binds[fmt.Sprintf("Cmd+code:%d", n+1)] = fmt.Sprintf("focus-workspace %d", n)
		binds[fmt.Sprintf("Cmd+Shift+code:%d", n+1)] = fmt.Sprintf("move-column-to-workspace %d", n)
	}
	return binds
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

func TestHelpSheetDefaults(t *testing.T) {
	table := helpTable(t, helpDefaults())
	h := helpSheet(table, "", domain.ModSuper, "super")
	var titles []string
	for _, s := range h.Sections {
		titles = append(titles, s.Title)
	}
	require.Equal(t, []string{"FOCUS", "MOVE", "SIZE", "WINDOW", "WORKSPACES", "MONITORS", "LAUNCH", "SYSTEM"}, titles)
	rows := helpRows(h)
	require.Equal(t, "⌘ ← → / ⌘ h l", rows["FOCUS/column"].Keys)
	require.Equal(t, "⌘ ↑ ↓ / ⌘ k j", rows["FOCUS/window"].Keys)
	require.Equal(t, "⌘⇧ ← → / ⌘⇧ h l", rows["MOVE/column"].Keys)
	require.Equal(t, "⌘ [ ]", rows["MOVE/join / leave"].Keys)
	require.Equal(t, "⌘ 1…9", rows["WORKSPACES/go to"].Keys)
	require.Equal(t, "⌘⇧ 1…9", rows["WORKSPACES/send column"].Keys)
	require.Equal(t, "⌘ - =", rows["SIZE/scale -/+"].Keys)
	require.Equal(t, "⌘⌃ Space", rows["LAUNCH/fuzzel"].Keys)
	require.Equal(t, "⌘⇧ ?", rows["SYSTEM/this help"].Keys)
	require.Equal(t, "⌃⌥ Backspace", rows["SYSTEM/quit"].Keys)
	require.Equal(t, "⌘ = Super", h.Note)
	require.Equal(t, "⌘⇧ ? or Esc to close", h.Footer)
	require.Equal(t, h, helpSheet(table, "", domain.ModSuper, "super"), "sheets are stable")
}

// Every bind of the table shows, once: in a merged row or on its own line.
func TestHelpSheetCoversEveryBind(t *testing.T) {
	binds := helpDefaults()
	binds["Cmd+Shift+Right"] = "spawn firefox"   // a pair half rebound
	binds["Cmd+g"] = "hint"                      // a known action
	binds["Cmd+m"] = "mark a; focus-column-left" // a chain
	binds["Cmd+x"] = "focus-column-left"         // a third key for one side
	binds["Super+Alt+x"] = "spawn notify-send x" // super when cmd is ctrl
	delete(binds, "Cmd+code:4")                  // 1…9 cut after 2
	for _, cmd := range []struct {
		mod  domain.Mods
		name string
	}{{domain.ModSuper, "super"}, {domain.ModCtrl, "ctrl"}} {
		var cfg domain.Config
		cfg.Keyboard.CmdKey = cmd.name
		kept := map[string]string{}
		for combo, a := range binds {
			// As the config does: cmd+ctrl means nothing when cmd is ctrl.
			if cmd.name != "ctrl" || !strings.Contains(combo, "Cmd") || !strings.Contains(combo, "Ctrl") {
				kept[combo] = a
			}
		}
		table, err := bindTable(kept, cfg)
		require.NoError(t, err)
		h, shown := helpBuild(table, "", cmd.mod, cmd.name)
		require.Equal(t, len(table), shown, cmd.name)
		rows := helpRows(h)
		require.Contains(t, rows, "MOVE/move-column-left", "split pair")
		require.Contains(t, rows, "FOCUS/focus-column-left", "uneven pair")
		require.Contains(t, rows, "CUSTOM/mark a; focus-column-left")
		require.Contains(t, rows, "LAUNCH/firefox")
		require.Contains(t, rows, "SYSTEM/hint")
		require.Contains(t, rows, "LAUNCH/notify-send x")
		if cmd.name == "super" {
			require.Equal(t, "⌘ 1…2", rows["WORKSPACES/go to"].Keys)
			require.Equal(t, "⌘⌥ x", rows["LAUNCH/notify-send x"].Keys)
		} else {
			require.Equal(t, "⌥ Super+x", rows["LAUNCH/notify-send x"].Keys)
		}
	}
}

func TestHelpSheetMode(t *testing.T) {
	table := helpTable(t, map[string]string{"h": "set-column-width -1", "l": "set-column-width +1", "Return": "mode default"})
	h := helpSheet(table, "resize", domain.ModSuper, "super")
	require.Equal(t, "Mode resize", h.Title)
	rows := helpRows(h)
	require.Equal(t, "h l", rows["SIZE/width -/+"].Keys)
	require.Equal(t, "Return", rows["CUSTOM/mode default"].Keys)
	require.Equal(t, "Esc to close", h.Footer)
}

func TestHelpToggleAndEscape(t *testing.T) {
	c, _ := flashCore(t)
	c.cfg.Help.Enable, c.cfg.Help.Anchor = true, domain.AnchorBottomRight
	c.binds = helpTable(t, helpDefaults())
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
		require.Empty(t, helps())
		require.NoError(t, c.keyEvent(context.Background(), ports.KeyEvent{Keysym: "question", Mods: domain.ModSuper | domain.ModShift, Pressed: true, Keycode: 53}))
		require.Equal(t, []string{c.cur().name()}, helps())
		esc := ports.KeyEvent{Keysym: "Escape", Pressed: true, Keycode: 1}
		require.NoError(t, c.keyEvent(context.Background(), esc))
		require.Empty(t, helps())
		esc.Pressed = false
		require.NoError(t, c.keyEvent(context.Background(), esc))
		for len(commands) > 0 {
			if fk, ok := (<-commands).(ports.ForwardKey); ok && fk.Key.Keysym == "Escape" {
				t.Fatalf("Escape reached a window: %+v", fk)
			}
		}
	})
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
