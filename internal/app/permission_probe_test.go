//go:build permprobe

package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/config"
)

// TestPermissionProbeDiagnostic reports observed denials from installed tools.
// A denial can make a tool exit before it attempts other privileged requests.
//
//testpolicy:realtime bounds real Wayland and external process I/O
func TestPermissionProbeDiagnostic(t *testing.T) {
	runtime, home := t.TempDir(), t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("NEFERWL_STATE", "")
	t.Setenv("NEFERWL_SLOT", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	const display = "wayland-1"
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "XDG_RUNTIME_DIR=" + runtime, "WAYLAND_DISPLAY=" + display}
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(zerowrap.WithCtx(context.Background(), zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: logs})))
	done := make(chan error, 1)
	opts := Options{Backend: "headless", NoXwayland: true, PlanOverrides: noTerminal(), Config: config.Defaults(),
		Sizes: [][2]int{{320, 240}}, permissionsPath: writePermissions(t, ""), permissionsOwner: uint32(os.Getuid())}
	go func() { done <- Run(ctx, opts) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("session did not stop")
		}
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	socket := filepath.Join(runtime, display)
	wait := fileChangesWithin(t, runtime, 5*time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if !wait() {
			t.Fatal("no Wayland socket")
		}
	}

	c, err := wlturbo.Connect(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	target := mapPointerTarget(t, c)
	dispatchUntil(t, c, 5*time.Second, func() string { return "probe window not focused" }, func() bool { return target.focused })
	// The sole toplevel in this fresh session is window 1, mapping 1.
	const toplevel = "neferwl-1-1"

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(l.Addr().String())
	_ = l.Close()
	if err != nil {
		t.Fatal(err)
	}

	grim := permissionProbeExe(t, "grim")
	helpCtx, stopHelp := context.WithTimeout(ctx, 2*time.Second)
	help := exec.CommandContext(helpCtx, grim, "-h")
	help.Env = env
	usage, err := help.CombinedOutput()
	stopHelp()
	if err != nil && len(usage) == 0 {
		t.Fatalf("grim -h: %v", err)
	}

	var table strings.Builder
	table.WriteString("tool\tresolved exe\toutcome\tcaps denied\n")
	probe := func(label, exe string, longRunning bool, args ...string) {
		before := len(logs.String())
		outcome, timedOut := runPermissionProbe(t, ctx, env, exe, args...)
		var caps []string
		for _, line := range strings.Split(logs.String()[before:], "\n") {
			var entry struct{ Level, Message, Exe, Cap string }
			if json.Unmarshal([]byte(line), &entry) == nil && entry.Level == "info" && entry.Message == "permission denied" {
				t.Log(line)
				if entry.Exe == exe {
					caps = append(caps, entry.Cap)
				}
			}
		}
		slices.Sort(caps)
		denied := strings.Join(slices.Compact(caps), ",")
		if denied == "" {
			denied = "(none)"
			if timedOut && !longRunning {
				t.Errorf("%s: %s timed out without a recorded permission denial", label, exe)
			} else {
				t.Errorf("%s: no permission denial for %s (%s)", label, exe, outcome)
			}
		}
		table.WriteString(label + "\t" + exe + "\t" + outcome + "\t" + denied + "\n")
	}
	probe("grim", grim, false, filepath.Join(home, "x.png"))
	if strings.Contains(string(usage), "-T <") {
		probe("grim -T", grim, false, "-T", toplevel, filepath.Join(home, "window.png"))
	} else {
		t.Log("grim -T unsupported")
	}
	probe("nefercap screenshot", permissionProbeExe(t, "nefercap"), false, "screenshot", "-file", filepath.Join(home, "nefercap.png"))
	probe("wayvnc", permissionProbeExe(t, "wayvnc"), false, "-L", "info", "-S", filepath.Join(runtime, "wayvncctl"), "127.0.0.1", port)
	probe("wtype", permissionProbeExe(t, "wtype"), false, "a")
	probe("wl-copy", permissionProbeExe(t, "wl-copy"), true, "--foreground", "permission probe")
	probe("wl-paste --watch", permissionProbeExe(t, "wl-paste"), true, "--watch", "true")
	t.Logf("\n%s", table.String())
}

func permissionProbeExe(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	p, err = filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

//testpolicy:realtime bounds a real external probe and stops wayvnc once listening
func runPermissionProbe(t *testing.T, parent context.Context, env []string, exe string, args ...string) (outcome string, timedOut bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = env
	cmd.WaitDelay = time.Second
	out := &lockedBuffer{changed: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stoppedAfterListening := false
	for {
		if !stoppedAfterListening && filepath.Base(exe) == "wayvnc" && ctx.Err() == nil && strings.Contains(out.String(), "Listening") {
			stoppedAfterListening = true
			cancel()
		}
		select {
		case err := <-done:
			outcome = "exited successfully"
			var exit *exec.ExitError
			switch {
			case stoppedAfterListening && errors.Is(ctx.Err(), context.Canceled):
				outcome = "stopped after Listening"
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				outcome, timedOut = "timed out", true
			case ctx.Err() != nil:
				outcome = "canceled"
			case errors.As(err, &exit):
				outcome = exit.Error()
			case err != nil:
				outcome = "wait failed"
				t.Errorf("%s: %v", exe, err)
			}
			t.Logf("%s %v: %s (%v)\n%s", exe, args, outcome, err, out.String())
			return outcome, timedOut
		case <-out.changed:
		}
	}
}
