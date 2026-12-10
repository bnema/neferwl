package core_test

import (
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/adapters/config"
	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/require"
)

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
	h, shown, total, err := core.HelpSheet(config.Defaults())
	require.NoError(t, err)
	require.Equal(t, total, shown)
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
	again, _, _, _ := core.HelpSheet(config.Defaults())
	require.Equal(t, h, again, "sheets are stable")
}

// Every bind of the table shows, once: in a merged row or on its own line.
func TestHelpSheetCoversEveryBind(t *testing.T) {
	for _, cmd := range []string{"super", "alt", "ctrl"} {
		cfg, warnings, err := config.Parse(strings.NewReader("keyboard.cmd = " + cmd + `
bind.cmd+shift+right = spawn firefox
bind.cmd+g = hint
bind.cmd+m = mark a; focus-column-left
bind.cmd+x = focus-column-left
bind.super+alt+x = spawn notify-send x
bind.cmd+3 = none
bind.cmd+shift+r = mode resize
mode.resize.bind.h = set-column-width -1
`))
		require.NoError(t, err)
		require.Empty(t, warnings)
		h, shown, total, err := core.HelpSheet(cfg)
		require.NoError(t, err)
		require.Equal(t, total, shown, cmd)
		rows := helpRows(h)
		require.Contains(t, rows, "MOVE/move-column-left", "split pair")
		require.Contains(t, rows, "FOCUS/focus-column-left", "uneven pair")
		require.Contains(t, rows, "CUSTOM/mark a; focus-column-left")
		require.Contains(t, rows, "CUSTOM/mode resize")
		require.Contains(t, rows, "LAUNCH/firefox")
		require.Contains(t, rows, "SYSTEM/hint")
		require.Contains(t, rows, "LAUNCH/notify-send x")
		require.Equal(t, "⌘ 1…2", rows["WORKSPACES/go to"].Keys, cmd)
		if cmd == "super" {
			require.Equal(t, "⌘⌥ x", rows["LAUNCH/notify-send x"].Keys)
		} else {
			require.Contains(t, rows["LAUNCH/notify-send x"].Keys, "Super+x")
		}
	}
}
