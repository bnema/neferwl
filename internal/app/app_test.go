package app

import (
	"context"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/config"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/outputkit/cursors"
	"github.com/bnema/neferwl/internal/adapters/xkb"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

//testpolicy:realtime headless renderer publishes screenshots and watches a real config file
func TestHeadlessConfigReload(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte("background = #000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	shots := t.TempDir()
	scenes := make(chan []domain.Scene, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Backend: "headless", NoXwayland: true, Config: cfg, ConfigPath: path, PlanOverrides: noTerminal(), testScenes: scenes})
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Run did not stop")
		}
	}()
	awaitControlScene(t, scenes, done, 0)
	client := dialTestControl(t, os.Getenv("XDG_RUNTIME_DIR"))
	if err := client.call(map[string]any{"op": "shot", "every_frame": true, "dir": shots}); err != nil {
		t.Fatal(err)
	}
	latest := filepath.Join(shots, "latest.png")
	waitColor := func(want color.RGBA, budget time.Duration) bool {
		waitFile := fileChangesWithin(t, shots, budget)
		for {
			f, err := os.Open(latest)
			if err == nil {
				img, decodeErr := png.Decode(f)
				_ = f.Close()
				if decodeErr == nil {
					r, g, b, _ := img.At(1900, 10).RGBA()
					if uint8(r>>8) == want.R && uint8(g>>8) == want.G && uint8(b>>8) == want.B {
						return true
					}
				}
			}
			select {
			case err := <-done:
				if err != nil && strings.Contains(strings.ToLower(err.Error()), "vulkan") {
					t.Skipf("Vulkan unavailable: %v", err)
				}
				t.Fatalf("app exited early: %v", err)
			default:
			}
			if !waitFile() {
				return false
			}
		}
	}
	if !waitColor(color.RGBA{A: 255}, 10*time.Second) {
		t.Fatal("first black frame missing")
	}
	if err := os.WriteFile(path, []byte("background = #ff0000\nkeyboard.layout = fr\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !waitColor(color.RGBA{R: 255, A: 255}, 10*time.Second) {
		t.Fatal("red frame missing after reload")
	}
}

//testpolicy:realtime starts real headless renderer and Wayland socket workers
func TestQuitJoinsWorkers(t *testing.T) {
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), Options{Backend: "headless", NoXwayland: true, Config: config.Defaults(), PlanOverrides: noTerminal()}, func(input chan<- ports.InputEvent) {
			input <- ports.SecurityInput{State: domain.SecurityState{}, Event: ports.KeyEvent{Keysym: "BackSpace", Mods: domain.ModCtrl | domain.ModAlt, Pressed: true}}
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quit did not join workers")
	}
}

// Animations off: the lone window is at its final rect in the first scene.
func TestHeadlessSpawnClose(t *testing.T) { headlessSpawnClose(t, false) }

// Animations on: the window appears (faded, 90 %), then settles at 1920.
func TestHeadlessSpawnCloseAnimated(t *testing.T) { headlessSpawnClose(t, true) }

//testpolicy:realtime real Wayland client process and headless renderer
func headlessSpawnClose(t *testing.T, animated bool) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Defaults()
	cfg.Terminal.Command = []string{os.Args[0], spawnClientArg}
	cfg.Animations.On = animated
	scenes := make(chan []domain.Scene, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inputReady := make(chan chan<- ports.InputEvent, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, Options{Backend: "headless", NoXwayland: true, PlanOverrides: noTerminal(), Config: cfg, testScenes: scenes}, func(input chan<- ports.InputEvent) { inputReady <- input })
	}()
	var input chan<- ports.InputEvent
	select {
	case input = <-inputReady:
	case <-time.After(3 * time.Second):
		t.Fatal("app did not start")
	}
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Run did not stop")
		}
	}()
	input <- ports.SecurityInput{State: domain.SecurityState{}, Event: ports.KeyEvent{Keysym: "Return", Mods: domain.ModSuper, Pressed: true}}
	waitScene := func(count int, timeout time.Duration) {
		t.Helper()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case set := <-scenes:
				s := set[0]
				if len(s.Windows) == count {
					if count == 1 && animated {
						// The entrance runs first: wait for the settled scene.
						if w := s.Windows[0]; s.Animating || w.Fade != 0 || w.Rect.W != 1920 {
							continue
						}
					}
					// A lone column fills the 1920 output (default zero gaps).
					if count == 1 && s.Windows[0].Rect.W != 1920 {
						t.Errorf("width = %d, want 1920", s.Windows[0].Rect.W)
					}
					return
				}
			case <-timer.C:
				t.Fatalf("no scene with %d windows", count)
			case err := <-done:
				t.Fatalf("app exited early: %v", err)
			}
		}
	}
	waitScene(1, 10*time.Second)
	input <- ports.SecurityInput{State: domain.SecurityState{}, Event: ports.KeyEvent{Keysym: "q", Mods: domain.ModSuper, Pressed: true}}
	waitScene(0, 5*time.Second)
}

