package core_test

import (
	"context"
	"image"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

type multiRig struct {
	client   chan ports.ClientEvent
	input    chan ports.InputEvent
	output   chan ports.OutputEvent
	reload   chan domain.ConfigChanged
	commands chan ports.ClientCommand
	scenes   chan []domain.Scene
	spawn    chan domain.SpawnRequest
	state    chan domain.State
	cfg      domain.Config
	// terminal: plug acknowledges each layout, as wayland does once its
	// outputs can be bound, which lets automatic terminals start.
	terminal bool
}

var (
	left  = domain.OutputInfo{Name: "DP-1", Make: "Acme", Model: "A", Serial: "1", Width: 200, Height: 100}
	right = domain.OutputInfo{Name: "DP-2", Make: "Acme", Model: "B", Serial: "2", Width: 400, Height: 200}
	third = domain.OutputInfo{Name: "DP-3", Make: "Acme", Model: "C", Serial: "3", Width: 300, Height: 100}
)

// startMulti runs core with Alt as Cmd, no border and no gaps, and plugs
// the given outputs in order.
func startMulti(t *testing.T, edit func(*domain.Config), outs ...domain.OutputInfo) *multiRig {
	t.Helper()
	return startRig(t, false, edit, outs...)
}

// startRig is startMulti; terminal enables the configured automatic-open policy.
func startRig(t *testing.T, terminal bool, edit func(*domain.Config), outs ...domain.OutputInfo) *multiRig {
	t.Helper()
	return startRigWith(t, core.Options{Terminal: terminal}, edit, outs...)
}

// startRigWith is startRig with explicit core options.
func startRigWith(t *testing.T, opts core.Options, edit func(*domain.Config), outs ...domain.OutputInfo) *multiRig {
	t.Helper()
	return startRigWithChannels(t, opts, edit, nil, outs...)
}

// startRigWithChannels is startRigWith; wire edits the channels core gets.
func startRigWithChannels(t *testing.T, opts core.Options, edit func(*domain.Config), wire func(*core.Channels), outs ...domain.OutputInfo) *multiRig {
	t.Helper()
	cfg := altCmdDefaults()
	cfg.Border.Width = 0
	if edit != nil {
		edit(&cfg)
	}
	r := &multiRig{
		client: make(chan ports.ClientEvent, 16), input: make(chan ports.InputEvent, 16),
		output: make(chan ports.OutputEvent, 4), reload: make(chan domain.ConfigChanged, 4),
		commands: make(chan ports.ClientCommand, 1024), scenes: make(chan []domain.Scene, 1), spawn: make(chan domain.SpawnRequest, 16), state: make(chan domain.State, 1), cfg: cfg,
		terminal: opts.Terminal,
	}
	ch := core.Channels{Client: r.client, Input: r.input, Output: r.output, Config: r.reload, Commands: r.commands, Scenes: r.scenes, Spawn: r.spawn, State: r.state}
	if wire != nil {
		wire(&ch)
	}
	// Without commands nothing applies layouts, so nothing acknowledges them.
	r.terminal = r.terminal && ch.Commands != nil
	c, err := core.New(cfg, ch, testOptions(t, opts))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() { cancel(); discardedErr := <-done; _ = discardedErr })
	for _, o := range outs {
		r.plug(t, o)
	}
	return r
}

func (r *multiRig) plug(t *testing.T, o domain.OutputInfo) []domain.Scene {
	t.Helper()
	r.output <- ports.OutputAdded{Info: o}
	set := receive(t, r.scenes)
	if r.terminal {
		r.applyLayout(t)
	}
	return set
}

// applyLayout acknowledges the latest SetOutputs sent, as wayland does once
// it applied it; the commands read before it are dropped.
func (r *multiRig) applyLayout(t *testing.T) {
	t.Helper()
	synctest.Wait()
	r.client <- ports.OutputsApplied{Serial: lastOutputs(t, r.commands).Serial}
	synctest.Wait()
}

func (r *multiRig) key(t *testing.T, sym string, mods domain.Mods) []domain.Scene {
	t.Helper()
	r.input <- ports.KeyEvent{Keysym: sym, Mods: mods, Pressed: true}
	s := receive(t, r.scenes)
	r.input <- ports.KeyEvent{Keysym: sym, Mods: mods}
	return s
}

func (r *multiRig) mapWindow(t *testing.T, id domain.WindowID) []domain.Scene {
	t.Helper()
	r.client <- ports.WindowMapped{ID: id}
	return receive(t, r.scenes)
}

// shown returns the visible window IDs of each output, by connector.
func shown(set []domain.Scene) map[string][]domain.WindowID {
	out := map[string][]domain.WindowID{}
	for _, s := range set {
		out[s.Output] = []domain.WindowID{}
		for _, w := range s.Windows {
			if !w.Hidden {
				out[s.Output] = append(out[s.Output], w.ID)
			}
		}
	}
	return out
}

func lastOutputs(t *testing.T, ch chan ports.ClientCommand) ports.SetOutputs {
	t.Helper()
	var last ports.SetOutputs
	found := false
	for len(ch) > 0 {
		if v, ok := (<-ch).(ports.SetOutputs); ok {
			last, found = v, true
		}
	}
	if !found {
		t.Fatal("no SetOutputs")
	}
	return last
}

func TestOutputsLeftToRight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: "DP-2", Scale: 2}, {Name: "DP-1"}}
		}, left, right)
		out := lastOutputs(t, r.commands)
		// Config order wins: DP-2 (200x100 logical at scale 2), then DP-1.
		if len(out.Outputs) != 2 || out.Outputs[0].Info.Name != "DP-2" || out.Outputs[0].X != 0 || out.Outputs[0].Width != 200 ||
			out.Outputs[1].Info.Name != "DP-1" || out.Outputs[1].X != 200 || out.Focused != "DP-1" {
			t.Fatalf("%+v", out)
		}

	})
}

func TestLayoutPerOutput(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		r := startLanding(t, animated, func(c *domain.Config) {
			c.Layout.MaxColumns = 2
			c.Layout.Outputs = []domain.OutputLayout{{Output: "Acme B 2", MaxColumns: 4, Overflow: "fixed"}}
		}, left, right)
		layoutPerOutput(t, r)
	})
}

func layoutPerOutput(t *testing.T, r *landRig) {
	r.mapLanded(t, 1)
	r.keyLanded(t, "Right", domain.ModAlt|domain.ModCtrl)
	var set []domain.Scene
	for id := domain.WindowID(2); id <= 6; id++ {
		set = r.mapLanded(t, id)
	}
	// DP-2: four columns of 100; the fifth window splits the last one
	// (fixed) instead of scrolling.
	if got := shown(set); len(got["DP-2"]) != 5 {
		t.Fatal(got)
	}
	for _, s := range set {
		for _, w := range s.Windows {
			// DP-1 keeps the default: one window of two columns fills it.
			if want := map[string]int{"DP-1": 200, "DP-2": 100}[s.Output]; w.Rect.W != want {
				t.Fatalf("%s: %+v", s.Output, w)
			}
		}
	}
}

// widths returns the window widths on one output.
func widths(set []domain.Scene, output string) []int {
	var out []int
	for _, s := range set {
		for _, w := range s.Windows {
			if s.Output == output {
				out = append(out, w.Rect.W)
			}
		}
	}
	return out
}

func TestLayoutPerOutputFollowsMonitorAndReload(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		r := startLanding(t, animated, func(c *domain.Config) {
			c.Layout.MaxColumns = 1
			c.Layout.Outputs = []domain.OutputLayout{{Output: "Acme B 2", LayoutRules: domain.LayoutRules{MaxColumns: 2}}}
		}, right)
		layoutPerOutputFollowsMonitorAndReload(t, r)
	})
}

func layoutPerOutputFollowsMonitorAndReload(t *testing.T, r *landRig) {
	r.mapLanded(t, 1)
	if got := widths(r.mapLanded(t, 2), "DP-2"); !slices.Equal(got, []int{200, 200}) {
		t.Fatal(got)
	}
	// Another monitor on DP-2: the key rule no longer applies.
	other := right
	other.Serial = "3"
	if got := widths(r.land(r.plug(t, other)), "DP-2"); !slices.Equal(got, []int{400, 400}) {
		t.Fatal(got)
	}
	// Back to the first monitor, then a reload drops the rule.
	r.land(r.plug(t, right))
	cfg := r.cfg
	cfg.Layout.Outputs = nil
	r.reload <- domain.ConfigChanged{Config: cfg}
	if got := widths(r.land(receive(t, r.scenes)), "DP-2"); !slices.Equal(got, []int{400, 400}) {
		t.Fatal(got)
	}
}

func TestExplicitOutputPositionAndAutomaticFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: "DP-1"}, {Name: "DP-2", Pos: &image.Point{X: 100, Y: 40}}}
		}, left, right)
		out := lastOutputs(t, r.commands)
		if len(out.Outputs) != 2 || out.Outputs[0].X != 500 || out.Outputs[0].Y != 0 || out.Outputs[1].X != 100 || out.Outputs[1].Y != 40 {
			t.Fatalf("unexpected positions: %+v", out.Outputs)
		}
		r.cfg.Outputs[1].Pos = &image.Point{X: -200, Y: 12}
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		_ = receive(t, r.scenes)
		out = lastOutputs(t, r.commands)
		if out.Outputs[0].X != 200 || out.Outputs[1].X != -200 || out.Outputs[1].Y != 12 {
			t.Fatalf("unexpected positions after reload: %+v", out.Outputs)
		}

	})
}

func TestRelativeOutputPlacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{
				{Name: "DP-1"},
				{Name: "DP-2", Anchor: domain.OutputAnchor{Relation: domain.RelationBelow, To: "DP-1", Offset: 30}},
				{Name: "DP-3", Anchor: domain.OutputAnchor{Relation: domain.RelationRightOf, To: "DP-2", Offset: -10}},
			}
		}, left, right, third)
		positions := func() [][2]int {
			t.Helper()
			var got [][2]int
			for _, o := range lastOutputs(t, r.commands).Outputs {
				got = append(got, [2]int{o.X, o.Y})
			}
			return got
		}
		// DP-1 is 200x100, DP-2 400x200 logical.
		if got, want := positions(), [][2]int{{0, 0}, {30, 100}, {430, 90}}; !slices.Equal(got, want) {
			t.Fatalf("positions %v, want %v", got, want)
		}
		// A reload with another offset moves the output.
		r.cfg.Outputs[1].Anchor.Offset = -50
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		_ = receive(t, r.scenes)
		if got, want := positions(), [][2]int{{0, 0}, {-50, 100}, {350, 90}}; !slices.Equal(got, want) {
			t.Fatalf("positions after offset reload %v, want %v", got, want)
		}
		// Scaling the reference down moves the output below it.
		r.cfg.Outputs[0].Scale = 2
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		_ = receive(t, r.scenes)
		if got, want := positions(), [][2]int{{0, 0}, {-50, 50}, {350, 40}}; !slices.Equal(got, want) {
			t.Fatalf("positions after scale reload %v, want %v", got, want)
		}

	})
}

func TestRelativeOutputWithoutReferenceIsAutomatic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: "DP-2", Anchor: domain.OutputAnchor{Relation: domain.RelationRightOf, To: "DP-1", Offset: 25}}}
		}, right)
		if out := lastOutputs(t, r.commands).Outputs; len(out) != 1 || out[0].X != 0 || out[0].Y != 0 {
			t.Fatalf("without reference: %+v", out)
		}
		// Plugging the reference restores the relation (DP-1 is 200 wide).
		r.plug(t, left)
		out := lastOutputs(t, r.commands).Outputs
		if len(out) != 2 || out[0].Info.Name != "DP-2" || out[1].Info.Name != "DP-1" {
			t.Fatalf("outputs %+v", out)
		}
		if out[0].X != 200 || out[0].Y != 25 || out[1].X != 0 || out[1].Y != 0 {
			t.Fatalf("placement %+v", out)
		}

	})
}

func TestWindowsOpenOnFocusedOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		set := r.mapWindow(t, 2)
		if got := shown(set); len(got["DP-1"]) != 1 || got["DP-1"][0] != 1 || len(got["DP-2"]) != 1 || got["DP-2"][0] != 2 {
			t.Fatal(got)
		}
		// Only the focused output draws a focused window.
		for _, s := range set {
			for _, w := range s.Windows {
				if w.Focused != (s.Output == "DP-2") {
					t.Fatalf("%s: %+v", s.Output, w)
				}
			}
		}

	})
}

func TestFocusColumnCrossesOutputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		// The only column is the edge: focus moves to the right output.
		r.key(t, "Right", domain.ModAlt)
		r.mapWindow(t, 2)
		for len(r.commands) > 0 {
			<-r.commands
		}
		r.key(t, "Left", domain.ModAlt)
		var focus domain.WindowID
		for len(r.commands) > 0 {
			if v, ok := (<-r.commands).(ports.FocusWindow); ok {
				focus = v.ID
			}
		}
		if focus != 1 {
			t.Fatal(focus)
		}

	})
}

func TestPointerCrossesOutputs(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		pointerCrossesOutputs(t, startLanding(t, animated, nil, left, right))
	})
}

func pointerCrossesOutputs(t *testing.T, r *landRig) {
	r.mapLanded(t, 1)
	r.keyLanded(t, "Right", domain.ModAlt|domain.ModCtrl)
	r.mapLanded(t, 2)
	for len(r.commands) > 0 {
		<-r.commands
	}
	// DP-2 starts at x 200: global (250, 50) is (50, 50) on window 2.
	r.input <- ports.PointerMotion{X: 250, Y: 50}
	if v := command(t, r.commands); v != (ports.PointerFocus{ID: 2, X: 50, Y: 50}) {
		t.Fatal(v)
	}
	// Back on DP-1, then below it (100 high): off every output, y stays on DP-1.
	r.input <- ports.PointerMotion{X: 10, Y: 50}
	r.input <- ports.PointerMotion{X: 10, Y: 150}
	for {
		if v, ok := command(t, r.commands).(ports.PointerMotionTo); ok && v.Y == 99 {
			if v.ID != 1 || v.X != 10 {
				t.Fatal(v)
			}
			break
		}
	}
	// A click focuses the output under the pointer.
	r.input <- ports.PointerButton{Button: 0x110, Pressed: true}
	set := receive(t, r.scenes)
	for _, s := range set {
		for _, w := range s.Windows {
			if w.Focused != (w.ID == 1) {
				t.Fatalf("%s: %+v", s.Output, w)
			}
		}
	}
}

func TestMoveWorkspaceToMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		set := r.key(t, "Right", domain.ModAlt|domain.ModCtrl|domain.ModShift)
		if got := shown(set); len(got["DP-1"]) != 0 || len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}
		// It is DP-2's now: unplugging DP-1 does not move it.
		r.output <- ports.OutputRemoved{Name: "DP-1"}
		set = receive(t, r.scenes)
		if len(set) != 1 || set[0].Output != "DP-2" || len(shown(set)["DP-2"]) != 1 {
			t.Fatal(shown(set))
		}

	})
}

func TestMonitorActionsFollowGeometry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{
				{Name: "DP-1"},
				{Name: "DP-2", Anchor: domain.OutputAnchor{Relation: domain.RelationBelow, To: "DP-1"}},
			}
			// Without a default bind; these replace move-workspace-prev/next.
			c.Binds["Cmd+Ctrl+Shift+Up"] = string(core.ActionMoveWorkspaceToMonitorUp)
			c.Binds["Cmd+Ctrl+Shift+Down"] = string(core.ActionMoveWorkspaceToMonitorDown)
		}, left, right)
		// SetOutputs is sent only when the focus or layout changed.
		current := lastOutputs(t, r.commands).Focused
		focused := func() string {
			for len(r.commands) > 0 {
				if v, ok := (<-r.commands).(ports.SetOutputs); ok {
					current = v.Focused
				}
			}
			return current
		}
		cmdCtrl := domain.ModAlt | domain.ModCtrl
		// DP-1 is focused and has no neighbor left, right or up.
		r.mapWindow(t, 1)
		for _, k := range []string{"Left", "Right", "Up"} {
			r.key(t, k, cmdCtrl)
			if got := focused(); got != "DP-1" {
				t.Fatalf("%s moved focus to %s", k, got)
			}
		}
		r.key(t, "Down", cmdCtrl)
		if got := focused(); got != "DP-2" {
			t.Fatalf("focus-monitor-down: %s", got)
		}
		r.key(t, "k", cmdCtrl)
		if got := focused(); got != "DP-1" {
			t.Fatalf("focus-monitor-up (vim twin): %s", got)
		}
		// The workspace goes to the monitor below and focus follows it.
		set := r.key(t, "Down", cmdCtrl|domain.ModShift)
		if got := shown(set); len(got["DP-1"]) != 0 || len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}
		set = r.key(t, "Up", cmdCtrl|domain.ModShift)
		if got := shown(set); len(got["DP-1"]) != 1 || len(got["DP-2"]) != 0 {
			t.Fatalf("move-workspace-to-monitor-up: %v", got)
		}

	})
}

func TestUnplugMovesWorkspacesAndReplugReturnsThem(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		r := startLanding(t, animated, nil, left, right)
		r.mapLanded(t, 1)
		r.keyLanded(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.mapLanded(t, 2)
		// Unplug DP-2 while it is focused: its workspace joins DP-1 below its own.
		r.output <- ports.OutputRemoved{Name: "DP-2"}
		set := r.land(receive(t, r.scenes))
		if len(set) != 1 || len(shown(set)["DP-1"]) != 1 || shown(set)["DP-1"][0] != 1 {
			t.Fatal(shown(set))
		}
		// Cmd+2 shows the guest.
		r.input <- ports.KeyEvent{Keysym: "2", Keycode: 3, Mods: domain.ModAlt, Pressed: true}
		set = r.land(receive(t, r.scenes))
		r.input <- ports.KeyEvent{Keysym: "2", Keycode: 3, Mods: domain.ModAlt}
		if got := shown(set)["DP-1"]; len(got) != 1 || got[0] != 2 {
			t.Fatal(got)
		}
		// Replugged while on screen: the guest stays until the user leaves it.
		set = r.land(r.plug(t, right))
		if got := shown(set); len(got["DP-1"]) != 1 || got["DP-1"][0] != 2 || len(got["DP-2"]) != 0 {
			t.Fatal(got)
		}
		r.input <- ports.KeyEvent{Keysym: "1", Keycode: 2, Mods: domain.ModAlt, Pressed: true}
		set = r.land(receive(t, r.scenes))
		if got := shown(set); len(got["DP-1"]) != 1 || got["DP-1"][0] != 1 || len(got["DP-2"]) != 1 || got["DP-2"][0] != 2 {
			t.Fatal(got)
		}
	})
}

func TestReplugReturnsHiddenGuestAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.mapWindow(t, 2)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		r.output <- ports.OutputRemoved{Name: "DP-2"}
		receive(t, r.scenes)
		// Not on screen: it goes home as soon as DP-2 is back.
		set := r.plug(t, right)
		if got := shown(set); len(got["DP-2"]) != 1 || got["DP-2"][0] != 2 {
			t.Fatal(got)
		}

	})
}

func TestNamedWorkspaceHomeChangeAppliesLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web", Monitor: "DP-1"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left, right)
		r.key(t, "w", domain.ModAlt)
		r.mapWindow(t, 1)
		r.key(t, "w", domain.ModAlt)
		r.cfg.Workspaces[0].Monitor = "DP-2"
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		receive(t, r.scenes)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		if got := shown(r.key(t, "w", domain.ModAlt)); len(got["DP-1"]) != 0 || len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}

	})
}

func TestNamedWorkspaceOnItsMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web", Monitor: "DP-2"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left)
		// DP-2 is not plugged: web lives on DP-1 as a guest.
		r.key(t, "w", domain.ModAlt)
		r.mapWindow(t, 1)
		r.key(t, "w", domain.ModAlt)
		// DP-2 arrives: web goes home (not on screen).
		r.plug(t, right)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		set := r.key(t, "w", domain.ModAlt)
		if got := shown(set); len(got["DP-2"]) != 1 || got["DP-2"][0] != 1 {
			t.Fatal(got)
		}

	})
}

func TestLayersStayOnTheirOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		bar := domain.LayerSurface{ID: 9, Layer: domain.LayerTop, Anchor: ports.AnchorTop | ports.AnchorLeft | ports.AnchorRight, Height: 10, ExclusiveZone: 10, Output: "DP-2"}
		r.client <- ports.LayerChanged{Layers: []domain.LayerSurface{bar}}
		set := receive(t, r.scenes)
		for _, s := range set {
			if (len(s.Layers) == 1) != (s.Output == "DP-2") {
				t.Fatalf("%s: %+v", s.Output, s.Layers)
			}
		}
		if set[1].Layers[0].Rect != (domain.Rect{W: 400, H: 10}) {
			t.Fatal(set[1].Layers)
		}

	})
}

func TestScaleBindTargetsFocusedOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) { c.Binds["Alt+equal"] = "scale-up" }, left, right)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		set := r.key(t, "equal", domain.ModAlt)
		if set[0].Scale != 1 || set[1].Scale == 1 {
			t.Fatal(set[0].Scale, set[1].Scale)
		}

	})
}

func TestLastOutputUnpluggedKeepsWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left)
		r.mapWindow(t, 1)
		r.output <- ports.OutputRemoved{Name: "DP-1"}
		if set := receive(t, r.scenes); len(set) != 1 || set[0].Output != "" {
			t.Fatal(shown(set))
		}
		if out := lastOutputs(t, r.commands); len(out.Outputs) != 0 {
			t.Fatalf("%+v", out)
		}
		// Another monitor takes the windows over.
		set := r.plug(t, right)
		if got := shown(set); len(got) != 1 || len(got["DP-2"]) != 1 || got["DP-2"][0] != 1 {
			t.Fatal(got)
		}

	})
}

func TestModeChangeKeepsScreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.mapWindow(t, 2)
		// A new mode on DP-2 is only a new size: nothing moves, focus stays.
		bigger := right
		bigger.Width, bigger.Height = 800, 400
		set := r.plug(t, bigger)
		if got := shown(set); len(got["DP-2"]) != 1 || got["DP-2"][0] != 2 || len(got["DP-1"]) != 1 {
			t.Fatal(got)
		}
		if out := lastOutputs(t, r.commands); out.Focused != "DP-2" || out.Outputs[1].Width != 800 {
			t.Fatalf("%+v", out)
		}

	})
}

func TestPrimaryOutputGetsFocusAtStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: "DP-1"}, {Name: "DP-2", Primary: true}}
		}, left, right)
		out := lastOutputs(t, r.commands)
		// Placed right of DP-1, but focused.
		if out.Focused != "DP-2" || out.Outputs[1].Info.Name != "DP-2" || !out.Outputs[1].Primary || out.Outputs[0].Primary {
			t.Fatalf("%+v", out)
		}
		set := r.mapWindow(t, 1)
		if got := shown(set); len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}

	})
}

func TestMoveColumnCrossesOutputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		// Window 2 is the right column of DP-1: moving right first hits the
		// edge, then the column goes to DP-2 and focus follows it.
		set := r.key(t, "Right", domain.ModAlt|domain.ModShift)
		if got := shown(set); len(got["DP-1"]) != 1 || got["DP-1"][0] != 1 || len(got["DP-2"]) != 1 || got["DP-2"][0] != 2 {
			t.Fatal(got)
		}
		if out := lastOutputs(t, r.commands); out.Focused != "DP-2" {
			t.Fatal(out.Focused)
		}
		// Back left (no terminal kept here, so a last column may move): it
		// lands on the right side of DP-1.
		set = r.key(t, "Left", domain.ModAlt|domain.ModShift)
		if got := shown(set)["DP-1"]; len(got) != 2 {
			t.Fatal(got)
		}
		for _, s := range set {
			for _, w := range s.Windows {
				if w.ID == 2 && (s.Output != "DP-1" || !w.Focused || w.Rect.X == 0) {
					t.Fatalf("%s %+v", s.Output, w)
				}
			}
		}

	})
}

func TestPointerFocusesOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.input <- ports.PointerMotion{X: 250, Y: 50}
		receive(t, r.scenes)
		if out := lastOutputs(t, r.commands); out.Focused != "DP-2" {
			t.Fatal(out.Focused)
		}
		// New windows open where the pointer is.
		if got := shown(r.mapWindow(t, 1)); len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}

	})
}

// layoutRig is a core with an automatic terminal whose wayland side is the
// test: it reads commands and acknowledges layouts on client.
type layoutRig struct {
	client   chan ports.ClientEvent
	commands chan ports.ClientCommand
	spawn    chan domain.SpawnRequest
	output   chan ports.OutputEvent
	scenes   chan []domain.Scene
	cancel   context.CancelFunc
	done     chan error
	joined   bool
}

func startLayoutRig(t *testing.T) *layoutRig {
	t.Helper()
	return startLayoutRigWith(t, nil)
}

// startLayoutRigWith is startLayoutRig with a session security gate.
func startLayoutRigWith(t *testing.T, gate ports.SessionSecurity) *layoutRig {
	t.Helper()
	r := &layoutRig{
		client: make(chan ports.ClientEvent, 4), commands: make(chan ports.ClientCommand, 64),
		// The launcher handoff is deliberately nonblocking. A ready buffered
		// queue tests ordering without requiring core to wait for this reader.
		spawn: make(chan domain.SpawnRequest, 4), output: make(chan ports.OutputEvent, 1),
		scenes: make(chan []domain.Scene, 1), done: make(chan error, 1),
	}
	state := make(chan domain.State, 1)
	c, err := core.New(scrollDefaults(), core.Channels{Client: r.client, Output: r.output, Commands: r.commands, Spawn: r.spawn, Scenes: r.scenes, State: state}, testOptions(t, core.Options{Terminal: true, Security: gate}))
	if err != nil {
		t.Fatal(err)
	}
	var ctx context.Context
	ctx, r.cancel = context.WithCancel(context.Background())
	go func() { r.done <- c.Run(ctx) }()
	t.Cleanup(func() {
		if err := r.stop(t); err != nil {
			t.Error(err)
		}
	})
	receive(t, state) // startup finished; next command belongs to the output event
	return r
}

// stop cancels Run and returns its result; later calls return nil.
func (r *layoutRig) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	if r.joined {
		return nil
	}
	r.joined = true
	return receive(t, r.done)
}

// layout returns the last SetOutputs core sent, unwrapping security
// envelopes, and failing without one.
func (r *layoutRig) layout(t *testing.T) ports.SetOutputs {
	t.Helper()
	synctest.Wait()
	var last ports.SetOutputs
	found := false
	for len(r.commands) > 0 {
		cmd := <-r.commands
		if env, ok := cmd.(ports.SecurityCommand); ok {
			cmd = env.Command
		}
		if v, ok := cmd.(ports.SetOutputs); ok {
			last, found = v, true
		}
	}
	if !found {
		t.Fatal("no SetOutputs")
	}
	return last
}

func (r *layoutRig) noSpawn(t *testing.T, why string) {
	t.Helper()
	synctest.Wait()
	if len(r.spawn) != 0 {
		t.Fatalf("terminal spawned %s: %v", why, <-r.spawn)
	}
}

// The first terminal cannot launch before wayland applied the output
// layout: a client started earlier finds no wl_output and exits.
func TestFirstTerminalFollowsAppliedOutputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startLayoutRig(t)
		r.output <- ports.OutputAdded{Info: left}
		set := r.layout(t)
		if len(set.Outputs) != 1 || set.Outputs[0].Info.Name != left.Name || set.Serial == 0 {
			t.Fatalf("layout: %+v", set)
		}
		receive(t, r.scenes)
		r.noSpawn(t, "before the layout was applied")
		r.client <- ports.OutputsApplied{Serial: set.Serial}
		if req := receive(t, r.spawn); req.Argv[0] != "foot" {
			t.Fatal(req)
		}
	})
}

// Cancellation while the terminal waits for an applied layout ends Run
// without spawning it.
func TestFirstTerminalLayoutWaitCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startLayoutRig(t)
		r.output <- ports.OutputAdded{Info: left}
		r.layout(t)
		r.noSpawn(t, "before the layout was applied")
		if err := r.stop(t); err != nil {
			t.Fatal(err)
		}
		r.noSpawn(t, "after cancellation")
	})
}

