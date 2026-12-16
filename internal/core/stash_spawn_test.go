package core_test

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// stashSpawnRig has a stash bind on Alt+f and, as in the defaults, foot as
// the terminal. Tiles map without any automatic terminal.
func stashSpawnRig(t *testing.T, edit func(*domain.Config)) *multiRig {
	t.Helper()
	return startMulti(t, func(c *domain.Config) {
		c.Binds["Alt+Ctrl+Shift+f"] = "stash firefox --new-window"
		c.Stash.Capture = false
		if edit != nil {
			edit(c)
		}
	}, left)
}

func slotToken(t *testing.T, req domain.SpawnRequest) string {
	t.Helper()
	if len(req.Env) != 1 || len(req.Env[0]) <= len(ports.SlotEnv)+1 || req.Env[0][:len(ports.SlotEnv)+1] != ports.SlotEnv+"=" {
		t.Fatalf("no slot token: %v", req.Env)
	}
	return req.Env[0][len(ports.SlotEnv)+1:]
}

func sceneWindow(set []domain.Scene, id domain.WindowID) (domain.SceneWindow, bool) {
	for _, s := range set {
		for _, w := range s.Windows {
			if w.ID == id {
				return w, true
			}
		}
	}
	return domain.SceneWindow{}, false
}

// The window of a stash bind opens in the stash of the workspace the key
// was pressed on, shown and focused, even when the user moved on before it
// mapped; toggle-window-stash then tiles it as a new column.
func TestStashBindOpensWindowInStash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, nil)
		r.mapWindow(t, 1)
		r.key(t, "f", domain.ModAlt|domain.ModCtrl|domain.ModShift)
		req := receive(t, r.spawn)
		if !slices.Equal(req.Argv, []string{"firefox", "--new-window"}) {
			t.Fatalf("argv %v", req.Argv)
		}
		token := slotToken(t, req)
		r.key(t, "Next", domain.ModAlt) // focus moves to workspace 2
		r.client <- ports.WindowMapped{ID: 2, Slot: token}
		set := receive(t, r.scenes)
		if w, ok := sceneWindow(set, 2); ok && !w.Hidden {
			t.Fatalf("window shown on the workspace the user moved to: %+v", w)
		}
		set = r.key(t, "Prior", domain.ModAlt)
		w, ok := sceneWindow(set, 2)
		if !ok || w.Hidden || !w.Floating || !w.Focused {
			t.Fatalf("stashed window %+v", w)
		}
		if w1, _ := sceneWindow(set, 1); w1.Focused {
			t.Fatal("tile kept the focus")
		}
		// Unstashing tiles it as a column of its own.
		set = r.key(t, "s", domain.ModAlt|domain.ModShift)
		if w, ok := sceneWindow(set, 2); !ok || w.Floating || w.Hidden || !w.Focused {
			t.Fatalf("unstashed window %+v", w)
		}
		if len(r.spawn) != 0 {
			t.Fatal("unexpected spawn")
		}

	})
}

func TestStashBindRunsEveryCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, func(c *domain.Config) { c.Binds["Alt+Ctrl+Shift+f"] = "stash one; stash two" })
		r.key(t, "f", domain.ModAlt|domain.ModCtrl|domain.ModShift)
		a, b := receive(t, r.spawn), receive(t, r.spawn)
		if a.Argv[0] != "one" || b.Argv[0] != "two" || slotToken(t, a) == slotToken(t, b) {
			t.Fatal(a, b)
		}

	})
}

// With an empty stash, toggle-stash-visible opens the terminal in it, once
// while it is awaited.
func TestToggleEmptyStashOpensTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, nil)
		r.mapWindow(t, 1)
		r.key(t, "s", domain.ModAlt)
		req := receive(t, r.spawn)
		if len(req.Argv) != 1 || req.Argv[0] != "foot" {
			t.Fatalf("argv %v", req.Argv)
		}
		token := slotToken(t, req)
		r.key(t, "s", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("second terminal while the first is awaited")
		}
		r.client <- ports.WindowMapped{ID: 2, Slot: token}
		set := receive(t, r.scenes)
		if w, ok := sceneWindow(set, 2); !ok || w.Hidden || !w.Floating || !w.Focused {
			t.Fatalf("terminal %+v", w)
		}
		// The stash has a window now: the toggle hides it, no spawn.
		set = r.key(t, "s", domain.ModAlt)
		if w, _ := sceneWindow(set, 2); !w.Hidden {
			t.Fatalf("stash not hidden: %+v", w)
		}
		if len(r.spawn) != 0 {
			t.Fatal("spawned for a stash holding a window")
		}

	})
}