func TestHeadlessTyping(t *testing.T) {
	if _, err := exec.LookPath("foot"); err != nil {
		t.Skip("foot unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Defaults()
	cfg.Terminal.Command = []string{"foot", "-c", "/dev/null", "sh"}
	reapChildrenOnCleanup(t, os.Getenv("XDG_RUNTIME_DIR"))
	scenes := make(chan []domain.Scene, 4096)
	h := startHeadless(t, Options{Backend: "headless", NoXwayland: true, Config: cfg, Timeout: 30 * time.Second, testScenes: scenes})
	awaitControlScene(t, scenes, h.done, 1)
	client := dialTestControl(t, os.Getenv("XDG_RUNTIME_DIR"))
	shots := t.TempDir()
	if err := client.call(map[string]any{"op": "shot", "every_frame": true, "dir": shots}); err != nil {
		t.Fatal(err)
	}
	// The shell runs what was typed: its output proves the keys reached it.
	// A fixed word: the temporary path may hold characters the shell or the
	// input translator would mangle.
	if err := injectAll(client, `type echo neferwl-ok > "$HOME/typed"`, "key Return"); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, "typed")
	awaitPublished(t, h, home, "typed command output", func() bool {
		data, err := os.ReadFile(marker)
		return err == nil && string(data) == "neferwl-ok\n"
	})
	// The terminal's frames reach the capture: one shows text.
	path := filepath.Join(shots, "latest.png")
	awaitPublished(t, h, shots, "terminal frame with text", func() bool { return typedTextShown(path) })
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("NEFERWL_KEEP_SHOTS") == "1" {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("/tmp/neferwl-typing.png", data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// typedTextShown reports whether the frame at path shows text: the lone column
// fills the output and the text sits in its top-left area.
func typedTextShown(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	img, err := png.Decode(f)
	if err != nil {
		return false
	}
	first := img.At(1500, 600)
	for y := 0; y < 400; y += 2 {
		for x := 0; x < 900; x += 2 {
			if img.At(x, y) != first {
				return true
			}
		}
	}
	return false
}

func TestHeadlessPointerClickFocus(t *testing.T) { headlessPointerClickFocus(t, false) }

// Animations on: the maps' frames and the settled scenes are all tapped; the
// click still lands on window 1 once the second column settled.
func TestHeadlessPointerClickFocusAnimated(t *testing.T) { headlessPointerClickFocus(t, true) }

//testpolicy:realtime real compositor pointer focus publication
func headlessPointerClickFocus(t *testing.T, animated bool) {
	if _, err := exec.LookPath("foot"); err != nil {
		t.Skip("foot unavailable")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Defaults()
	cfg.Terminal.Command = []string{"foot", "-c", "/dev/null", "sh"}
	cfg.Animations.On = animated
	reapChildrenOnCleanup(t, os.Getenv("XDG_RUNTIME_DIR"))
	// The tap drops a scene it has no room for: a collector keeps up with
	// the animation frames.
	scenes := make(chan []domain.Scene, 128)
	var got [][]domain.Scene
	stop := make(chan struct{})
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		for {
			select {
			case set := <-scenes:
				got = append(got, set)
			case <-stop:
				return
			}
		}
	}()
	// Stopped before the scenes are read, or at the latest when the test
	// ends (an early Fatal or Skip).
	var halt sync.Once
	stopCollector := func() { halt.Do(func() { close(stop); <-collected }) }
	t.Cleanup(stopCollector)
	ready := make(chan []domain.Scene, 4096)
	// Keep a dedicated readiness tap; the collector below still owns scenes.
	h := startHeadless(t, Options{Backend: "headless", NoXwayland: true, Config: cfg, Timeout: 30 * time.Second, testScenes: ready})
	done := h.done
	awaitControlScene(t, ready, done, 1)
	client := dialTestControl(t, os.Getenv("XDG_RUNTIME_DIR"))
	if err := client.call(map[string]any{"op": "inject", "kind": "key", "combo": "Super+Return", "until": "window-mapped app_id=foot", "wait": "settled"}); err != nil {
		t.Fatal(err)
	}
	awaitControlScene(t, ready, done, 2)
	// Preserve the two-column state for the existing scene assertions.
	if err := client.call(map[string]any{"op": "inject", "kind": "pointer", "cmd": "move", "args": []string{"600", "300"}, "wait": "settled"}); err != nil {
		t.Fatal(err)
	}
	if err := injectAll(client, "move 600 300", "click"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	found := false
	for !found {
		select {
		case set := <-ready:
			scenes <- set
			for _, scene := range set {
				for _, w := range scene.Windows {
					if len(scene.Windows) == 2 && w.ID == 1 && w.Focused {
						found = true
					}
				}
			}
		case <-deadline:
			t.Fatal("click did not focus first window")
		}
	}
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
	stopCollector()
	for len(scenes) > 0 {
		got = append(got, <-scenes)
	}
	two, focused := false, false
	for _, set := range got {
		s := set[0]
		if len(s.Windows) == 2 {
			two = true
			for _, w := range s.Windows {
				if w.ID == 1 && w.Focused {
					focused = true
				}
			}
		}
	}
	if !two || !focused {
		t.Fatalf("two columns=%v first focused=%v", two, focused)
	}
}

//testpolicy:realtime real control client and headless session shutdown
func TestOpenControlClientShutdown(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	scenes := make(chan []domain.Scene, 128)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Backend: "headless", NoXwayland: true, Config: config.Defaults(), PlanOverrides: noTerminal(), testScenes: scenes})
	}()
	awaitControlScene(t, scenes, done, 0)
	_ = dialTestControl(t, os.Getenv("XDG_RUNTIME_DIR"))
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open control client prevented shutdown")
	}
}

func TestRelayConfigKeyboard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cur := config.Defaults()
	in := make(chan domain.ConfigChanged, 1)
	out := make(chan domain.ConfigChanged, 1)
	keymaps := make(chan *xkb.Keymap, 1)
	commands := make(chan ports.ClientCommand, 1)
	devices := make(chan domain.InputDevicesConfig, 1)
	go relayConfig(ctx, cur, in, out, keymaps, devices, cursors.New(clock.System{}, 0), commands, logging.For(ctx, "config"), nil, fontLoader{log: logging.For(ctx, "config")})

	next := config.Defaults()
	next.Background.Color = "#000000"
	in <- domain.ConfigChanged{Config: next}
	if got := <-out; got.Config.Background.Color != "#000000" || len(keymaps) != 0 || len(commands) != 0 || len(devices) != 0 {
		t.Fatalf("non-keyboard change rebuilt keymap: %+v", got)
	}

	// Touchpad changes reach input; the newest replaces one not yet taken.
	next.Touchpad.NaturalScroll = true
	in <- domain.ConfigChanged{Config: next}
	<-out
	next.Touchpad.NaturalScroll = false
	in <- domain.ConfigChanged{Config: next}
	<-out
	if d := <-devices; d.Touchpad.NaturalScroll || len(devices) != 0 {
		t.Fatalf("touchpad: %+v", d)
	}

	// Touchpad and mouse changes travel together.
	next.Touchpad.Tap = false
	next.Mouse.LeftHanded = true
	next.Mouse.AccelSpeed = 0.25
	in <- domain.ConfigChanged{Config: next}
	<-out
	want := domain.InputDevicesConfig{Touchpad: next.Touchpad, Mouse: next.Mouse}
	if d := <-devices; d != want || len(devices) != 0 {
		t.Fatalf("devices: %+v, want %+v", d, want)
	}
	// A mouse-only change is relayed too, with the touchpad config beside it.
	// relayConfig sends to devices before out, so it is ready after <-out.
	next.Mouse.NaturalScroll = true
	in <- domain.ConfigChanged{Config: next}
	<-out
	select {
	case d := <-devices:
		if !d.Mouse.NaturalScroll || !d.Mouse.LeftHanded || d.Touchpad != want.Touchpad || len(devices) != 0 {
			t.Fatalf("mouse-only change: %+v", d)
		}
	default:
		t.Fatal("mouse-only change not relayed")
	}

	next.Keyboard.Layout, next.Keyboard.RepeatRate = "fr", 40
	in <- domain.ConfigChanged{Config: next}
	<-out
	km := <-keymaps
	defer km.Close()
	cmd := (<-commands).(ports.SetKeymap)
	if cmd.RepeatRate != 40 || !strings.Contains(cmd.Keymap, "xkb_keymap") {
		t.Fatalf("keymap command: rate=%d", cmd.RepeatRate)
	}
	if code, _, ok := km.KeycodeFor("a"); !ok || code != 16 {
		t.Fatalf("fr keymap: a at %d", code)
	}

	// Repeat-only changes update clients without a new keymap.
	next.Keyboard.RepeatDelay = 300
	in <- domain.ConfigChanged{Config: next}
	<-out
	if cmd := (<-commands).(ports.SetKeymap); cmd.Keymap != "" || cmd.RepeatDelay != 300 || len(keymaps) != 0 {
		t.Fatalf("repeat-only: keymap=%t delay=%d", cmd.Keymap != "", cmd.RepeatDelay)
	}

	// A bad layout keeps the previous one; its repeat change still applies.
	bad := next
	bad.Keyboard.Layout, bad.Keyboard.RepeatRate = "no-such-layout", 50
	in <- domain.ConfigChanged{Config: bad}
	if got := <-out; got.Config.Keyboard.Layout != "fr" || got.Config.Keyboard.RepeatRate != 50 || len(keymaps) != 0 {
		t.Fatalf("bad layout applied: %+v", got.Config.Keyboard)
	}
	if cmd := (<-commands).(ports.SetKeymap); cmd.Keymap != "" || cmd.RepeatRate != 50 {
		t.Fatalf("bad layout command: keymap=%t rate=%d", cmd.Keymap != "", cmd.RepeatRate)
	}
}

