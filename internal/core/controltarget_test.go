package core_test

import (
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// doTarget runs a control action on the window holding mark.
func (r chainRig) doTarget(t *testing.T, mark, action string) ports.ControlReply {
	t.Helper()
	reply := make(chan ports.ControlReply, 1)
	r.control <- ports.ControlDo{Caps: domain.CapAct, Wait: domain.WaitCommitted, Action: action, Target: mark, Reply: reply}
	synctest.Wait()
	select {
	case rep := <-reply:
		return rep
	default:
		t.Fatalf("do --target %s %q: no reply", mark, action)
		return ports.ControlReply{}
	}
}

// mustTarget runs a targeted action that must succeed.
func (r chainRig) mustTarget(t *testing.T, mark, action string) {
	t.Helper()
	if rep := r.doTarget(t, mark, action); rep.Err != "" {
		t.Fatalf("--target %s %q: %+v", mark, action, rep)
	}
}

// where is the focused window and the active workspace of the output.
func where(st domain.State) (domain.WindowID, int) {
	return stateFocus(st), st.Outputs[0].Active
}

func TestTargetOtherWorkspaceKeepsFocus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark a; move-window-to-workspace 2")
		before := r.current(t)
		r.mustTarget(t, "a", "toggle-floating")
		st := r.current(t)
		if !stateWindow(t, st, 5).Floating {
			t.Fatal("target not floating")
		}
		if f, ws := where(st); f != stateFocus(before) || ws != before.Outputs[0].Active {
			t.Fatalf("focus %d ws %d moved", f, ws)
		}
	})
}

func TestTargetSameWorkspaceRestoresFocus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "focus-column-left; focus-column-left; mark a; focus-column-right; focus-column-right")
		r.mustTarget(t, "a", "toggle-floating")
		st := r.current(t)
		if !stateWindow(t, st, 3).Floating || stateFocus(st) != 5 {
			t.Fatalf("3 floating %v, focus %d", stateWindow(t, st, 3).Floating, stateFocus(st))
		}
	})
}

func TestTargetCoverEndsFullscreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark a; toggle-fullscreen")
		if !stateWindow(t, r.current(t), 5).Fullscreen {
			t.Fatal("setup")
		}
		r.mustTarget(t, "a", "toggle-fullscreen")
		if stateWindow(t, r.current(t), 5).Fullscreen {
			t.Fatal("still fullscreen")
		}
	})
}

// A float under another window's fullscreen cannot take the workspace's
// focus: it is left alone.
func TestTargetUnreachableIsNoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		// Another window covers the workspace fullscreen: a float under it
		// cannot take the focus. (A tile can: focusing it scrolls the
		// cover away, as a key would.)
		r.mustDo(t, "mark a; toggle-floating; focus-column-left; toggle-fullscreen")
		cover := stateFocus(r.current(t))
		if st := r.current(t); !stateWindow(t, st, 5).Floating || cover == 5 || !stateWindow(t, st, cover).Fullscreen {
			t.Fatalf("setup: focus %d %+v", stateFocus(st), st.Windows)
		}
		r.mustTarget(t, "a", "toggle-floating")
		st := r.current(t)
		if !stateWindow(t, st, 5).Floating || !stateWindow(t, st, cover).Fullscreen || stateFocus(st) != cover {
			t.Fatalf("covered target changed: %+v", st.Windows)
		}
	})
}

func TestTargetHiddenStashIsNoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark b; toggle-window-stash; toggle-stash-visible")
		if w := stateWindow(t, r.current(t), 5); w.StashIndex == 0 || !w.Hidden {
			t.Fatalf("setup %+v", w)
		}
		r.mustTarget(t, "b", "toggle-window-stash")
		if w := stateWindow(t, r.current(t), 5); w.StashIndex == 0 || !w.Hidden {
			t.Fatalf("hidden stash target changed: %+v", w)
		}
	})
}

func TestTargetCloseWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "focus-column-left; mark a; focus-column-right")
		r.drain()
		r.mustTarget(t, "a", "close-window")
		closed := false
		for _, cmd := range r.sent() {
			if c, ok := cmd.(ports.CloseWindow); ok {
				if c.ID != 4 {
					t.Fatalf("closed %d", c.ID)
				}
				closed = true
			}
		}
		if !closed {
			t.Fatal("no CloseWindow")
		}
	})
}

func TestTargetMoveWindowStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "focus-column-left; mark a; focus-column-right")
		r.mustTarget(t, "a", "move-window-to-workspace 2")
		st := r.current(t)
		if w := stateWindow(t, st, 4); w.Workspace != 2 {
			t.Fatalf("target on %d", w.Workspace)
		}
		if f, ws := where(st); f != 5 || ws != 1 {
			t.Fatalf("focus %d ws %d", f, ws)
		}
	})
}

func TestTargetErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark a")
		for _, action := range []string{"focus-column-left", "close-window; close-window", "toggle-mark b"} {
			if rep := r.doTarget(t, "a", action); rep.Err != ports.ControlErrBadRequest {
				t.Fatalf("%q: %+v, want bad-request", action, rep)
			}
		}
		if rep := r.doTarget(t, "zz", "close-window"); rep.Err != ports.ControlErrNoTarget {
			t.Fatalf("missing: %+v", rep)
		}
		r.epoch.Store(domain.SecurityState{Generation: 1, Protected: true})
		if rep := r.doTarget(t, "a", "close-window"); rep.Err != ports.ControlErrLocked {
			t.Fatalf("locked: %+v", rep)
		}
		if rep := r.doTarget(t, "zz", "close-window"); rep.Err != ports.ControlErrLocked {
			t.Fatalf("locked, missing mark: %+v", rep)
		}
	})
}

// A targeted move to the workspace on screen keeps its keyboard focus; a
// cover there refuses the move.
func TestTargetMoveToShownWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark a; move-window-to-workspace 2")
		focus := stateFocus(r.current(t))
		r.mustTarget(t, "a", "move-window-to-workspace 1")
		st := r.current(t)
		if stateWindow(t, st, 5).Workspace != 1 || stateFocus(st) != focus {
			t.Fatalf("5 on %d, focus %d want %d", stateWindow(t, st, 5).Workspace, stateFocus(st), focus)
		}
		r.mustDo(t, "focus-column-left; move-window-to-workspace 2; toggle-fullscreen")
		cover := stateFocus(r.current(t))
		r.mustDo(t, "focus-workspace 2; mark b; focus-workspace 1")
		r.mustTarget(t, "b", "move-window-to-workspace 1")
		st = r.current(t)
		held := stateWindow(t, st, cover)
		if !held.Fullscreen || stateFocus(st) != cover {
			t.Fatalf("cover changed: %+v", held)
		}
		for _, w := range st.Windows {
			if w.Marks == "b" && w.Workspace != 2 {
				t.Fatalf("moved behind a cover: %+v", w)
			}
		}
	})
}

// The borrowed selection keeps a maximized column of a fixed layout.
func TestTargetKeepsMaximizedColumn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRigWith(t, "none", func(c *domain.Config) { c.Layout.Overflow = "fixed" })
		r.mustDo(t, "focus-column-left; mark a; focus-column-right; maximize-column")
		widths := func() []int {
			var w []int
			for _, col := range r.current(t).Workspaces[0].Columns {
				w = append(w, col.Rect.W)
			}
			return w
		}
		before := widths()
		r.mustTarget(t, "a", "toggle-floating")
		st := r.current(t)
		if !stateWindow(t, st, 4).Floating || stateFocus(st) != 5 {
			t.Fatalf("4 floating %v, focus %d", stateWindow(t, st, 4).Floating, stateFocus(st))
		}
		after := widths()
		if len(after) == 0 || after[len(after)-1] != before[len(before)-1] || after[len(after)-1] < 400 {
			t.Fatalf("maximized column lost: %v -> %v", before, after)
		}
	})
}

// close-window closes a target in a hidden stash.
func TestTargetCloseHiddenStash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark a; toggle-window-stash; toggle-stash-visible")
		r.drain()
		r.mustTarget(t, "a", "close-window")
		for _, cmd := range r.sent() {
			if c, ok := cmd.(ports.CloseWindow); ok && c.ID == 5 {
				return
			}
		}
		t.Fatal("no CloseWindow for the stashed target")
	})
}

// A stash shown over a cover stays shown through a targeted action.
func TestTargetKeepsStashOverCover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "focus-column-left; focus-column-left; mark a; focus-column-right; focus-column-right; toggle-window-stash; focus-column-left; toggle-fullscreen; toggle-stash-visible")
		st := r.current(t)
		if w := stateWindow(t, st, 5); w.StashIndex == 0 || w.Hidden || !w.Visible {
			t.Fatalf("setup: stash %+v focus %d", w, stateFocus(st))
		}
		r.mustTarget(t, "a", "toggle-floating")
		if w := stateWindow(t, r.current(t), 5); w.Hidden || !w.Visible {
			t.Fatalf("stash over cover lost: %+v", w)
		}
	})
}

// tileRects maps each tile of the visible workspace to its rect.
func tileRects(st domain.State) map[domain.WindowID]domain.Rect {
	out := map[domain.WindowID]domain.Rect{}
	for _, ws := range st.Workspaces {
		if !ws.Visible {
			continue
		}
		for _, col := range ws.Columns {
			for _, tile := range col.Windows {
				out[tile.ID] = tile.Rect
			}
		}
	}
	return out
}

