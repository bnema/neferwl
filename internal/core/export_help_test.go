package core

import "github.com/bnema/neferwl/internal/domain"

// HelpSheet builds the shortcut sheet of cfg's default bind table, and the
// number of binds its rows show.
func HelpSheet(cfg domain.Config) (*domain.HelpContent, int, int, error) {
	table, err := bindTable(cfg.Binds, cfg)
	if err != nil {
		return nil, 0, 0, err
	}
	cmd := map[string]domain.Mods{"super": domain.ModSuper, "alt": domain.ModAlt, "ctrl": domain.ModCtrl}[cfg.Keyboard.CmdKey]
	h, shown := helpBuild(table, "", cmd, cfg.Keyboard.CmdKey)
	return h, shown, len(table), nil
}
