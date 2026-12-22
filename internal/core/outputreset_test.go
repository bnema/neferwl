package core_test

import (
	"context"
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

const (
	codeR     = 19
	codeC     = 46
	codeQ     = 16
	codeS     = 31
	codeM     = 50
	codeSuper = 125
)

// resetRig is a core with two physical outputs (A, B), a virtual one (V) and
// a window, behind a mocked session gate.
type resetRig struct {
	epoch    atomic.Value
	input    chan ports.InputEvent
	client   chan ports.ClientEvent
	output   chan ports.OutputEvent
	control  chan ports.ControlRequest
	commands chan ports.ClientCommand
	scenes   chan []domain.Scene
	spawn    chan domain.SpawnRequest
	last     map[string]domain.Scene
}

func newResetRig(t *testing.T) *resetRig {
	t.Helper()
	return newResetRigWith(t, core.Options{})
}

// newResetRigWith is newResetRig with base options (the gate is always set).
func newResetRigWith(t *testing.T, opts core.Options) *resetRig {
	t.Helper()
	r := &resetRig{
		input: make(chan ports.InputEvent), client: make(chan ports.ClientEvent),
		output: make(chan ports.OutputEvent), control: make(chan ports.ControlRequest),
		commands: make(chan ports.ClientCommand, 512), scenes: make(chan []domain.Scene, 1),
		spawn: make(chan domain.SpawnRequest, 8),
	}
	r.epoch.Store(domain.SecurityState{})
	gate := portsmocks.NewMockSessionSecurity(t)
	gate.EXPECT().Snapshot().RunAndReturn(r.state)
	opts.Security = gate
	cfg := scrollDefaults()
	cfg.Terminal.AutoOpen = "off"
	cfg.Binds = map[string]string{
		"Super+r": "reset-outputs",
		"Super+c": "reset-outputs; spawn x",
		"Super+q": "quit",
		"Super+s": "spawn x",
		"Super+m": "mode other",
	}
	cfg.Modes = map[string]map[string]string{"other": {"Super+r": "reset-outputs"}}
	c, err := core.New(cfg, core.Channels{Input: r.input, Client: r.client, Output: r.output, Control: r.control, Commands: r.commands, Scenes: r.scenes, Spawn: r.spawn}, testOptions(t, opts))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	r.add("A", false)
	r.add("B", false)
	r.add("V", true)
	send(r.client, ports.ClientEvent(ports.WindowMapped{ID: 1}))
	r.sync()
	r.sent()
	return r
}

func (r *resetRig) state() domain.SecurityState { return r.epoch.Load().(domain.SecurityState) }

func (r *resetRig) add(name string, virtual bool) {
	send(r.output, ports.OutputEvent(ports.OutputAdded{Info: domain.OutputInfo{Name: name, Virtual: virtual, Width: 100, Height: 80}}))
}

// sync waits for core and keeps the latest scene set.
func (r *resetRig) sync() {
	synctest.Wait()
	select {
	case set := <-r.scenes:
		r.last = map[string]domain.Scene{}
		for _, s := range set {
			r.last[s.Output] = s
		}
	default:
	}
}

// sent waits for core and drains the commands sent so far.
func (r *resetRig) sent() []ports.ClientCommand {
	synctest.Wait()
	return drainCommands(r.commands)
}

// off lists the outputs whose latest scene is off.
func (r *resetRig) off(t *testing.T) []string {
	t.Helper()
	r.sync()
	var off []string
	for name, s := range r.last {
		if s.Off {
			off = append(off, name)
		}
	}
	slices.Sort(off)
	return off
}

func (r *resetRig) wantOff(t *testing.T, names ...string) {
	t.Helper()
	if got := r.off(t); !slices.Equal(got, names) {
		t.Fatalf("off outputs = %v, want %v", got, names)
	}
}

// key sends one physical key event of the current epoch.
func (r *resetRig) key(sym string, code uint32, mods domain.Mods, pressed bool) {
	r.keyState(sym, code, mods, pressed, domain.ModState{})
}

// keyState is key with the keymap's modifier state.
func (r *resetRig) keyState(sym string, code uint32, mods domain.Mods, pressed bool, state domain.ModState) {
	send(r.input, ports.InputEvent(ports.SecurityInput{State: r.state(), Event: ports.KeyEvent{Keysym: sym, Keycode: code, Mods: mods, Pressed: pressed, State: state}}))
}

func (r *resetRig) tap(sym string, code uint32) {
	r.key(sym, code, domain.ModSuper, true)
	r.key(sym, code, domain.ModSuper, false)
}

// lock locks the session, with a lock surface on A when surface is set.
func (r *resetRig) lock(surface bool) {
	state := domain.SecurityState{Generation: r.state().Generation + 1, Protected: true}
	r.epoch.Store(state)
	var surfaces []domain.LockSurfacePlacement
	if surface {
		surfaces = []domain.LockSurfacePlacement{{ID: 10, Output: "A", Width: 100, Height: 80}}
	}
	send(r.client, ports.ClientEvent(ports.SessionLockChanged{State: state, Surfaces: surfaces}))
	r.sync()
}

func (r *resetRig) unlock() {
	state := domain.SecurityState{Generation: r.state().Generation + 1}
	r.epoch.Store(state)
	send(r.client, ports.ClientEvent(ports.SessionLockChanged{State: state}))
	r.sync()
}

// powerSent is the Off list of each SetOutputs among cmds.
func powerSent(cmds []ports.ClientCommand) [][]string {
	var off [][]string
	for _, c := range cmds {
		if v, ok := c.(ports.SetOutputs); ok {
			off = append(off, v.Off)
		}
	}
	return off
}

// The cycle turns the physical outputs off for a second, leaves the virtual
// one alone, is not extended by a second press, and tells clients nothing.
func TestResetOutputsCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.tap("r", codeR)
		r.wantOff(t, "A", "B")
		time.Sleep(600 * time.Millisecond)
		r.tap("r", codeR)
		r.wantOff(t, "A", "B")
		time.Sleep(399 * time.Millisecond)
		r.wantOff(t, "A", "B")
		time.Sleep(time.Millisecond)
		r.wantOff(t)
		for _, c := range r.sent() {
			switch v := c.(type) {
			case ports.SetOutputs:
				if len(v.Off) != 0 {
					t.Fatalf("clients told of the off phase: %v", v.Off)
				}
			case ports.ConfigureWindow:
				t.Fatalf("window configured by the cycle: %+v", v)
			}
		}
		// The next press starts a new cycle.
		r.tap("r", codeR)
		r.wantOff(t, "A", "B")
		time.Sleep(time.Second)
		r.wantOff(t)
	})
}