// Cancellation joins the outbox sender while it is blocked on a command
// wayland never reads, and no terminal starts.
func TestFirstTerminalCancelJoinsBlockedSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		commands := make(chan ports.ClientCommand) // never read
		spawn := make(chan domain.SpawnRequest, 1)
		output := make(chan ports.OutputEvent, 1)
		state := make(chan domain.State, 1)
		ch := core.Channels{Client: make(chan ports.ClientEvent), Output: output, Commands: commands, Spawn: spawn, Scenes: make(chan []domain.Scene, 1), State: state}
		c, err := core.New(scrollDefaults(), ch, testOptions(t, core.Options{Terminal: true}))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		receive(t, state)
		output <- ports.OutputAdded{Info: left}
		synctest.Wait()
		cancel()
		if err := receive(t, done); err != nil {
			t.Fatal(err)
		}
		if len(spawn) != 0 {
			t.Fatal("terminal spawned with the layout undelivered")
		}
	})
}

// Wayland drops a layout queued under a security epoch that ended before it
// was applied. Core sends it again under the new epoch, and the terminal
// waits for both the acknowledgement and the unlock.
func TestFirstTerminalLayoutSurvivesEpochChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var epoch atomic.Value
		epoch.Store(domain.SecurityState{})
		gate := portsmocks.NewMockSessionSecurity(t)
		gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState { return epoch.Load().(domain.SecurityState) })
		r := startLayoutRigWith(t, gate)
		r.output <- ports.OutputAdded{Info: left}
		dropped := r.layout(t)
		receive(t, r.scenes)
		// The session locks before wayland applied the layout: wayland drops it.
		epoch.Store(domain.SecurityState{Generation: 1, Protected: true})
		r.client <- ports.OutputsApplied{Serial: 0} // any event lets core see the epoch
		resent := r.layout(t)
		if resent.Serial <= dropped.Serial || !slices.EqualFunc(resent.Outputs, dropped.Outputs, domain.OutputPlacement.Equal) {
			t.Fatalf("resent %+v after dropped %+v", resent, dropped)
		}
		r.client <- ports.OutputsApplied{Serial: resent.Serial}
		r.noSpawn(t, "while the session is locked")
		epoch.Store(domain.SecurityState{Generation: 2})
		r.client <- ports.OutputsApplied{Serial: 0}
		if req := receive(t, r.spawn); req.Argv[0] != "foot" {
			t.Fatal(req)
		}
		r.noSpawn(t, "twice")
		for len(r.commands) > 0 {
			cmd := <-r.commands
			if env, ok := cmd.(ports.SecurityCommand); ok {
				cmd = env.Command
			}
			if v, ok := cmd.(ports.SetOutputs); ok {
				t.Fatalf("applied layout sent again on unlock: %+v", v)
			}
		}
	})
}

// Without a command channel nothing applies layouts: terminals do not wait.
func TestFirstTerminalWithoutCommandsDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRigWithChannels(t, core.Options{Terminal: true}, nil, func(ch *core.Channels) { ch.Commands = nil }, left)
		if req := receive(t, r.spawn); req.Argv[0] != "foot" {
			t.Fatal(req)
		}
	})
}

// Automatic terminals wait for OutputsApplied: core refuses a command
// channel without the client events that carry it.
func TestTerminalWithoutClientEventsRejected(t *testing.T) {
	ch := core.Channels{Commands: make(chan ports.ClientCommand, 1), Scenes: make(chan []domain.Scene, 1)}
	if _, err := core.New(scrollDefaults(), ch, testOptions(t, core.Options{Terminal: true})); err == nil {
		t.Fatal("accepted automatic terminals without client events")
	}
}

// Only the latest layout's acknowledgement opens the gate: an older one
// may describe outputs the client cannot bind yet.
func TestFirstTerminalIgnoresStaleOutputsApplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startLayoutRig(t)
		r.output <- ports.OutputAdded{Info: left}
		first := r.layout(t)
		receive(t, r.scenes)
		r.output <- ports.OutputAdded{Info: right}
		second := r.layout(t)
		receive(t, r.scenes)
		if second.Serial <= first.Serial {
			t.Fatalf("serials %d then %d", first.Serial, second.Serial)
		}
		r.client <- ports.OutputsApplied{Serial: first.Serial}
		r.noSpawn(t, "on a stale acknowledgement")
		r.client <- ports.OutputsApplied{Serial: second.Serial}
		if req := receive(t, r.spawn); req.Argv[0] != "foot" {
			t.Fatal(req)
		}
	})
}

func TestTerminalAutoOpenFirstOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, true, nil, left)
		first := receive(t, r.spawn)
		if first.Argv[0] != "foot" {
			t.Fatal(first)
		}
		r.key(t, "Next", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("opened a terminal on the second workspace")
		}

	})
}

func TestTerminalAutoOpenOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, true, func(c *domain.Config) { c.Terminal.AutoOpen = "off" }, left)
		if len(r.spawn) != 0 {
			t.Fatal("opened a terminal with auto-open off")
		}
		r.key(t, "Return", domain.ModAlt)
		if req := receive(t, r.spawn); req.Argv[0] != "foot" || len(req.Env) != 0 {
			t.Fatal(req)
		}

	})
}

func TestTerminalAutoOpenFirstSkipsPopulatedInitialWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, false, nil, left)
		r.mapWindow(t, 1)
		r.cfg.Terminal.AutoOpen = "first"
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		receive(t, r.scenes)
		r.key(t, "Next", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("opened a terminal after the initial workspace opportunity passed")
		}

	})
}

func TestTerminalAutoOpenFirstDoesNotTargetLaterWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, false, nil, left)
		r.key(t, "Next", domain.ModAlt)
		r.cfg.Terminal.AutoOpen = "first"
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		receive(t, r.scenes)
		if len(r.spawn) != 0 {
			t.Fatal("opened the first terminal outside workspace 1")
		}

	})
}

func TestTerminalAutoOpenFirstSurvivesReloadBeforeOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, true, nil)
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		receive(t, r.scenes)
		r.plug(t, left)
		if req := receive(t, r.spawn); req.Argv[0] != "foot" {
			t.Fatal(req)
		}

	})
}

func TestTerminalAutoOpenAllThenFirstDoesNotOpenAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, true, func(c *domain.Config) { c.Terminal.AutoOpen = "all" }, left)
		req := receive(t, r.spawn)
		token := req.Env[0][len(ports.SlotEnv)+1:]
		r.client <- ports.WindowMapped{ID: 1, Slot: token}
		receive(t, r.scenes)
		r.cfg.Terminal.AutoOpen = "first"
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		receive(t, r.scenes)
		r.client <- ports.WindowUnmapped{ID: 1}
		receive(t, r.scenes)
		if len(r.spawn) != 0 {
			t.Fatal("opened a second automatic terminal after all-to-first reload")
		}

	})
}

func TestEmptyWorkspaceGetsTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, true, func(c *domain.Config) { c.Terminal.AutoOpen = "all" }, left, right)
		// One terminal per output, each tagged for its workspace.
		var reqs []domain.SpawnRequest
		for len(reqs) < 2 {
			reqs = append(reqs, receive(t, r.spawn))
		}
		if len(r.spawn) != 0 || reqs[0].Argv[0] != "foot" || reqs[0].Env[0] == reqs[1].Env[0] {
			t.Fatal(reqs, len(r.spawn))
		}
		token := func(req domain.SpawnRequest) string { return req.Env[0][len(ports.SlotEnv)+1:] }
		// The focused screen is DP-2 now; DP-1's terminal still lands on DP-1.
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.applyLayout(t) // the focus is part of the layout
		r.client <- ports.WindowMapped{ID: 1, Slot: token(reqs[0])}
		receive(t, r.scenes)
		r.client <- ports.WindowMapped{ID: 2, Slot: token(reqs[1])}
		set := receive(t, r.scenes)
		if got := shown(set); len(got["DP-1"]) != 1 || len(got["DP-2"]) != 1 || got["DP-1"][0] == got["DP-2"][0] {
			t.Fatal(got)
		}
		// A terminal that exits right after mapping is not respawned at once
		// (no loop for a broken terminal command).
		r.client <- ports.WindowUnmapped{ID: 2}
		receive(t, r.scenes)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		// Applied, so only the retry interval holds the terminal back.
		r.applyLayout(t)
		if len(r.spawn) != 0 {
			t.Fatal("respawned at once")
		}

	})
}

// A terminal that exits is not respawned before termRetry has passed on
// the injected clock, and is once it has.
func TestTerminalRetryFollowsClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newStepClock(t)
		r := startRigWith(t, core.Options{Terminal: true, Clock: clk.clock}, func(c *domain.Config) { c.Terminal.AutoOpen = "all" }, left)
		first := receive(t, r.spawn)
		r.client <- ports.WindowMapped{ID: 1, Slot: token(t, first)}
		receive(t, r.scenes)
		r.client <- ports.WindowUnmapped{ID: 1}
		receive(t, r.scenes)
		if len(r.spawn) != 0 {
			t.Fatal("respawned at once")
		}
		// churn empties the workspace again, so fillEmpty runs at the clock's time.
		churn := func(id domain.WindowID) {
			r.client <- ports.WindowMapped{ID: id}
			receive(t, r.scenes)
			r.client <- ports.WindowUnmapped{ID: id}
			receive(t, r.scenes)
		}
		// termRetry is private to core: stay far below and far above it.
		clk.advance(time.Second)
		churn(2)
		if len(r.spawn) != 0 {
			t.Fatal("respawned before the retry interval")
		}
		clk.advance(time.Minute)
		churn(3)
		if req := receive(t, r.spawn); req.Argv[0] != "foot" {
			t.Fatal(req)
		}

	})
}

func TestLastColumnMovesToNeighborOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startRig(t, true, nil, left, right)
		r.mapWindow(t, 1)
		set := r.key(t, "Right", domain.ModAlt|domain.ModShift)
		if got := shown(set); len(got["DP-1"]) != 0 || len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}

	})
}

func TestKeyboardScreenFocusSticksUntilPointerLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		r.input <- ports.PointerMotion{X: 10, Y: 10}
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		// Jitter on DP-1 keeps DP-2 focused: the next window opens there.
		r.input <- ports.PointerMotion{X: 11, Y: 10}
		if got := shown(r.mapWindow(t, 2)); len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}
		// Entering DP-1 again focuses it.
		r.input <- ports.PointerMotion{X: 250, Y: 10}
		r.input <- ports.PointerMotion{X: 10, Y: 10}
		receive(t, r.scenes)
		if got := shown(r.mapWindow(t, 3)); len(got["DP-1"]) != 2 {
			t.Fatal(got)
		}

	})
}

func TestStateSnapshot(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		r := startLanding(t, animated, nil, left, right)
		r.client <- ports.WindowMapped{ID: 1, AppID: "foot", PID: 100}
		r.land(receive(t, r.scenes))
		r.keyLanded(t, "Right", domain.ModAlt|domain.ModCtrl)
		<-r.state // the channel holds the latest snapshot only
		r.client <- ports.WindowMapped{ID: 2, AppID: "firefox", PID: 200, Sandbox: "org.mozilla.firefox", Xwayland: true}
		r.land(receive(t, r.scenes))
		// Snapshots from before window 2 may still be queued: wait for it.
		st := receive(t, r.state)
		for len(st.Windows) < 2 {
			st = receive(t, r.state)
		}
		want := domain.State{
			Output:  "DP-2",
			Outputs: []domain.OutputState{{Name: "DP-1", Active: 1, Count: 1, WorkspaceID: 1, Width: 200, Height: 100, Scale: 1}, {Name: "DP-2", Active: 1, Count: 1, WorkspaceID: 2, X: 200, Width: 400, Height: 200, Scale: 1}},
			Windows: []domain.WindowState{
				{ID: 1, AppID: "foot", PID: 100, Output: "DP-1", Workspace: 1, WorkspaceID: 1, Visible: true, Column: 1, Row: 1},
				{ID: 2, AppID: "firefox", PID: 200, Sandbox: "org.mozilla.firefox", Xwayland: true, Output: "DP-2", Workspace: 1, WorkspaceID: 2, Visible: true, Column: 1, Row: 1},
			},
		}
		want.Workspaces = []domain.WorkspaceState{
			{Focused: 1, ID: 1, Number: 1, Output: "DP-1", Visible: true, Overflow: "scroll", Columns: []domain.ColumnState{{Rect: domain.Rect{W: 200, H: 100}, Windows: []domain.TileState{{ID: 1, Rect: domain.Rect{W: 200, H: 100}}}}}},
			{ID: 3, Number: 2, Output: "DP-1", Overflow: "scroll", Columns: []domain.ColumnState{}},
			{Focused: 2, ID: 2, Number: 1, Output: "DP-2", Visible: true, Overflow: "scroll", Columns: []domain.ColumnState{{Rect: domain.Rect{W: 400, H: 200}, Windows: []domain.TileState{{ID: 2, Rect: domain.Rect{W: 400, H: 200}}}}}},
			{ID: 4, Number: 2, Output: "DP-2", Overflow: "scroll", Columns: []domain.ColumnState{}},
		}
		want.StashScope = domain.StashScopeWorkspace
		for i := range want.Workspaces {
			want.Workspaces[i].Stash = []domain.WindowID{}
		}
		for i := range want.Outputs {
			want.Outputs[i].HDR = domain.OutputHDRState{Tier: "unavailable", PeakSource: "default", SDRExpand: "auto"}
		}
		for i := range want.Windows {
			want.Windows[i].SDRExpansion = domain.SDRExpansionState{Reason: "output not HDR"}
		}
		want.Window = &want.Windows[1]
		if !reflect.DeepEqual(st, want) {
			t.Fatalf("got  %+v\nwant %+v", st, want)
		}
		// Moving to workspace 2 of DP-2: two workspaces there, window 2 off screen.
		r.input <- ports.KeyEvent{Keysym: "2", Keycode: 3, Mods: domain.ModAlt, Pressed: true}
		r.land(receive(t, r.scenes))
		st = receive(t, r.state)
		// The window keeps its workspace ID; the output now shows the new one.
		if o := st.Outputs[1]; o.Name != "DP-2" || o.Active != 2 || o.Count != 2 || o.WorkspaceID == 0 || o.WorkspaceID == 2 || st.Windows[1].WorkspaceID != 2 || st.Windows[1].Visible || st.Window != nil {
			t.Fatalf("%+v", st)
		}
	})
}

func TestStateFollowsAppIDAndHiddenWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "notes"}}
			c.Binds["Alt+n"] = "workspace notes"
		}, left)
		r.client <- ports.WindowMapped{ID: 1, PID: 100}
		receive(t, r.scenes)
		<-r.state
		// An app ID set after map reaches the state.
		r.client <- ports.WindowAppID{ID: 1, AppID: "foot"}
		receive(t, r.scenes)
		// Snapshots from before the app ID may still be queued.
		for st := receive(t, r.state); st.Windows[0].AppID != "foot"; st = receive(t, r.state) {
		}
		// A hidden workspace on screen: no active number, its name, window 1 off screen.
		r.key(t, "n", domain.ModAlt)
		st := receive(t, r.state)
		if st.Outputs[0].Active != 0 || st.Outputs[0].Workspace != "notes" || st.Windows[0].Visible {
			t.Fatalf("%+v", st)
		}
		// The hidden workspace has its own ID, and the window keeps the one of
		// the workspace it is on.
		if st.Outputs[0].WorkspaceID == 0 || st.Windows[0].WorkspaceID == 0 || st.Outputs[0].WorkspaceID == st.Windows[0].WorkspaceID {
			t.Fatalf("workspace IDs: %+v", st)
		}
		// A window on the configured workspace carries its name; the ID string
		// of ext-workspace and the state file is built from it.
		r.client <- ports.WindowMapped{ID: 2, PID: 200}
		receive(t, r.scenes)
		for st = receive(t, r.state); len(st.Windows) < 2; st = receive(t, r.state) {
		}
		if st.Windows[0].WorkspaceName != "" || st.Windows[1].WorkspaceName != "notes" || st.Windows[1].WorkspaceID != st.Outputs[0].WorkspaceID {
			t.Fatalf("workspace names: %+v", st.Windows)
		}

	})
}

func TestMoveColumnOntoFullscreenStaysVisible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) { c.Layout.Overflow = "fixed" }, left, right)
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		// Window 2 goes to DP-2, alone, and goes fullscreen in place.
		r.key(t, "Right", domain.ModAlt|domain.ModShift)
		r.key(t, "f", domain.ModAlt|domain.ModShift)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		// Window 1 joins from DP-1: the fullscreen ends so it is visible and focused.
		set := r.key(t, "Right", domain.ModAlt|domain.ModShift)
		for _, s := range set {
			for _, w := range s.Windows {
				if w.ID == 1 && (s.Output != "DP-2" || w.Hidden || !w.Focused) {
					t.Fatalf("%s %+v", s.Output, w)
				}
			}
		}

	})
}

// windowsOf lists the tiled windows of an output in scene order, with the
// focused one.
func windowsOf(set []domain.Scene, out string) (ids []domain.WindowID, focused domain.WindowID) {
	for _, s := range set {
		if s.Output != out {
			continue
		}
		for _, w := range s.Windows {
			if !w.Hidden {
				ids = append(ids, w.ID)
			}
			if w.Focused {
				focused = w.ID
			}
		}
	}
	return ids, focused
}

func TestExpelCrossesToFullNeighbor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) { c.Layout.Overflow = "fixed" }, left, right)
		// DP-1 (max 2): [1] [2] [3] in the spiral; consume 3 left gives
		// [1] [2 3], focus on 3 at the bottom of the edge column.
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.mapWindow(t, 3)
		r.key(t, "bracketleft", domain.ModAlt)
		// DP-2: [4] [5], full too.
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.mapWindow(t, 4)
		r.mapWindow(t, 5)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		// Entry now selects the top window of the rightmost column; select 3.
		r.key(t, "Down", domain.ModAlt)
		// Expel right at the edge: 3 stacks under 4, the first column of DP-2.
		set := r.key(t, "bracketright", domain.ModAlt)
		if got, _ := windowsOf(set, "DP-1"); !reflect.DeepEqual(got, []domain.WindowID{1, 2}) {
			t.Fatal(got)
		}
		got, focused := windowsOf(set, "DP-2")
		if !reflect.DeepEqual(got, []domain.WindowID{4, 3, 5}) || focused != 3 {
			t.Fatal(got, focused)
		}
		if out := lastOutputs(t, r.commands); out.Focused != "DP-2" {
			t.Fatal(out.Focused)
		}
		// 3 is not in the edge column of DP-2: it stacks into [5].
		set = r.key(t, "bracketright", domain.ModAlt)
		if got, focused := windowsOf(set, "DP-2"); !reflect.DeepEqual(got, []domain.WindowID{4, 5, 3}) || focused != 3 {
			t.Fatal(got, focused)
		}
		// Now at the edge with no right monitor: nothing moves.
		set = r.key(t, "bracketright", domain.ModAlt)
		if got, focused := windowsOf(set, "DP-2"); !reflect.DeepEqual(got, []domain.WindowID{4, 5, 3}) || focused != 3 {
			t.Fatal(got, focused)
		}

	})
}

func TestExpelOntoFixedFullscreenLeavesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) { c.Layout.Overflow = "fixed" }, left, right)
		// DP-1: [1] [2 3], focus on 3.
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.mapWindow(t, 3)
		r.key(t, "bracketleft", domain.ModAlt)
		// DP-2: [4] [5]; 5 goes fullscreen.
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.mapWindow(t, 4)
		r.mapWindow(t, 5)
		r.key(t, "f", domain.ModAlt|domain.ModShift)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		// Entry now selects the top window of the rightmost column; select 3.
		r.key(t, "Down", domain.ModAlt)
		// 3 joins as a tile: fullscreen ends so it is seen, focused.
		set := r.key(t, "bracketright", domain.ModAlt)
		got, focused := windowsOf(set, "DP-2")
		if !slices.Contains(got, 3) || !slices.Contains(got, 4) || focused != 3 {
			t.Fatal(got, focused)
		}

	})
}

func TestExplicitOverlappingPositionsAndNegativeY(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: "DP-1", Pos: &image.Point{X: 20, Y: -120}}, {Name: "DP-2", Pos: &image.Point{X: 20, Y: -120}}}
		}, left, right)
		out := lastOutputs(t, r.commands)
		if len(out.Outputs) != 2 || out.Outputs[0].Info.Name != "DP-1" || out.Outputs[1].Info.Name != "DP-2" {
			t.Fatalf("ordering: %+v", out.Outputs)
		}
		for _, o := range out.Outputs {
			if o.X != 20 || o.Y != -120 {
				t.Fatalf("explicit position: %+v", o)
			}
		}

	})
}

func TestTerminalTokenClaimedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Plug DP-1 first so its request is unambiguously first. Then plug
		// DP-2 and focus it before either window maps.
		r := startRig(t, true, func(c *domain.Config) { c.Terminal.AutoOpen = "all" }, left)
		first := receive(t, r.spawn)
		r.plug(t, right)
		second := receive(t, r.spawn)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.client <- ports.WindowMapped{ID: 41, Slot: token(t, first), Floating: true, Width: 20, Height: 20}
		receive(t, r.scenes)
		r.client <- ports.WindowMapped{ID: 42, Slot: token(t, first)}
		set := receive(t, r.scenes)
		if got := shown(set); !slices.Equal(got["DP-1"], []domain.WindowID{42}) || !slices.Equal(got["DP-2"], []domain.WindowID{41}) {
			t.Fatalf("first claim: %v", got)
		}
		// Move back to DP-1: the duplicate must follow focus, not the token.
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		r.client <- ports.WindowMapped{ID: 43, Slot: token(t, first)}
		set = receive(t, r.scenes)
		if got := shown(set); !slices.Equal(got["DP-1"], []domain.WindowID{42, 43}) || !slices.Equal(got["DP-2"], []domain.WindowID{41}) {
			t.Fatalf("duplicate claim: %v", got)
		}
		// The other terminal's token remains available despite the first claim.
		r.client <- ports.WindowMapped{ID: 44, Slot: token(t, second)}
		set = receive(t, r.scenes)
		if got := shown(set); !slices.Equal(got["DP-1"], []domain.WindowID{42, 43}) || !slices.Equal(got["DP-2"], []domain.WindowID{44, 41}) {
			t.Fatalf("second claim: %v", got)
		}

	})
}

// From a focused float, the first column focus move leaves the float for
// the columns, even when the column has no neighbor on that side: it does
// not jump to the neighbor monitor.
func TestFocusColumnFromFloatStaysOnMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.mapWindow(t, 1)
		r.client <- ports.WindowMapped{ID: 2, Floating: true, Width: 20, Height: 10}
		receive(t, r.scenes)
		set := r.key(t, "Right", domain.ModAlt)
		var focused []domain.WindowID
		for _, s := range set {
			for _, w := range s.Windows {
				if w.Focused {
					focused = append(focused, w.ID)
					if s.Output != "DP-1" {
						t.Fatalf("focused %d on %s", w.ID, s.Output)
					}
				}
			}
		}
		if !slices.Equal(focused, []domain.WindowID{1}) {
			t.Fatalf("focused %v", focused)
		}

	})
}

// The stash end to end: binds stash tiles, peeking neighbors are dimmed
// and their popups wait, a click selects a peek, and the script state
// tells the stash and whether it is hidden.
func TestStashEndToEnd(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		r := startLanding(t, animated, func(c *domain.Config) { c.Stash.Gap, c.Stash.Dim = 0, 0.5 }, left)
		stashEndToEnd(t, r)
	})
}

func stashEndToEnd(t *testing.T, r *landRig) {
	for id := domain.WindowID(1); id <= 3; id++ {
		r.mapLanded(t, id)
	}
	r.keyLanded(t, "s", domain.ModAlt|domain.ModShift) // 3 stashed
	r.keyLanded(t, "Left", domain.ModAlt)              // stays on 3: its stash's only window
	sc := r.keyLanded(t, "s", domain.ModAlt)
	if got := shown(sc)["DP-1"]; !slices.Equal(got, []domain.WindowID{1, 2}) {
		t.Fatalf("hidden stash: %v", got)
	}
	r.keyLanded(t, "Left", domain.ModAlt) // tiles: from 2 to 1
	sc = r.keyLanded(t, "s", domain.ModAlt|domain.ModShift)
	// Stash 3 1: 1 selected in the middle, 3 peeking left, dimmed.
	var peek, sel domain.SceneWindow
	for _, w := range sc[0].Windows {
		switch w.ID {
		case 3:
			peek = w
		case 1:
			sel = w
		}
	}
	if peek.Hidden || peek.Dim != 0.5 || !peek.Floating || sel.Dim != 0 || sel.Hidden || !sel.Focused || !sel.Floating {
		t.Fatalf("peek %+v selected %+v", peek, sel)
	}
	// A popup of the peek waits until the peek is selected.
	r.client <- ports.PopupRequest{ID: 9, Parent: 3, Positioner: domain.Positioner{Width: 5, Height: 5, AnchorRect: domain.Rect{W: 1, H: 1}}}
	r.client <- ports.PopupMapped{ID: 9}
	sc = receive(t, r.scenes)
	for _, w := range sc[0].Windows {
		if w.ID == 9 {
			t.Fatalf("popup of a peek drawn: %+v", w)
		}
	}
	// A click on the peek (x 0..19 of 200) selects it.
	r.input <- ports.PointerMotion{X: 5, Y: 50}
	r.input <- ports.PointerButton{Button: 0x110, Pressed: true}
	r.land(receive(t, r.scenes))
	st := receive(t, r.state)
	for st.Window == nil || st.Window.ID != 3 {
		st = receive(t, r.state)
	}
	byID := map[domain.WindowID]domain.WindowState{}
	for _, w := range st.Windows {
		byID[w.ID] = w
	}
	if w := byID[3]; !w.Floating || w.StashIndex != 1 || w.StashCount != 2 || w.Hidden || !w.Visible {
		t.Fatalf("window 3 %+v", w)
	}
	if w := byID[2]; w.Floating || w.StashIndex != 0 || w.Hidden {
		t.Fatalf("tile %+v", w)
	}
	r.input <- ports.PointerButton{Button: 0x110}
	r.keyLanded(t, "s", domain.ModAlt)
	st = receive(t, r.state)
	for !st.Windows[0].Hidden {
		st = receive(t, r.state)
	}
	for _, w := range st.Windows {
		if (w.StashIndex > 0) != w.Hidden {
			t.Fatalf("after hide %+v", w)
		}
	}
}

// stateAfter waits for the published state that ok accepts, or fails:
// snapshots from before an event may still be queued.
func stateAfter(t *testing.T, ch <-chan domain.State, ok func(domain.State) bool) domain.State {
	t.Helper()
	for {
		synctest.Wait()
		select {
		case st := <-ch:
			if ok(st) {
				return st
			}
		default:
			t.Fatal("no matching state")
			return domain.State{}
		}
	}
}

// At the ends of the stash, focus moves stay there: no hop to the
// neighbor monitor or workspace.
func TestStashKeepsFocusAtEdges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl) // DP-1
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.key(t, "s", domain.ModAlt|domain.ModShift)
		for _, k := range []string{"Right", "Down"} {
			r.key(t, k, domain.ModAlt)
		}
		// A marker after the keys: its state follows theirs.
		r.mapWindow(t, 9)
		st := stateAfter(t, r.state, func(st domain.State) bool { return len(st.Windows) == 3 })
		if st.Output != "DP-1" || st.Outputs[0].Active != 1 {
			t.Fatalf("output %s active %d", st.Output, st.Outputs[0].Active)
		}

	})
}