func TestToggleNonEmptyStashDoesNotSpawn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, nil)
		r.mapWindow(t, 1)
		r.mapWindow(t, 2)
		r.key(t, "s", domain.ModAlt|domain.ModShift) // 2 stashed
		r.key(t, "s", domain.ModAlt)
		r.key(t, "s", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("spawned for a non-empty stash")
		}

	})
}

func TestToggleEmptyStashRespectsOption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, func(c *domain.Config) { c.Stash.SpawnTerminal = false })
		r.mapWindow(t, 1)
		r.key(t, "s", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("spawned with stash.spawn-terminal off")
		}
		r = stashSpawnRig(t, func(c *domain.Config) { c.Terminal.Command = nil })
		r.mapWindow(t, 1)
		r.key(t, "s", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("spawned without a terminal command")
		}

	})
}

func TestToggleEmptyStashInOverviewDoesNotSpawn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, nil)
		r.mapWindow(t, 1)
		r.key(t, "o", domain.ModAlt)
		r.key(t, "s", domain.ModAlt)
		if len(r.spawn) != 0 {
			t.Fatal("spawned from the overview")
		}

	})
}

// A four-finger swipe down on an empty stash is toggle-stash-visible: with
// stash.spawn-terminal it opens the terminal in the stash, once while that
// one is awaited, and the window that maps lands in the stash.
func TestFourFingerSwipeEmptyStashOpensTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) { c.Stash.SpawnTerminal = true })
		r.four(t, 0, 40, 10)
		req := receive(t, r.spawn)
		if len(req.Argv) != 1 || req.Argv[0] != "foot" {
			t.Fatalf("argv %v", req.Argv)
		}
		token := slotToken(t, req)
		r.four(t, 0, 40, 10)
		if len(r.spawn) != 0 {
			t.Fatal("second terminal while the first is awaited")
		}
		r.client <- ports.WindowMapped{ID: 2, Slot: token}
		if w, ok := sceneWindow(receive(t, r.scenes), 2); !ok || w.Hidden || !w.Floating || !w.Focused {
			t.Fatalf("terminal %+v", w)
		}

	})
}

func TestFourFingerSwipeEmptyStashRespectsOption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSwipe(t, func(c *domain.Config) { c.Stash.SpawnTerminal = false })
		r.four(t, 0, 40, 10)
		if len(r.spawn) != 0 {
			t.Fatal("spawned with stash.spawn-terminal off")
		}

	})
}

// The terminal of a four-finger swipe shows no workspace: the empty slots of
// the workspace on screen are not refilled, as with the bind.
func TestFourFingerSwipeEmptyStashDoesNotRefillSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startSlots(t)
		r.fill(t)
		r.press(t, "d") // dev on screen, its slots filled
		r.client <- ports.WindowUnmapped{ID: 2}
		sceneMatch(t, r.scenes, func(s domain.Scene) bool { return len(s.Windows) == 1 })
		noSpawn(t, r.spawn) // nothing relaunches on its own
		var at time.Duration
		r.input <- ports.SwipeBegin{Fingers: 4, Time: at}
		for range 10 {
			at += 8 * time.Millisecond
			r.input <- ports.SwipeUpdate{DY: 40, Time: at}
		}
		r.input <- ports.SwipeEnd{Time: at}
		req := receive(t, r.spawn)
		if len(req.Argv) != 1 || req.Argv[0] != "foot" {
			t.Fatalf("argv %v, want the stash terminal", req.Argv)
		}
		r.sync(t)
		noSpawn(t, r.spawn) // the empty slot of dev stays empty

	})
}

// lastScene drains the scenes and returns the last set, after the core
// settled.
func lastScene(t *testing.T, r *multiRig) []domain.Scene {
	t.Helper()
	return lastSceneAfter(t, r, nil)
}