// Outputs a client turned off end on, and clients learn it; a virtual output
// keeps its power state.
func TestResetOutputsWakesClientOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		send(r.client, ports.ClientEvent(ports.OutputPower{Output: "A"}))
		send(r.client, ports.ClientEvent(ports.OutputPower{Output: "V"}))
		r.wantOff(t, "A", "V")
		r.sent()
		r.tap("r", codeR)
		r.wantOff(t, "A", "B", "V")
		if got := powerSent(r.sent()); len(got) != 1 || !slices.Equal(got[0], []string{"V"}) {
			t.Fatalf("power sent = %v", got)
		}
		time.Sleep(time.Second)
		r.wantOff(t, "V")
	})
}

// Outputs unplugged, replugged or added during the cycle are not left off.
func TestResetOutputsHotplug(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.tap("r", codeR)
		send(r.output, ports.OutputEvent(ports.OutputRemoved{Name: "A"}))
		send(r.output, ports.OutputEvent(ports.OutputRemoved{Name: "B"}))
		r.add("A", false)
		r.add("C", false)
		r.wantOff(t, "A", "C")
		time.Sleep(time.Second)
		r.wantOff(t)
		r.add("B", false)
		r.wantOff(t)
	})
}

// A display a client turned off that then dropped off the bus reconnects on,
// also when the reset comes over control, which is not input.
func TestResetOutputsForgetsOffGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		send(r.client, ports.ClientEvent(ports.OutputPower{Output: "B"}))
		send(r.output, ports.OutputEvent(ports.OutputRemoved{Name: "B"}))
		reply := make(chan ports.ControlReply, 1)
		send(r.control, ports.ControlRequest(ports.ControlDo{Action: "reset-outputs", Caps: domain.CapAct | domain.CapAdmin, Reply: reply}))
		if got := receive(t, reply); got.Err != "" {
			t.Fatalf("do: %q", got.Err)
		}
		time.Sleep(time.Second)
		r.add("B", false)
		r.wantOff(t)
	})
}