// A targeted move into the shown workspace leaves its view and the focus
// where they are. (In a fixed layout the new column unmaximizes the shown
// one, as for any window placed by a rule: placeColumn.)
func TestTargetMoveIntoShownIsQuiet(t *testing.T) {
	for _, overflow := range []string{"scroll"} {
		t.Run(overflow, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := runChainRigWith(t, "none", func(c *domain.Config) { c.Layout.Overflow = overflow })
				r.mustDo(t, "mark a; move-window-to-workspace 2")
				before := r.current(t)
				r.mustTarget(t, "a", "move-window-to-workspace 1")
				st := r.current(t)
				if stateWindow(t, st, 5).Workspace != 1 || stateFocus(st) != stateFocus(before) {
					t.Fatalf("5 on %d, focus %d", stateWindow(t, st, 5).Workspace, stateFocus(st))
				}
				after := tileRects(st)
				for id, rect := range tileRects(before) {
					// Columns share the width with the new one; the view (the
					// first tile's place) stays.
					if id != 1 || after[id].X == rect.X {
						continue
					}
					t.Fatalf("tile %d moved: %+v -> %+v", id, rect, after[id])
				}
			})
		})
	}
}

// A tile under another window's fullscreen cannot take the selection
// either: Select does not scroll the cover away.
func TestTargetTileUnderCoverIsNoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "focus-column-left; focus-column-left; mark a; focus-column-right; focus-column-right; toggle-fullscreen")
		r.mustTarget(t, "a", "toggle-floating")
		st := r.current(t)
		if stateWindow(t, st, 3).Floating || !stateWindow(t, st, 5).Fullscreen || stateFocus(st) != 5 {
			t.Fatalf("covered tile changed: 3 floating %v, focus %d", stateWindow(t, st, 3).Floating, stateFocus(st))
		}
	})
}

func TestTargetWindowID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		do := func(id domain.WindowID, action string, want string) {
			t.Helper()
			reply := make(chan ports.ControlReply, 1)
			r.control <- ports.ControlDo{Caps: domain.CapAct, Action: action, TargetID: id, Reply: reply}
			synctest.Wait()
			select {
			case got := <-reply:
				if got.Err != want {
					t.Fatalf("target %d, action %q: error %q, want %q", id, action, got.Err, want)
				}
			default:
				t.Fatal("no reply")
			}
		}
		do(4, "move-window-to-workspace 2", "")
		st := r.current(t)
		if w := stateWindow(t, st, 4); w.Workspace != 2 {
			t.Fatalf("target on workspace %d, want 2", w.Workspace)
		}
		if f, ws := where(st); f != 5 || ws != 1 {
			t.Fatalf("focus %d workspace %d changed", f, ws)
		}
		do(4, "focus-column-left", ports.ControlErrBadRequest)
		do(99, "close-window", ports.ControlErrNoTarget)
		r.client <- ports.WindowUnmapped{ID: 4}
		synctest.Wait()
		do(4, "close-window", ports.ControlErrNoTarget)
		r.output <- ports.OutputRemoved{Name: "OUT-1"}
		synctest.Wait()
		if st := r.current(t); len(st.Windows) != 0 {
			t.Fatalf("outputless state has windows: %+v", st.Windows)
		}
		do(5, "close-window", ports.ControlErrNoTarget)
		r.epoch.Store(domain.SecurityState{Generation: 1, Protected: true})
		do(4, "close-window", ports.ControlErrLocked)
	})
}

func TestTargetedMarkMovesWithoutChangingFocusOrWorkspace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark shared; focus-column-left; mark target; move-window-to-workspace 2; focus-workspace 1")
		before := r.current(t)
		if !stateWindow(t, before, 5).Marks.Has("shared") {
			t.Fatal("setup: window 5 must hold shared")
		}
		r.mustTarget(t, "target", "mark shared")
		st := r.current(t)
		if f, ws := where(st); f != stateFocus(before) || ws != before.Outputs[0].Active {
			t.Fatalf("focus %d workspace %d changed", f, ws)
		}
		if w := stateWindow(t, st, 4); !w.Marks.Has("shared") || w.Workspace != 2 {
			t.Fatalf("target did not keep its workspace and gain the mark: %+v", w)
		}
		for _, w := range st.Windows {
			if w.ID != 4 && w.Marks.Has("shared") {
				t.Fatalf("previous holder retained the mark: %+v", w)
			}
		}
		r.mustDo(t, "focus-mark shared")
		if f, ws := where(r.current(t)); f != 4 || ws != 2 {
			t.Fatalf("focus-mark: focus %d workspace %d, want 4 and 2", f, ws)
		}
	})
}

func TestTargetMarkOnOutputlessPlaceholder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runChainRig(t, "none")
		r.mustDo(t, "mark a")
		r.output <- ports.OutputRemoved{Name: "OUT-1"}
		synctest.Wait()
		// Like id:N, a mark only targets windows state.windows exposes.
		if rep := r.doTarget(t, "a", "close-window"); rep.Err != ports.ControlErrNoTarget {
			t.Fatalf("marked window on the placeholder: %+v, want no-target", rep)
		}
	})
}
