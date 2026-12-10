package core

import (
	"strconv"

	"github.com/bnema/neferwl/internal/ports"
)

// activeBinds is the bind table keys run in: the active mode's, which
// replaces the default one.
func (c *Core) activeBinds() map[binding]Action {
	if c.mode != "" {
		return c.modes[c.mode]
	}
	return c.binds
}

// lookupBind finds key's action in table: a bind on the keysym wins; then
// the unshifted keysym (Cmd+Shift+1 prints exclam on US); then the physical
// key (code:N). The default help bind (weakBind) is the exception: "?" is
// shifted on most layouts, so a user bind or "none" on its unshifted or
// physical key (cmd+shift+slash on US, cmd+shift+comma on AZERTY) wins.
func (c *Core) lookupBind(table map[binding]Action, key ports.KeyEvent) (Action, bool) {
	tiers := [3]binding{{key: keyName(key.Keysym), mods: key.Mods}}
	n := 1
	if key.Base != "" {
		tiers[n] = binding{key: keyName(key.Base), mods: key.Mods}
		n++
	}
	if key.Keycode != 0 {
		tiers[n] = binding{key: "code:" + strconv.FormatUint(uint64(key.Keycode), 10), mods: key.Mods}
		n++
	}
	weak := c.mode == "" && c.weakBind.ok && tiers[0] == c.weakBind.b
	for _, b := range tiers[:n] {
		// The weak bind itself, here or as the unshifted keysym of a
		// layout with "?" unshifted, comes last.
		if weak && b == c.weakBind.b {
			continue
		}
		if a, ok := table[b]; ok {
			return a, true
		}
		if weak && c.unbound[b] {
			return "", false
		}
	}
	if weak {
		a, ok := table[tiers[0]]
		return a, ok
	}
	return "", false
}
