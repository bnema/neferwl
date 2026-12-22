package app

import (
	"context"
	"encoding/json"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/adapters/config"
	"github.com/bnema/neferwl/internal/adapters/statewire"
	"github.com/bnema/neferwl/internal/domain"
)

//testpolicy:realtime Real headless GPU workers and control socket exchanges use bounded I/O waits.
func TestHeadlessControlEndToEnd(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	cfg := config.Defaults()
	cfg.Terminal.Command = []string{os.Args[0], spawnClientArg}
	scenes := make(chan []domain.Scene, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Backend: "headless", NoXwayland: true, PlanOverrides: noTerminal(), Config: cfg, Sizes: [][2]int{{640, 480}}, testScenes: scenes})
	}()
	exited := false
	t.Cleanup(func() {
		cancel()
		if !exited {
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("Run did not stop")
			}
		}
	})
	select {
	case <-scenes:
	case err := <-done:
		exited = true
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "vulkan") {
			t.Skipf("Vulkan unavailable: %v", err)
		}
		t.Fatalf("app exited: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("initial scene missing")
	}
	paths, err := filepath.Glob(filepath.Join(runtime, "neferwl", "sessions", "*", "control.sock"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("control paths: %v %v", paths, err)
	}
	conn, err := net.Dial("unix", paths[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
	call := func(id int, op string, fields map[string]any) map[string]json.RawMessage {
		t.Helper()
		fields["id"] = id
		fields["op"] = op
		if err := enc.Encode(fields); err != nil {
			t.Fatal(err)
		}
		var result map[string]json.RawMessage
		if err := dec.Decode(&result); err != nil {
			t.Fatal(err)
		}
		if string(result["ok"]) != "true" {
			t.Fatalf("%s: %s", op, result)
		}
		return result
	}
	shot := call(99, "shot", map[string]any{"outputs": []string{"HEADLESS-1"}, "timeout": "5s"})
	var shots []struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(shot["shots"], &shots); err != nil || len(shots) != 1 {
		t.Fatalf("shots: %s %v", shot, err)
	}
	f, err := os.Open(shots[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	image, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if image.Bounds().Dx() != 640 || image.Bounds().Dy() != 480 {
		t.Fatal(image.Bounds())
	}
	added := call(100, "output-add", map[string]any{"mode": "800x600@60"})
	checkOutput := func(reply map[string]json.RawMessage, want bool) {
		t.Helper()
		var state statewire.State
		if err := json.Unmarshal(reply["state"], &state); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, output := range state.Outputs {
			if output.Name == "HEADLESS-2" {
				found = true
			}
		}
		if found != want {
			t.Fatalf("HEADLESS-2 present=%v want %v: %s", found, want, reply["state"])
		}
	}
	checkOutput(added, true)
	checkOutput(call(101, "query", map[string]any{"what": "state"}), true)
	checkOutput(call(102, "output-rm", map[string]any{"name": "HEADLESS-2"}), false)
	checkOutput(call(103, "query", map[string]any{"what": "state"}), false)
	hello := call(1, "hello", map[string]any{})
	if string(hello["v"]) != "1" {
		t.Fatal(hello)
	}
	decodeState := func(reply map[string]json.RawMessage) statewire.State {
		t.Helper()
		var state statewire.State
		if err := json.Unmarshal(reply["state"], &state); err != nil {
			t.Fatal(err)
		}
		if len(state.Outputs) != 1 {
			t.Fatalf("outputs: %+v", state)
		}
		return state
	}
	// Numbered navigation stops at the end; a mapped window creates the
	// trailing empty workspace that focus-workspace-next can select.
	call(2, "do", map[string]any{"action": "spawn-terminal"})
	ready := time.After(10 * time.Second)
	mapped := false
	for !mapped {
		select {
		case set := <-scenes:
			mapped = len(set) == 1 && len(set[0].Windows) > 0
		case <-ready:
			t.Fatal("spawned window did not map")
		}
	}

	before := decodeState(call(2, "query", map[string]any{"what": "state"}))
	after := decodeState(call(3, "do", map[string]any{"action": "focus-workspace-next"}))
	if after.Outputs[0].Active != before.Outputs[0].Active+1 {
		t.Fatalf("workspace did not advance: before %+v after %+v", before.Outputs, after.Outputs)
	}
	queried := decodeState(call(4, "query", map[string]any{"what": "state"}))
	if queried.Outputs[0].Active != after.Outputs[0].Active {
		t.Fatalf("query state mismatch: %+v", queried)
	}
	cancel()
	select {
	case err := <-done:
		exited = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown blocked")
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatalf("socket remains: %v", err)
	}
}

// A subscriber sees the changes of a headless session as a chain of lines,
// and the reply of each do carries the rev of the state it describes.
//
//testpolicy:realtime Real headless GPU workers and control socket streams use bounded I/O waits.
func TestHeadlessSubscribe(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	cfg := config.Defaults()
	cfg.Terminal.Command = []string{os.Args[0], spawnClientArg}
	scenes := make(chan []domain.Scene, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Backend: "headless", NoXwayland: true, PlanOverrides: noTerminal(), Config: cfg, Sizes: [][2]int{{640, 480}}, testScenes: scenes})
	}()
	exited := false
	t.Cleanup(func() {
		cancel()
		if !exited {
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("Run did not stop")
			}
		}
	})
	select {
	case <-scenes:
	case err := <-done:
		exited = true
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "vulkan") {
			t.Skipf("Vulkan unavailable: %v", err)
		}
		t.Fatalf("app exited: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("initial scene missing")
	}
	paths, err := filepath.Glob(filepath.Join(runtime, "neferwl", "sessions", "*", "control.sock"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("control paths: %v %v", paths, err)
	}
	dial := func() (net.Conn, *json.Decoder, *json.Encoder) {
		t.Helper()
		conn, err := net.Dial("unix", paths[0])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return conn, json.NewDecoder(conn), json.NewEncoder(conn)
	}
	_, sdec, senc := dial()
	if err := senc.Encode(map[string]any{"id": 1, "op": "subscribe"}); err != nil {
		t.Fatal(err)
	}
	var ack map[string]json.RawMessage
	if err := sdec.Decode(&ack); err != nil || string(ack["ok"]) != "true" {
		t.Fatalf("ack %v %v", ack, err)
	}
	type line struct {
		Event   string          `json:"event"`
		Rev     uint64          `json:"rev"`
		Prev    uint64          `json:"prev"`
		Reset   bool            `json:"reset"`
		Changed []string        `json:"changed"`
		State   statewire.State `json:"state"`
	}
	var last line
	next := func() line {
		t.Helper()
		var l line
		if err := sdec.Decode(&l); err != nil {
			t.Fatal(err)
		}
		if l.Event != "state" {
			t.Fatalf("event %q", l.Event)
		}
		if last.Rev == 0 {
			if !l.Reset {
				t.Fatalf("first line is not a reset: %+v", l)
			}
		} else if l.Reset || l.Prev != last.Rev || l.Rev <= l.Prev {
			t.Fatalf("chain broken: previous rev %d, line rev %d prev %d reset %v", last.Rev, l.Rev, l.Prev, l.Reset)
		}
		last = l
		return l
	}
	// Core publishes once before its first output, and the server may still
	// hold that empty state when the scene is out: follow the stream to the
	// output. The connection deadline bounds the wait.
	first := next()
	for len(first.State.Outputs) == 0 {
		first = next()
	}
	if len(first.State.Outputs) != 1 {
		t.Fatalf("first state with outputs: %+v", first.State)
	}

	_, ddec, denc := dial()
	var replied statewire.State
	do := func(id int, action string) uint64 {
		t.Helper()
		if err := denc.Encode(map[string]any{"id": id, "op": "do", "action": action}); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			OK    bool            `json:"ok"`
			Rev   uint64          `json:"rev"`
			State statewire.State `json:"state"`
		}
		if err := ddec.Decode(&reply); err != nil || !reply.OK || reply.Rev == 0 {
			t.Fatalf("do %s: %+v %v", action, reply, err)
		}
		replied = reply.State
		return reply.Rev
	}
	// reach reads the stream until the reply's rev is shown or passed.
	var changed []string
	var window *statewire.Window
	reach := func(rev uint64) {
		t.Helper()
		for last.Rev < rev {
			l := next()
			changed = append(changed, l.Changed...)
			for i := range l.State.Windows {
				if len(l.State.Windows[i].Marks) > 0 || window == nil {
					window = &l.State.Windows[i]
				}
			}
		}
	}
	reach(do(10, "spawn-terminal"))
	if window == nil {
		// The window maps after the spawn replies: follow the stream to it.
		for window == nil {
			l := next()
			if len(l.State.Windows) > 0 {
				window = &l.State.Windows[0]
			}
		}
	}
	reach(do(11, "mark agent"))
	changed = nil
	reach(do(12, "move-window-to-workspace 2"))
	moved := false
	for _, name := range changed {
		moved = moved || name == "workspace"
	}
	if !moved {
		t.Fatalf("no line named a workspace change: %v", changed)
	}
	var seen *statewire.Window
	for i := range last.State.Windows {
		if last.State.Windows[i].ID == window.ID {
			seen = &last.State.Windows[i]
		}
	}
	if seen == nil || seen.Workspace != 2 {
		t.Fatalf("window after the move: %+v", seen)
	}
	// The stream shows the window as the last reply described it: its marks
	// and its place in the layout.
	var want *statewire.Window
	for i := range replied.Windows {
		if replied.Windows[i].ID == window.ID {
			want = &replied.Windows[i]
		}
	}
	if want == nil || !slices.Contains(want.Marks, "agent") || want.Column == 0 || want.Row == 0 {
		t.Fatalf("window in the last reply: %+v", want)
	}
	if !slices.Contains(seen.Marks, "agent") || seen.Column != want.Column || seen.Row != want.Row {
		t.Fatalf("stream window marks %v cell %d,%d; reply marks %v cell %d,%d", seen.Marks, seen.Column, seen.Row, want.Marks, want.Column, want.Row)
	}
	cancel()
	select {
	case err := <-done:
		exited = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown blocked")
	}
}