func TestHeadlessTwoOutputs(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	scenes := make(chan []domain.Scene, 64)
	shots := t.TempDir()
	h := startHeadless(t, Options{Backend: "headless", NoXwayland: true, Config: config.Defaults(), PlanOverrides: noTerminal(), Sizes: [][2]int{{640, 480}, {320, 240}}, Timeout: 30 * time.Second, testScenes: scenes})
	// Core must know both outputs before it plans the recording: with one,
	// frames go to shots itself, not to a subdirectory per output.
	last := awaitSceneOutputs(t, scenes, h.done, 2)
	if len(last) != 2 || last[0].Output != "HEADLESS-1" || last[1].OutputWidth != 320 {
		t.Fatalf("%+v", last)
	}
	client := dialTestControl(t, os.Getenv("XDG_RUNTIME_DIR"))
	if err := client.call(map[string]any{"op": "shot", "every_frame": true, "dir": shots}); err != nil {
		t.Fatal(err)
	}
	// The recording starts with the current scene: each output writes a frame.
	for _, name := range []string{"HEADLESS-1", "HEADLESS-2"} {
		latest := filepath.Join(shots, name, "latest.png")
		awaitPublished(t, h, filepath.Dir(latest), latest, func() bool {
			_, err := os.Stat(latest)
			return err == nil
		})
	}
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
}