// Binds act on the dialog shown over a fullscreen window, not on the window:
// close closes the dialog, a focus move goes back to the window and keeps it
// fullscreen. A dialog of a window on another output opens there.
func TestBindsOnDialogOverFullscreen(t *testing.T) {
	for _, overflow := range []string{"scroll", "fixed"} {
		t.Run(overflow, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startMulti(t, func(c *domain.Config) { c.Layout.Overflow = overflow }, left, right)
				r.key(t, "Left", domain.ModAlt|domain.ModCtrl) // DP-1
				r.mapWindow(t, 1)
				r.mapWindow(t, 2)
				r.key(t, "Left", domain.ModAlt)
				r.key(t, "f", domain.ModAlt|domain.ModShift) // 1 fullscreen
				r.client <- ports.WindowMapped{ID: 9, Floating: true, Width: 10, Height: 10, Parent: 1}
				receive(t, r.scenes)
				st := stateAfter(t, r.state, func(st domain.State) bool { return st.Window != nil && st.Window.ID == 9 })
				if st.Window.ID != 9 {
					t.Fatalf("focus %+v, want the dialog", st.Window)
				}
				for len(r.commands) > 0 {
					<-r.commands
				}
				r.input <- ports.KeyEvent{Keysym: "q", Mods: domain.ModAlt, Pressed: true}
				r.input <- ports.KeyEvent{Keysym: "q", Mods: domain.ModAlt}
				for {
					if v, ok := receive(t, r.commands).(ports.CloseWindow); ok {
						if v.ID != 9 {
							t.Fatalf("closed %d, want the dialog", v.ID)
						}
						break
					}
				}
				scenes := r.key(t, "Right", domain.ModAlt)
				st = stateAfter(t, r.state, func(st domain.State) bool { return st.Window != nil && st.Window.ID != 9 })
				if st.Window.ID != 1 {
					t.Fatalf("focus %+v, want the fullscreen window", st.Window)
				}
				for _, s := range scenes {
					for _, w := range s.Windows {
						if s.Output == "DP-1" && w.ID == 1 && !w.Fullscreen {
							t.Fatalf("window 1 left fullscreen: %+v", w)
						}
					}
				}
				// A dialog of the window on DP-1 opens on DP-1 while DP-2 has the focus.
				r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
				r.client <- ports.WindowMapped{ID: 10, Floating: true, Width: 10, Height: 10, Parent: 1}
				for {
					seen := shown(receive(t, r.scenes))
					if slices.Contains(seen["DP-2"], 10) {
						t.Fatalf("dialog on the focused output: %v", seen)
					}
					if slices.Contains(seen["DP-1"], 10) {
						break
					}
				}

			})
		})
	}
}

// A focused native dialog: focus-column first leaves the dialog for the
// tiles below, it does not hop to the neighbor monitor.
func TestDialogFocusStaysOnMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl) // DP-1
		r.mapWindow(t, 1)
		r.client <- ports.WindowMapped{ID: 3, Floating: true, Width: 10, Height: 10}
		receive(t, r.scenes)
		r.key(t, "Right", domain.ModAlt)
		st := stateAfter(t, r.state, func(st domain.State) bool { return st.Window == nil || st.Window.ID != 3 })
		if st.Output != "DP-1" || st.Window == nil || st.Window.ID != 1 {
			t.Fatalf("output %s window %+v", st.Output, st.Window)
		}

	})
}

// A click on a tile behind the shown stash hides the stash and focuses
// the tile.
func TestStashHidesOnBackgroundClick(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		// Gap 10 at 80%: no peeks, the margins show the tile behind.
		stashHidesOnBackgroundClick(t, startLanding(t, animated, func(c *domain.Config) { c.Stash.Gap = 10 }, left))
	})
}

func stashHidesOnBackgroundClick(t *testing.T, r *landRig) {
	r.mapLanded(t, 1)
	r.mapLanded(t, 2)
	r.keyLanded(t, "s", domain.ModAlt|domain.ModShift) // 2 stashed and focused, over tile 1
	r.input <- ports.PointerMotion{X: 5, Y: 50}
	r.input <- ports.PointerButton{Button: 0x110, Pressed: true}
	st := stateAfter(t, r.state, func(st domain.State) bool { return st.Window != nil && st.Window.ID == 1 })
	for _, w := range st.Windows {
		if w.ID == 2 && !w.Hidden {
			t.Fatalf("stash still shown: %+v", w)
		}
	}
}

// A peek narrower than its border is still clickable.
func TestStashThinPeekClick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 200 wide, 80%: a 20px margin, 18px of gap, 2px of the peek.
		r := startMulti(t, func(c *domain.Config) { c.Stash.Gap, c.Border.Width = 9, 4 }, left)
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.key(t, "s", domain.ModAlt|domain.ModShift) // 2 stashed
		r.key(t, "s", domain.ModAlt)
		r.key(t, "Left", domain.ModAlt)
		r.key(t, "s", domain.ModAlt|domain.ModShift) // stash 2 1, 2 peeks 2px from the left
		synctest.Wait()
		// Visibility changes now re-hit the stationary cursor too. Discard
		// those earlier focus changes before checking this motion.
		for len(r.commands) > 0 {
			<-r.commands
		}
		r.input <- ports.PointerMotion{X: 1, Y: 50}
		for {
			if v, ok := (<-r.commands).(ports.PointerFocus); ok {
				if v.ID != 2 {
					t.Fatalf("pointer focus %+v, want the peek", v)
				}
				break
			}
		}

	})
}

func TestNamedWorkspaceWithoutHomeFollowsFocus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left, right)
		// Called from DP-2, web comes to DP-2.
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.key(t, "w", domain.ModAlt)
		if got := shown(r.mapWindow(t, 1)); len(got["DP-1"]) != 0 || len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}
		if got := shown(r.key(t, "w", domain.ModAlt)); len(got["DP-2"]) != 0 {
			t.Fatal(got)
		}
		// Called from DP-1, it moves there with its window.
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		if got := shown(r.key(t, "w", domain.ModAlt)); len(got["DP-1"]) != 1 || got["DP-1"][0] != 1 || len(got["DP-2"]) != 0 {
			t.Fatal(got)
		}

	})
}

func TestNamedWorkspaceWithHomeFocusesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web", Monitor: "DP-1"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left, right)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.key(t, "w", domain.ModAlt)
		// The focus went to DP-1: the window opens there.
		if got := shown(r.mapWindow(t, 1)); len(got["DP-1"]) != 1 || len(got["DP-2"]) != 0 {
			t.Fatal(got)
		}

	})
}

func TestNamedGuestFollowsFocusAndReturnsHome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web", Monitor: "DP-3"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left, right)
		// DP-3 is not plugged: web follows the focus to DP-2.
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.key(t, "w", domain.ModAlt)
		if got := shown(r.mapWindow(t, 1)); len(got["DP-2"]) != 1 {
			t.Fatal(got)
		}
		r.key(t, "w", domain.ModAlt)
		// DP-3 arrives: web, not on screen, goes home with no bind.
		r.plug(t, third)
		st := receive(t, r.state)
		for len(st.Outputs) < 3 {
			st = receive(t, r.state)
		}
		if len(st.Windows) != 1 || st.Windows[0].Output != "DP-3" {
			t.Fatalf("%+v", st.Windows)
		}

	})
}

func TestNamedGuestOnScreenGoesHomeOnBind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web", Monitor: "DP-3"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left, right)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.key(t, "w", domain.ModAlt)
		r.mapWindow(t, 1)
		// DP-3 arrives while web is on screen on DP-2: the bind takes it home.
		r.plug(t, third)
		if got := shown(r.key(t, "w", domain.ModAlt)); len(got["DP-3"]) != 1 || len(got["DP-2"]) != 0 {
			t.Fatal(got)
		}

	})
}

func TestNamedOnScreenAtHomeStaysOnBindFromElsewhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "web", Monitor: "DP-1"}}
			c.Binds["Alt+w"] = "workspace web"
		}, left, right)
		r.key(t, "w", domain.ModAlt)
		r.mapWindow(t, 1)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		// Reaching web from DP-2 focuses it; it does not hide it.
		if got := shown(r.key(t, "w", domain.ModAlt)); len(got["DP-1"]) != 1 {
			t.Fatal(got)
		}
		if got := shown(r.key(t, "w", domain.ModAlt)); len(got["DP-1"]) != 0 {
			t.Fatal(got)
		}

	})
}

// From a fullscreen window, focus-column-left/right leaves fullscreen for
// the column on that side; at the workspace edge it goes to the neighbor
// monitor and the window stays fullscreen.
func TestFocusColumnLeavesFullscreenBeforeMonitor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) { c.Layout.Overflow = "fixed" }, left, right)
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.key(t, "f", domain.ModAlt|domain.ModShift)
		// Right edge: DP-2 has no neighbor there, the game stays fullscreen.
		if got, focused := windowsOf(r.key(t, "Right", domain.ModAlt), "DP-2"); !reflect.DeepEqual(got, []domain.WindowID{2}) || focused != 2 {
			t.Fatal("edge:", got, focused)
		}
		// Left: window 1 is there, fullscreen ends.
		if got, focused := windowsOf(r.key(t, "Left", domain.ModAlt), "DP-2"); !reflect.DeepEqual(got, []domain.WindowID{1, 2}) || focused != 1 {
			t.Fatal("left:", got, focused)
		}
		// Fullscreen on window 1, the left edge: DP-1 gets the focus and
		// window 1 stays fullscreen on DP-2.
		r.key(t, "f", domain.ModAlt|domain.ModShift)
		set := r.key(t, "Left", domain.ModAlt)
		if got, _ := windowsOf(set, "DP-2"); !reflect.DeepEqual(got, []domain.WindowID{1}) {
			t.Fatal("monitor edge:", got)
		}
		if got, _ := windowsOf(r.mapWindow(t, 3), "DP-1"); !reflect.DeepEqual(got, []domain.WindowID{3}) {
			t.Fatal("focus not on DP-1:", got)
		}

	})
}