// lastSceneAfter is lastScene when set was already received.
func lastSceneAfter(t *testing.T, r *multiRig, set []domain.Scene) []domain.Scene {
	t.Helper()
	synctest.Wait()
	for len(r.scenes) > 0 {
		set = <-r.scenes
	}
	if set == nil {
		t.Fatal("no scene")
	}
	return set
}

// keyScene presses a bind and returns the last scene once settled.
func keyScene(t *testing.T, r *multiRig, sym string, mods domain.Mods) []domain.Scene {
	t.Helper()
	return lastSceneAfter(t, r, r.key(t, sym, mods))
}

// configuresOf drains the commands and returns the configures sent to id.
func configuresOf(r *multiRig, id domain.WindowID) []ports.ConfigureWindow {
	synctest.Wait()
	var out []ports.ConfigureWindow
	for len(r.commands) > 0 {
		if cmd, ok := (<-r.commands).(ports.ConfigureWindow); ok && cmd.ID == id {
			out = append(out, cmd)
		}
	}
	return out
}

// A window that maps fullscreen while the stash shows stays in the stash at
// the stash size: its client's fullscreen requests and a first size at the
// output's are refused, each answered with the stash size. toggle-fullscreen
// then makes it fullscreen, and its client may leave and take it again.
func TestCapturedMappedFullscreenStaysInStash(t *testing.T) {
	for _, floating := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r := stashSpawnRig(t, func(c *domain.Config) {
				c.Stash.Capture = true
				c.Binds["Alt+Ctrl+Shift+g"] = "toggle-fullscreen"
			})
			r.mapWindow(t, 1)
			r.key(t, "s", domain.ModAlt|domain.ModShift)
			configuresOf(r, 2)
			r.client <- ports.WindowMapped{ID: 2, Floating: floating, Fullscreen: true}
			lastScene(t, r)
			configuresOf(r, 2)
			// A refused request after the map is answered with the stash size.
			r.client <- ports.WindowFullscreenRequest{ID: 2, Fullscreen: true}
			answer := configuresOf(r, 2)
			if len(answer) != 1 || answer[0].Fullscreen || !answer[0].Imposed {
				t.Fatalf("answer %+v", answer)
			}
			r.client <- ports.WindowResized{ID: 2, Width: left.Width, Height: left.Height}
			r.client <- ports.WindowFullscreenRequest{ID: 2, Fullscreen: true}
			set := lastScene(t, r)
			if w, ok := sceneWindow(set, 2); !ok || w.Fullscreen || !w.Floating || w.Hidden || !w.Focused || w.Rect.W >= left.Width {
				t.Fatalf("contained: %+v", w)
			}
			cfgs := configuresOf(r, 2)
			if len(cfgs) == 0 {
				t.Fatal("no configure")
			}
			for _, cmd := range cfgs {
				if cmd.Fullscreen || !cmd.Imposed || cmd.Width <= 0 || cmd.Width >= left.Width {
					t.Fatalf("configure %+v, want the stash size", cmd)
				}
			}
			if w, _ := sceneWindow(keyScene(t, r, "g", domain.ModAlt|domain.ModCtrl|domain.ModShift), 2); !w.Fullscreen {
				t.Fatalf("toggled: %+v", w)
			}
			r.client <- ports.WindowFullscreenRequest{ID: 2}
			r.client <- ports.WindowFullscreenRequest{ID: 2, Fullscreen: true}
			if w, _ := sceneWindow(lastScene(t, r), 2); !w.Fullscreen {
				t.Fatalf("released: %+v", w)
			}
			// A fullscreen stash member leaves the stash still fullscreen.
			configuresOf(r, 2)
			if w, _ := sceneWindow(keyScene(t, r, "s", domain.ModAlt|domain.ModShift), 2); !w.Fullscreen || w.Floating || w.Hidden || !w.Focused {
				t.Fatalf("unstashed: %+v", w)
			}
			for _, cmd := range configuresOf(r, 2) {
				if !cmd.Fullscreen {
					t.Fatalf("lost fullscreen configure: %+v", cmd)
				}
			}
		})
	}
}