// Over control, act alone does not cycle the displays.
func TestResetOutputsControlNeedsAdmin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		reply := make(chan ports.ControlReply, 1)
		send(r.control, ports.ControlRequest(ports.ControlDo{Action: "reset-outputs", Caps: domain.CapAct, Reply: reply}))
		if got := receive(t, reply); got.Err != ports.ControlErrForbidden {
			t.Fatalf("do with act: %q", got.Err)
		}
		r.wantOff(t)
	})
}

// On a locked session the bind also wakes outputs a client turned off, and
// only protected scenes are published.
func TestResetOutputsLockedWakesClientOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.lock(true)
		send(r.client, ports.ClientEvent(ports.OutputPower{Output: "A"}))
		send(r.client, ports.ClientEvent(ports.OutputPower{Output: "B"}))
		r.wantOff(t, "A", "B")
		r.sent()
		r.tap("r", codeR)
		if got := powerSent(r.sent()); len(got) != 1 || len(got[0]) != 0 {
			t.Fatalf("power sent = %v", got)
		}
		r.wantOff(t, "A", "B")
		time.Sleep(time.Second)
		r.wantOff(t)
		for _, s := range r.last {
			assertProtected(t, s)
		}
	})
}

// A lock or an unlock during the cycle does not cancel the return to on, and
// protected scenes stay black throughout.
func TestResetOutputsAcrossLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.tap("r", codeR)
		r.lock(true)
		r.wantOff(t, "A", "B")
		for _, s := range r.last {
			assertProtected(t, s)
		}
		time.Sleep(time.Second)
		r.wantOff(t)
		for _, s := range r.last {
			assertProtected(t, s)
		}
		r.tap("r", codeR)
		r.wantOff(t, "A", "B")
		r.unlock()
		r.wantOff(t, "A", "B")
		time.Sleep(time.Second)
		r.wantOff(t)
	})
}

// On a locked session the bind runs and the locker sees neither its press nor
// its release; every other key reaches the locker whole.
func TestResetOutputsLocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.lock(true)
		r.sent()
		down := domain.ModState{Depressed: 1 << 6}
		r.keyState("Super_L", codeSuper, domain.ModSuper, true, down)
		r.keyState("r", codeR, domain.ModSuper, true, down)
		r.keyState("r", codeR, domain.ModSuper, false, down)
		r.wantOff(t, "A", "B")
		r.key("Super_L", codeSuper, 0, false)
		cmds := r.sent()
		keys := forwarded(cmds)
		if len(keys) != 2 || keys[0].Keycode != codeSuper || !keys[0].Pressed || keys[0].State != down ||
			keys[1].Keycode != codeSuper || keys[1].Pressed || keys[1].State != (domain.ModState{}) {
			t.Fatalf("locker got %+v", keys)
		}
		for _, c := range cmds {
			if v, ok := c.(ports.SetModifiers); ok {
				t.Fatalf("modifiers set apart from a key: %+v", v)
			}
		}
		time.Sleep(time.Second)
		r.wantOff(t)
		// A key the locker already holds keeps its release, whatever the
		// modifiers are by then.
		r.key("r", codeR, 0, true)
		r.key("r", codeR, domain.ModSuper, true)
		r.key("r", codeR, domain.ModSuper, false)
		keys = forwarded(r.sent())
		if len(keys) != 3 || keys[2].Pressed {
			t.Fatalf("locker got %+v", keys)
		}
		r.wantOff(t)
	})
}

// With no lock surface (the locker died) the bind still runs.
func TestResetOutputsLockedWithoutSurface(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.lock(false)
		r.sent()
		r.tap("r", codeR)
		r.wantOff(t, "A", "B")
		if keys := forwarded(r.sent()); len(keys) != 0 {
			t.Fatalf("forwarded %+v", keys)
		}
		time.Sleep(time.Second)
		r.wantOff(t)
	})
}