// focusedOutput drains the commands and returns the focused connector,
// current when no SetOutputs was sent (it is sent only on a change).
func focusedOutput(r *multiRig, current string) string {
	for len(r.commands) > 0 {
		if v, ok := (<-r.commands).(ports.SetOutputs); ok {
			current = v.Focused
		}
	}
	return current
}

// The column edge crosses to the screen on that side of the geometry, not to
// the next one in configuration order.
func TestFocusColumnEdgeFollowsGeometryNotConfigOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{
				{Name: "DP-1", Pos: &image.Point{X: 500, Y: 0}},
				{Name: "DP-2", Pos: &image.Point{X: 0, Y: 0}},
			}
		}, left, right)
		// DP-1 (x 500..700) is focused first; DP-2 (x 0..400) lies to its left.
		current := focusedOutput(r, lastOutputs(t, r.commands).Focused)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl)
		if current = focusedOutput(r, current); current != "DP-2" {
			t.Fatalf("focus-monitor-left: %s, want DP-2", current)
		}
		r.mapWindow(t, 1)
		r.key(t, "Right", domain.ModAlt)
		if got := focusedOutput(r, current); got != "DP-1" {
			t.Fatalf("focus-column-right at the right edge: %s, want DP-1", got)
		}
		r.key(t, "Left", domain.ModAlt)
		if got := focusedOutput(r, "DP-1"); got != "DP-2" {
			t.Fatalf("focus-column-left at the left edge: %s, want DP-2", got)
		}

	})
}

// With the outputs stacked, a column edge has no neighbor on its side.
func TestFocusColumnEdgeStaysOnStackedOutputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{
				{Name: "DP-1"},
				{Name: "DP-2", Anchor: domain.OutputAnchor{Relation: domain.RelationBelow, To: "DP-1"}},
			}
		}, left, right)
		r.mapWindow(t, 1)
		current := focusedOutput(r, lastOutputs(t, r.commands).Focused)
		for _, k := range []string{"Left", "Right", "Left"} {
			r.key(t, k, domain.ModAlt)
			if got := focusedOutput(r, current); got != current {
				t.Fatalf("focus-column %s moved focus from %s to %s", k, current, got)
			}
		}

	})
}

// A screen turned off by power management is still a neighbor.
func TestPoweredOffScreenStaysNeighbor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		// DP-1 is focused, DP-2 follows it on the right.
		current := focusedOutput(r, lastOutputs(t, r.commands).Focused)
		r.client <- ports.OutputPower{Output: "DP-2", On: false}
		_ = receive(t, r.scenes)
		if current != "DP-1" {
			t.Fatalf("focused %s, want DP-1", current)
		}
		if out := lastOutputs(t, r.commands); !slices.Equal(out.Off, []string{"DP-2"}) {
			t.Fatalf("off %v, want [DP-2]", out.Off)
		}
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		if got := focusedOutput(r, current); got != "DP-2" {
			t.Fatalf("focus-monitor-right: %s, want the powered-off DP-2", got)
		}

	})
}

func TestRotatedOutputLayout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: left.Name, Transform: 1}}
		}, left, right)
		out := lastOutputs(t, r.commands)
		if len(out.Outputs) != 2 {
			t.Fatalf("%+v", out.Outputs)
		}
		if o := out.Outputs[0]; o.Info.Name != "DP-1" || o.Width != 100 || o.Height != 200 || o.Transform != 1 {
			t.Fatalf("DP-1: %+v", o)
		}
		if o := out.Outputs[1]; o.Info.Name != "DP-2" || o.X != 100 || o.Width != 400 || o.Height != 200 || o.Transform != 0 {
			t.Fatalf("DP-2: %+v", o)
		}
		r.mapWindow(t, 1)
		set := r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		if len(set) != 2 || set[0].Output != "DP-1" || set[1].Output != "DP-2" {
			t.Fatalf("scenes: %+v", set)
		}
		for _, s := range set {
			switch s.Output {
			case "DP-1":
				if s.OutputWidth != 100 || s.OutputHeight != 200 || s.Transform != 1 {
					t.Fatalf("DP-1 scene: %dx%d t=%d", s.OutputWidth, s.OutputHeight, s.Transform)
				}
			case "DP-2":
				if s.OutputWidth != 400 || s.OutputHeight != 200 || s.Transform != 0 {
					t.Fatalf("DP-2 scene: %dx%d t=%d", s.OutputWidth, s.OutputHeight, s.Transform)
				}
			}
		}

	})
}

func TestRotatedOutputNeighbor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{
				{Name: "DP-1", Transform: 1},
				{Name: "DP-2", Anchor: domain.OutputAnchor{Relation: domain.RelationBelow, To: "DP-1"}},
			}
		}, left, right)
		out := lastOutputs(t, r.commands)
		if o := out.Outputs[1]; o.Info.Name != "DP-2" || o.Y != 200 {
			t.Fatalf("DP-2: %+v", o)
		}
		r.mapWindow(t, 1)
		r.key(t, "Down", domain.ModAlt|domain.ModCtrl)
		if got := lastOutputs(t, r.commands).Focused; got != "DP-2" {
			t.Fatalf("focus-monitor-down: %s", got)
		}

	})
}

func TestTransformReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, func(c *domain.Config) {
			c.Binds["Alt+equal"] = "scale-up"
			c.Outputs = []domain.OutputConfig{{Name: "DP-1"}, {Name: "DP-2"}}
		}, left, right)
		// Scale DP-2 (focus follows the key to it) with the bind first.
		r.key(t, "Right", domain.ModAlt|domain.ModCtrl)
		set := r.key(t, "equal", domain.ModAlt)
		scale := set[1].Scale
		if scale == 1 {
			t.Fatal("scale-up did not change the scale")
		}
		if out := lastOutputs(t, r.commands); out.Outputs[0].Width != 200 || out.Outputs[1].X != 200 {
			t.Fatalf("%+v", out.Outputs)
		}

		r.cfg.Outputs[0].Transform = 1
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		set = receive(t, r.scenes)
		out := lastOutputs(t, r.commands)
		if o := out.Outputs[0]; o.Width != 100 || o.Height != 200 || o.Transform != 1 {
			t.Fatalf("DP-1: %+v", o)
		}
		if o := out.Outputs[1]; o.X != 100 {
			t.Fatalf("DP-2 not re-placed: %+v", o)
		}
		if set[1].Scale != scale || out.Outputs[1].Scale != scale {
			t.Fatalf("scale %v changed to %v by a transform reload", scale, set[1].Scale)
		}

		// A transform change on the scaled output itself keeps its live scale.
		r.cfg.Outputs[1].Transform = 1
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		set = receive(t, r.scenes)
		if set[1].Scale != scale || set[1].Transform != 1 {
			t.Fatalf("scale %v transform %d", set[1].Scale, set[1].Transform)
		}
		// Back to normal.
		r.cfg.Outputs[0].Transform = 0
		r.reload <- domain.ConfigChanged{Config: r.cfg}
		_ = receive(t, r.scenes)
		if o := lastOutputs(t, r.commands).Outputs[0]; o.Width != 200 || o.Transform != 0 {
			t.Fatalf("DP-1: %+v", o)
		}

	})
}

// A reload that shrinks the layout under a still pointer brings it back onto
// an output.
func TestTransformReloadClampsPointer(t *testing.T) {
	both(t, func(t *testing.T, animated bool) {
		transformReloadClampsPointer(t, startLanding(t, animated, func(c *domain.Config) {
			c.Outputs = []domain.OutputConfig{{Name: "DP-1"}, {Name: "DP-2"}}
		}, left, right))
	})
}

func transformReloadClampsPointer(t *testing.T, r *landRig) {
	r.mapLanded(t, 1)
	r.keyLanded(t, "Right", domain.ModAlt|domain.ModCtrl)
	r.mapLanded(t, 2)
	// DP-2 spans x 200..600: (550, 50) is (350, 50) on window 2.
	for len(r.commands) > 0 {
		<-r.commands
	}
	r.input <- ports.PointerMotion{X: 550, Y: 50}
	if v := command(t, r.commands); v != (ports.PointerFocus{ID: 2, X: 350, Y: 50}) {
		t.Fatal(v)
	}
	// Rotating DP-1 moves DP-2 to x 100..500: 550 is off every output.
	r.cfg.Outputs[0].Transform = 1
	r.reload <- domain.ConfigChanged{Config: r.cfg}
	receive(t, r.scenes)
	for len(r.commands) > 0 {
		<-r.commands
	}
	// A rehit (here from a swipe end) points at what lies under the pointer:
	// clamped onto DP-1's right edge, window 1, not nothing.
	r.input <- ports.SwipeEnd{}
	for {
		if v, ok := command(t, r.commands).(ports.PointerFocus); ok {
			if v.ID != 1 {
				t.Fatalf("pointer after reload: %+v", v)
			}
			break
		}
	}
}

// The state marks the fullscreen window of a workspace, and only it.
func TestStateReportsFullscreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMulti(t, nil, left, right)
		r.key(t, "Left", domain.ModAlt|domain.ModCtrl) // DP-1
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.key(t, "f", domain.ModAlt|domain.ModShift) // 2 fullscreen
		st := stateAfter(t, r.state, func(st domain.State) bool {
			for _, w := range st.Windows {
				if w.Fullscreen {
					return true
				}
			}
			return false
		})
		for _, w := range st.Windows {
			if w.Fullscreen != (w.ID == 2) {
				t.Fatalf("window %d fullscreen = %v", w.ID, w.Fullscreen)
			}
		}
		if st.Window.ID != 2 || !st.Window.Fullscreen {
			t.Fatalf("focused window: %+v", st.Window)
		}

	})
}