// A taskbar fullscreen is the user's: it makes a window kept in the stash
// fullscreen.
func TestContainedFullscreenFromTaskbar(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, func(c *domain.Config) { c.Stash.Capture = true })
		r.mapWindow(t, 1)
		r.key(t, "s", domain.ModAlt|domain.ModShift)
		r.client <- ports.WindowMapped{ID: 2, Fullscreen: true}
		if w, _ := sceneWindow(lastScene(t, r), 2); w.Fullscreen {
			t.Fatalf("not contained: %+v", w)
		}
		r.client <- ports.WindowFullscreenRequest{ID: 2, Fullscreen: true, External: true}
		if w, _ := sceneWindow(lastScene(t, r), 2); !w.Fullscreen {
			t.Fatalf("taskbar fullscreen: %+v", w)
		}
	})
}

// A window kept in the stash leaves it with toggle-window-stash and may
// then go fullscreen.
func TestCapturedMappedFullscreenCanUnstash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, func(c *domain.Config) { c.Stash.Capture = true })
		r.mapWindow(t, 1)
		r.key(t, "s", domain.ModAlt|domain.ModShift)
		r.client <- ports.WindowMapped{ID: 2, Fullscreen: true}
		lastScene(t, r)
		if w, _ := sceneWindow(keyScene(t, r, "s", domain.ModAlt|domain.ModShift), 2); w.Floating || w.Hidden || !w.Focused {
			t.Fatalf("unstashed: %+v", w)
		}
		r.client <- ports.WindowFullscreenRequest{ID: 2, Fullscreen: true}
		if w, _ := sceneWindow(lastScene(t, r), 2); !w.Fullscreen {
			t.Fatalf("unstashed request: %+v", w)
		}
	})
}

// With the stash hidden, a window mapping fullscreen is fullscreen, and a
// stash member that did not map fullscreen may go fullscreen.
func TestMappedFullscreenOutsideShownStash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := stashSpawnRig(t, func(c *domain.Config) { c.Stash.Capture = true })
		r.mapWindow(t, 1)
		r.key(t, "s", domain.ModAlt|domain.ModShift) // 1 stashed, shown
		r.client <- ports.WindowFullscreenRequest{ID: 1, Fullscreen: true}
		if w, _ := sceneWindow(lastScene(t, r), 1); !w.Fullscreen {
			t.Fatalf("stash member request: %+v", w)
		}
		r.client <- ports.WindowFullscreenRequest{ID: 1}
		r.key(t, "s", domain.ModAlt) // hide the stash
		r.client <- ports.WindowMapped{ID: 2, Fullscreen: true}
		if w, _ := sceneWindow(lastScene(t, r), 2); !w.Fullscreen || w.Floating {
			t.Fatalf("hidden stash: %+v", w)
		}
	})
}

// A control request starts a program only with admin: toggle-stash-visible on
// an empty stash and a workspace switch that fills slots still run for act.
func TestControlActionSpawnNeedsAdmin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action string
		edit   func(*domain.Config)
		// shows: key presses before the request. The slot started at plug is
		// pending; only its second show respawns it.
		shows int
	}{
		{"stash terminal", "toggle-stash-visible", nil, 0},
		{"workspace slots", "workspace dev", func(c *domain.Config) {
			c.Workspaces = []domain.WorkspaceConfig{{Name: "dev", Slots: []domain.SlotConfig{{Index: 1, Cells: 1, Argv: []string{"code"}}}}}
			c.Binds["Alt+d"] = "workspace dev"
		}, 2},
	} {
		for _, admin := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/act", true: "/admin"}[admin], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					control := make(chan ports.ControlRequest)
					r := startRigWithChannels(t, core.Options{}, func(c *domain.Config) {
						c.Stash.Capture = false
						if tc.edit != nil {
							tc.edit(c)
						}
					}, func(ch *core.Channels) { ch.Control = control }, left)
					r.mapWindow(t, 1)
					for range tc.shows {
						r.key(t, "d", domain.ModAlt) // show dev, then leave it
					}
					synctest.Wait()
					for len(r.spawn) > 0 {
						<-r.spawn // spawns of the setup, not of the request
					}
					caps := domain.CapAct
					if admin {
						caps |= domain.CapAdmin
					}
					reply := make(chan ports.ControlReply, 1)
					control <- ports.ControlDo{Action: tc.action, Caps: caps, Wait: domain.WaitCommitted, Reply: reply}
					synctest.Wait()
					if got := <-reply; got.Err != "" {
						t.Fatalf("reply = %+v", got)
					}
					if spawned := len(r.spawn) > 0; spawned != admin {
						t.Fatalf("spawned = %v with admin = %v", spawned, admin)
					}
				})
			})
		}
	}
}

