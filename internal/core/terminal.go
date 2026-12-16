package core

import (
	"slices"
	"strings"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// Automatic terminal requests use a SlotEnv token to place their windows
// on the intended workspace even if focus changes before mapping.

// termRetry is the least time between two terminals for one workspace: a
// terminal that fails, or maps and exits at once, is not respawned in a loop.
const termRetry = 5 * time.Second

// keepsTerminal reports whether empty workspaces get a terminal.
func (c *Core) keepsTerminal() bool {
	return c.opts.Terminal && c.cfg.Terminal.AutoOpen != "off" && len(c.cfg.Terminal.Command) > 0
}

// fillEmpty returns the terminals to spawn for empty workspaces on screen.
// Workspaces with slots are left to them.
func (c *Core) fillEmpty() []domain.SpawnRequest {
	now := c.now()
	c.placement.expireWorkspaceClaims(now)
	if !c.keepsTerminal() {
		return nil
	}
	var reqs []domain.SpawnRequest
	for _, s := range c.screens {
		w := s.mon.Current()
		// A denied workspace is skipped before "first" is spent on it.
		if c.termDenied[w] {
			continue
		}
		if c.cfg.Terminal.AutoOpen == "first" {
			if c.firstTerminalResolved || s != c.cur() || s.name() == "" {
				continue
			}
			c.firstTerminalResolved = true
			if w != s.mon.Workspaces[0] || !w.Empty() || c.hasSlots(w) {
				continue
			}
		}
		if s.name() == "" || !w.Empty() || c.hasSlots(w) || c.placement.workspacePending(w, spawnTerminal) || now.Sub(w.TermAt) < termRetry {
			continue
		}
		c.firstTerminalResolved = true
		w.TermAt = now
		reqs = append(reqs, c.placement.request(c.cfg.Terminal.Command, spawnTarget{kind: spawnTerminal, ws: w, at: now}))
	}
	return reqs
}

// cancelClaim removes a workspace claim minted for a send suppressed by the
// gate. A terminal may be requested again at once.
func (c *Core) cancelClaim(req domain.SpawnRequest) {
	for _, env := range req.Env {
		if token, ok := strings.CutPrefix(env, ports.SlotEnv+"="); ok {
			if target, ok := c.placement.pending[token]; ok && target.kind != spawnSlot {
				if target.kind == spawnTerminal {
					target.ws.TermAt = time.Time{}
				}
				delete(c.placement.pending, token)
			}
		}
	}
}

// denyTerminals drops the terminal requests a barred control request may not
// start: no claim stays, and no retry is due until a show that is not barred.
func (c *Core) denyTerminals(reqs []domain.SpawnRequest) {
	for _, req := range reqs {
		for _, env := range req.Env {
			token, ok := strings.CutPrefix(env, ports.SlotEnv+"=")
			if !ok {
				continue
			}
			if target, ok := c.placement.pending[token]; ok && target.kind == spawnTerminal {
				if c.termDenied == nil {
					c.termDenied = map[*Workspace]bool{}
				}
				c.termDenied[target.ws] = true
				target.ws.TermAt = time.Time{}
				delete(c.placement.pending, token)
			}
		}
	}
}

// pruneTermDenied ends the denial of the workspace a show that is not barred
// put on the focused screen, and forgets the workspaces that no longer exist.
// A denied workspace shown on another output stays denied.
func (c *Core) pruneTermDenied() {
	shown := c.cur().mon.Current()
	for w := range c.termDenied {
		if w == shown || !c.workspaceExists(w) {
			delete(c.termDenied, w)
		}
	}
}

func (c *Core) workspaceExists(w *Workspace) bool {
	for _, s := range c.screens {
		if slices.Contains(s.mon.Workspaces, w) {
			return true
		}
	}
	return false
}

func (c *Core) hasSlots(w *Workspace) bool {
	for key := range c.slots {
		if w.Name != "" && key.workspace == w.Name {
			return true
		}
	}
	return false
}