// A locked session runs no chain holding reset-outputs, no other bind, and
// nothing from injected or control input. Virtual keyboards never reach core's
// binds; wayland refuses them (TestProtectedVirtualKeyboard).
func TestResetOutputsLockedRunsNothingElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.lock(true)
		r.sent()
		for _, k := range []struct {
			sym  string
			code uint32
		}{{"c", codeC}, {"q", codeQ}, {"s", codeS}, {"m", codeM}} {
			r.tap(k.sym, k.code)
			keys := forwarded(r.sent())
			if len(keys) != 2 || keys[0].Keycode != k.code || !keys[0].Pressed || keys[1].Pressed {
				t.Fatalf("%s: locker got %+v", k.sym, keys)
			}
		}
		reply := make(chan ports.ControlReply, 1)
		key := ports.SecurityInput{State: r.state(), Event: ports.KeyEvent{Keysym: "r", Keycode: codeR, Mods: domain.ModSuper, Pressed: true}}
		send(r.control, ports.ControlRequest(ports.ControlInject{Events: []ports.InputEvent{key}, Caps: domain.CapsAll, Reply: reply}))
		if got := receive(t, reply); got.Err != ports.ControlErrLocked {
			t.Fatalf("inject: %q", got.Err)
		}
		send(r.control, ports.ControlRequest(ports.ControlDo{Action: "reset-outputs", Caps: domain.CapsAll, Reply: reply}))
		if got := receive(t, reply); got.Err != ports.ControlErrLocked {
			t.Fatalf("do: %q", got.Err)
		}
		r.wantOff(t)
		select {
		case req := <-r.spawn:
			t.Fatalf("spawned %+v", req)
		default:
		}
	})
}

// A client turning an output off during the cycle has the last word.
func TestResetOutputsClientOffMidCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.tap("r", codeR)
		send(r.client, ports.ClientEvent(ports.OutputPower{Output: "A"}))
		r.wantOff(t, "A", "B")
		time.Sleep(time.Second)
		r.wantOff(t, "A")
	})
}

// The cycle outlives the outputs: with all of them unplugged, one that comes
// back stays off until the cycle ends, then turns on.
func TestResetOutputsAllRemovedMidCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.tap("r", codeR)
		for _, name := range []string{"V", "B", "A"} {
			send(r.output, ports.OutputEvent(ports.OutputRemoved{Name: name}))
		}
		r.add("A", false)
		r.wantOff(t, "A")
		time.Sleep(time.Second)
		r.wantOff(t)
	})
}

// The bound key held over a lock or an unlock leaves no press or release on
// either side.
func TestResetOutputsKeyHeldAcrossLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.key("r", codeR, domain.ModSuper, true)
		r.lock(true)
		r.key("r", codeR, domain.ModSuper, false)
		if keys := forwarded(r.sent()); len(keys) != 0 {
			t.Fatalf("across lock: forwarded %+v", keys)
		}
		time.Sleep(time.Second)
		r.key("r", codeR, domain.ModSuper, true)
		r.wantOff(t, "A", "B")
		r.unlock()
		r.key("r", codeR, domain.ModSuper, false)
		if keys := forwarded(r.sent()); len(keys) != 0 {
			t.Fatalf("across unlock: forwarded %+v", keys)
		}
	})
}

// The locker sees the modifiers go up although Super is released before the
// swallowed key.
func TestResetOutputsLockedModifiers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResetRig(t)
		r.lock(true)
		r.sent()
		down := domain.ModState{Depressed: 1 << 6}
		r.keyState("Super_L", codeSuper, domain.ModSuper, true, down)
		r.keyState("r", codeR, domain.ModSuper, true, down)
		r.key("Super_L", codeSuper, 0, false)
		r.key("r", codeR, 0, false)
		cmds := r.sent()
		keys := forwarded(cmds)
		if len(keys) != 2 || keys[0].Keycode != codeSuper || !keys[0].Pressed || keys[0].State != down ||
			keys[1].Keycode != codeSuper || keys[1].Pressed || keys[1].State != (domain.ModState{}) {
			t.Fatalf("locker got %+v", keys)
		}
		for _, c := range cmds {
			if v, ok := c.(ports.SetModifiers); ok {
				t.Fatalf("modifiers set apart from a key: %+v", v)
			}
		}
		r.wantOff(t, "A", "B")
	})
}

// Core stops the cycle's timer when it shuts down mid-cycle.
func TestResetOutputsShutdownMidCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timer := portsmocks.NewMockTimer(t)
		timer.EXPECT().C().Return(make(chan time.Time))
		timer.EXPECT().Stop().Return(true).Once()
		clock := portsmocks.NewMockClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now)
		clock.EXPECT().NewTimer(time.Second).Return(timer).Once()
		// The rig's cleanup cancels Run and waits for it, before the mocks
		// check that Stop was called.
		r := newResetRigWith(t, core.Options{Clock: clock})
		r.tap("r", codeR)
		r.wantOff(t, "A", "B")
	})
}
