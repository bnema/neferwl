package core

import "github.com/bnema/neferwl/internal/domain"

// HelpSheet builds the shortcut sheet of cfg's default bind table.
func HelpSheet(cfg domain.Config) (*domain.HelpContent, error) {
	table, err := bindTable(cfg.Binds, cfg)
	if err != nil {
		return nil, err
	}
	cmd := map[string]domain.Mods{"super": domain.ModSuper, "alt": domain.ModAlt, "ctrl": domain.ModCtrl}[cfg.Keyboard.CmdKey]
	return helpSheet(table, "", cmd, cfg.Keyboard.CmdKey, binding{}), nil
}
