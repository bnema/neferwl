package core

import (
	"context"
	"fmt"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// BenchmarkWorkspaceSwitch100 alternates between two numbered workspaces
// with 50 tiled windows each, publishing a settled frame on every switch.
func BenchmarkWorkspaceSwitch100(b *testing.B) {
	for _, subscribers := range []bool{false, true} {
		b.Run(fmt.Sprintf("subscribers=%t", subscribers), func(b *testing.B) {
			c, commands := workspaceSwitchRig(b, subscribers)
			m := c.screens[0].mon
			activate := [2]ports.WorkspaceActivate{
				{IDs: []uint64{m.Workspaces[0].ID}},
				{IDs: []uint64{m.Workspaces[1].ID}},
			}
			ctx := context.Background()
			switchWorkspaceAndPublish(b, ctx, c, commands, activate[0])
			switchWorkspaceAndPublish(b, ctx, c, commands, activate[1])
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				switchWorkspaceAndPublish(b, ctx, c, commands, activate[i%2])
			}
		})
	}
}

func workspaceSwitchRig(b *testing.B, subscribers bool) (*Core, <-chan ports.ClientCommand) {
	b.Helper()
	var cfg domain.Config
	cfg.Keyboard.CmdKey = "super"
	cfg.Layout.MaxColumns = 2
	commands := make(chan ports.ClientCommand, 1024)
	ch := Channels{
		Scenes:   make(chan []domain.Scene, 1),
		Commands: commands,
	}
	if subscribers {
		ch.State = make(chan domain.State, 1)
		ch.Workspaces = make(chan domain.Workspaces, 1)
	}
	c, err := New(cfg, ch, testOptions(b, Options{Clock: testSystemClock()}))
	if err != nil {
		b.Fatal(err)
	}
	c.addScreen(domain.OutputInfo{Name: "A", Width: 1920, Height: 1080})
	m := c.screens[0].mon
	const perWorkspace = 50
	for ws := range 2 {
		m.Focus(ws)
		for i := range perWorkspace {
			id := WindowID(ws*perWorkspace + i + 1)
			c.mapLineage(ports.WindowMapped{ID: id})
			m.AddWindow(id)
		}
	}
	return c, commands
}

func switchWorkspaceAndPublish(b *testing.B, ctx context.Context, c *Core, commands <-chan ports.ClientCommand, activate ports.WorkspaceActivate) {
	b.Helper()
	if err := c.activateWorkspaces(ctx, activate); err != nil {
		b.Fatal(err)
	}
	if err := c.publish(ctx); err != nil {
		b.Fatal(err)
	}
	// No sender goroutine is needed: the buffer fits one publish, and we
	// consume every command before the next switch.
	for len(commands) > 0 {
		<-commands
	}
	if c.out.backlog() != 0 {
		b.Fatal("publish overflowed the command buffer")
	}
	if c.screens[0].mon.Current().ID != activate.IDs[0] {
		b.Fatal("workspace switch did not take effect")
	}
	select {
	case scenes := <-c.ch.Scenes:
		if len(scenes) != 1 || scenes[0].Output != "A" || len(scenes[0].Windows) == 0 || scenes[0].Animating {
			b.Fatal("expected a populated, settled scene on output A")
		}
	default:
		b.Fatal("no scene published")
	}
	if c.ch.State != nil {
		if len(c.ch.State) != 1 || len(c.ch.Workspaces) != 1 {
			b.Fatal("workspace switch did not publish both subscriber snapshots")
		}
		<-c.ch.State
		<-c.ch.Workspaces
	}
}