// A request refused its spawns by the missing admin cap must not see them run
// later: not at the next publish, not at the next unrelated event. Only a
// later show that is not barred starts them again.
func TestControlRefusedSpawnsDoNotRunLater(t *testing.T) {
	powerCycle := func(t *testing.T, r *multiRig) {
		t.Helper()
		r.client <- ports.OutputPower{Output: "DP-1", On: false}
		synctest.Wait()
		r.client <- ports.OutputPower{Output: "DP-1", On: true}
		synctest.Wait()
		if r.terminal {
			r.applyLayout(t) // wayland applied the layout: terminals may start
		}
		for len(r.scenes) > 0 {
			<-r.scenes
		}
	}
	drain := func(r *multiRig) {
		synctest.Wait()
		for len(r.spawn) > 0 {
			<-r.spawn
		}
	}
	act := func(t *testing.T, r *multiRig, control chan<- ports.ControlRequest, action string) {
		t.Helper()
		reply := make(chan ports.ControlReply, 1)
		control <- ports.ControlDo{Action: action, Caps: domain.CapAct, Wait: domain.WaitCommitted, Reply: reply}
		synctest.Wait()
		if got := <-reply; got.Err != "" {
			t.Fatalf("reply = %+v", got)
		}
		for len(r.scenes) > 0 {
			<-r.scenes
		}
	}
	t.Run("terminal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			control := make(chan ports.ControlRequest)
			r := startRigWithChannels(t, core.Options{Terminal: true}, func(c *domain.Config) {
				c.Terminal.AutoOpen = "all"
				c.Terminal.Command = []string{"foot"}
			}, func(ch *core.Channels) { ch.Control = control }, left)
			drain(r)
			r.mapWindow(t, 1)
			act(t, r, control, "focus-workspace-next")
			drain(r)
			if len(r.spawn) != 0 {
				t.Fatal("spawned during the request")
			}
			powerCycle(t, r)
			time.Sleep(termRetryWait)
			powerCycle(t, r)
			r.key(t, "Left", domain.ModAlt)
			synctest.Wait()
			if len(r.spawn) != 0 {
				t.Fatal("refused terminal started later")
			}
			// A user show of the workspace starts it.
			r.key(t, "Prior", domain.ModAlt)
			r.key(t, "Next", domain.ModAlt)
			synctest.Wait()
			if len(r.spawn) == 0 {
				t.Fatal("user show did not start the terminal")
			}
		})
	})
	t.Run("slots", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			control := make(chan ports.ControlRequest)
			r := startRigWithChannels(t, core.Options{}, func(c *domain.Config) {
				c.Workspaces = []domain.WorkspaceConfig{{Name: "dev", Slots: []domain.SlotConfig{{Index: 1, Cells: 1, Argv: []string{"code"}}}}}
				c.Binds["Alt+d"] = "workspace dev"
			}, func(ch *core.Channels) { ch.Control = control }, left)
			r.mapWindow(t, 1)
			r.key(t, "d", domain.ModAlt)
			r.key(t, "d", domain.ModAlt)
			drain(r)
			act(t, r, control, "workspace dev")
			if len(r.spawn) != 0 {
				t.Fatal("spawned during the request")
			}
			powerCycle(t, r)
			r.key(t, "Left", domain.ModAlt)
			synctest.Wait()
			if len(r.spawn) != 0 {
				t.Fatal("refused slot started later")
			}
			// The user leaves and shows the workspace: the slot starts.
			r.key(t, "d", domain.ModAlt)
			r.key(t, "d", domain.ModAlt)
			synctest.Wait()
			if len(r.spawn) == 0 {
				t.Fatal("user show did not start the slot")
			}
		})
	})
}

const termRetryWait = 6 * time.Second
