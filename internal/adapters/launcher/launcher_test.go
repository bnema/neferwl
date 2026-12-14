package launcher

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
)

func TestChildEnv(t *testing.T) {
	got := ChildEnv([]string{"TERM=x", "DISPLAY=:0", "WAYLAND_SOCKET=4", "WAYLAND_DISPLAY=old", "HOME=/home/me", "PATH=/bin", "LC_ALL=C", "XDG_RUNTIME_DIR=old", "XCURSOR_THEME=Adwaita", "XCURSOR_PATH=/icons", "SECRET=bad", "NOTIFY_SOCKET=/tmp/notify", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/me/bus"}, "wayland-7", "/run/me", 24)
	want := []string{"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/me/bus", "HOME=/home/me", "LC_ALL=C", "PATH=/bin", "WAYLAND_DISPLAY=wayland-7", "XCURSOR_PATH=/icons", "XCURSOR_SIZE=24", "XCURSOR_THEME=Adwaita", "XDG_CURRENT_DESKTOP=neferwl", "XDG_RUNTIME_DIR=/run/me", "XDG_SESSION_TYPE=wayland"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	// The compositor's cursor size wins over the inherited one, valid or not.
	for _, size := range []string{"", "32", "abc", "1000"} {
		env := ChildEnv([]string{"XCURSOR_SIZE=" + size}, "w", "/r", 48)
		if !slices.Contains(env, "XCURSOR_SIZE=48") {
			t.Errorf("XCURSOR_SIZE=%q: %v", size, env)
		}
	}
}

//testpolicy:realtime real spawned processes record their environment in files
func TestRun(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "result")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	reqs := make(chan domain.SpawnRequest, 3)
	go func() {
		done <- New([]string{"PATH=/bin", "FILE=" + file}, nil, logging.For(ctx, "launcher")).Run(ctx, reqs)
	}()
	reqs <- domain.SpawnRequest{}
	reqs <- domain.SpawnRequest{Argv: []string{"nonexistent-neferwl-binary"}}
	// Env adds to the child environment (slot tokens).
	reqs <- domain.SpawnRequest{Argv: []string{"sh", "-c", "echo ok$NEFERWL_SLOT > $FILE"}, Env: []string{"NEFERWL_SLOT=7"}}
	deadline := time.After(3 * time.Second)
	for {
		data, err := os.ReadFile(file)
		if err == nil {
			if string(data) != "ok7\n" {
				t.Fatalf("output: %q", data)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("child did not write")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("launcher did not stop")
	}
}

//testpolicy:realtime real spawned processes record their environment in files
func TestChildPath(t *testing.T) {
	dir := t.TempDir()
	name := "neferwl-child-only-script"
	result := filepath.Join(dir, "result")
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nprintf ok > \"$1\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqs := make(chan domain.SpawnRequest, 1)
	done := make(chan error, 1)
	go func() { done <- New([]string{"PATH=" + dir}, nil, logging.For(ctx, "launcher")).Run(ctx, reqs) }()
	reqs <- domain.SpawnRequest{Argv: []string{name, result}}
	deadline := time.After(3 * time.Second)
	for {
		if data, err := os.ReadFile(result); err == nil {
			if string(data) != "ok" {
				t.Fatalf("result: %q", data)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("child not started")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case discardedErr := <-done:
		_ = discardedErr
	case <-time.After(time.Second):
		t.Fatal("launcher hung")
	}
}

// A failing child is a warning (a bind whose command fails must be visible
// at the default level); a clean exit or a death by signal stays at debug.
func TestLogExit(t *testing.T) {
	for _, tc := range []struct {
		name, script, level string
		code                int
	}{
		{name: "failure", script: "exit 3", level: "warn", code: 3},
		{name: "success", script: "exit 0", level: "debug"},
		{name: "signal", script: "kill -TERM $$", level: "debug"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &out}).WithField("component", "launcher")
			cmd := exec.Command("/bin/sh", "-c", tc.script)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			(&Launcher{log: log}).logExit("sh", cmd)
			got := out.String()
			if !strings.Contains(got, `"level":"`+tc.level+`"`) || !strings.Contains(got, `"binary":"sh"`) || !strings.Contains(got, `"component":"launcher"`) {
				t.Fatalf("log: %s", got)
			}
			if tc.code != 0 && !strings.Contains(got, `"exit_code":3`) {
				t.Fatalf("exit code missing: %s", got)
			}
		})
	}
}
