package core

import (
	"context"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

// termDenied stays bounded: a show that is not barred drops the entry of the
// workspace shown and those of workspaces that no longer exist; a denied
// workspace shown on another output stays denied.
func TestTermDeniedBounded(t *testing.T) {
	var cfg domain.Config
	cfg.Keyboard.CmdKey = "super"
	cfg.Layout.MaxColumns = 2
	c := newSizedCore(t, cfg)
	c.addScreen(domain.OutputInfo{Name: "A", Width: 100, Height: 80})
	c.addScreen(domain.OutputInfo{Name: "B", Width: 100, Height: 80})
	focused := c.cur().mon.Current()
	var other *Workspace
	for _, s := range c.screens {
		if s != c.cur() {
			other = s.mon.Current()
		}
	}
	if other == nil || other == focused {
		t.Fatal("need a workspace on another output")
	}
	c.termDenied = map[*Workspace]bool{focused: true, other: true}
	// 50 cycles: each denies a workspace that is then gone.
	for range 50 {
		c.termDenied[&Workspace{}] = true
	}
	c.pruneTermDenied()
	if len(c.termDenied) != 1 || !c.termDenied[other] {
		t.Fatalf("termDenied = %d entries, want only the other output's workspace", len(c.termDenied))
	}
}

// The first automatic terminal is owed until one starts: a barred request
// must not spend it, and the denied workspace does not spend it either.
func TestBarredSpawnEmptyKeepsFirstTerminal(t *testing.T) {
	var cfg domain.Config
	cfg.Keyboard.CmdKey = "super"
	cfg.Layout.MaxColumns = 2
	cfg.Terminal.AutoOpen = "first"
	cfg.Terminal.Command = []string{"foot"}
	spawn := make(chan domain.SpawnRequest, 4)
	c, err := New(cfg, Channels{Spawn: spawn, Scenes: make(chan []domain.Scene, 1), Layouts: make(chan domain.Layout, 1), Constraints: make(chan domain.PointerConstraint, 1), State: make(chan domain.State, 1), Workspaces: make(chan domain.Workspaces, 1)}, testOptions(t, Options{Terminal: true}))
	if err != nil {
		t.Fatal(err)
	}
	c.addScreen(domain.OutputInfo{Name: "A", Width: 100, Height: 80})
	ctx := context.Background()
	c.spawnBarred = true
	if err := c.spawnEmpty(ctx); err != nil {
		t.Fatal(err)
	}
	c.spawnBarred = false
	if c.firstTerminalResolved || len(spawn) != 0 || len(c.termDenied) != 1 {
		t.Fatalf("barred: resolved=%v spawned=%d denied=%d", c.firstTerminalResolved, len(spawn), len(c.termDenied))
	}
	// Denied: even unbarred, nothing starts nor is "first" spent until a show.
	if err := c.spawnEmpty(ctx); err != nil {
		t.Fatal(err)
	}
	if c.firstTerminalResolved || len(spawn) != 0 {
		t.Fatalf("denied workspace: resolved=%v spawned=%d", c.firstTerminalResolved, len(spawn))
	}
	c.pruneTermDenied()
	if err := c.spawnEmpty(ctx); err != nil {
		t.Fatal(err)
	}
	if len(spawn) != 1 || (<-spawn).Argv[0] != "foot" {
		t.Fatal("the first terminal did not start after the show")
	}
}
