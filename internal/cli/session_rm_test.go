package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/adapters/sessiondir"
	"github.com/bnema/neferwl/internal/domain"
)

func TestSessionRemove(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	d, err := sessiondir.Create(runtime, "remove")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	path := filepath.Join(d.Path(), "control.sock")
	if err := d.WriteMeta(sessiondir.Meta{ID: "remove", Control: path}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	result := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer func() { _ = conn.Close() }()
		var req map[string]any
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			result <- err
			return
		}
		if req["action"] != "quit" || req["wait"] != "committed" {
			result <- os.ErrInvalid
			return
		}
		if err := json.NewEncoder(conn).Encode(map[string]any{"id": req["id"], "ok": true}); err != nil {
			result <- err
			return
		}
		result <- d.Close()
	}()
	code, _, stderr := execute(t, "session", "rm", "remove")
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if code != 0 || stderr != "" {
		t.Fatalf("%d %s", code, stderr)
	}
	if _, err := os.Stat(d.Path()); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestSessionRemoveReset(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "held", args: []string{"-timeout", "200ms", "s"}, wantErr: context.DeadlineExceeded},
		{name: "stale", args: []string{"s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", runtime)
			dir := filepath.Join(sessiondir.Root(runtime), "s")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Close() }()
			fd := int(lock.Fd())
			if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "ctl")
			meta, err := json.Marshal(sessiondir.Meta{ID: "s", Control: path})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0600); err != nil {
				t.Fatal(err)
			}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			reset := make(chan error, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					reset <- err
					return
				}
				// Close with unread request bytes to reset the stream. For the
				// stale case, release only the lock, leaving the directory behind.
				var first [1]byte
				_, err = conn.Read(first[:])
				if err == nil && tc.wantErr == nil {
					err = syscall.Flock(fd, syscall.LOCK_UN)
				}
				reset <- errors.Join(err, conn.Close())
			}()

			err = sessionRemove(t.Context(), Env{}, tc.args)
			// Unblock Accept if rm returned before it dialed.
			if closeErr := listener.Close(); closeErr != nil {
				t.Error(closeErr)
			}
			if resetErr := <-reset; resetErr != nil {
				t.Fatalf("resetting the control socket: %v (rm: %v)", resetErr, err)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("session rm: %v, want %v", err, tc.wantErr)
			}
			_, statErr := os.Stat(dir)
			if tc.wantErr == nil && !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("stale directory should be gone, stat error: %v", statErr)
			}
			if tc.wantErr != nil && statErr != nil {
				t.Fatalf("live directory should remain: %v", statErr)
			}
		})
	}
}

//testpolicy:realtime Blocking flock cancellation is tested against a real lifetime lock.
func TestSessionLockTimeout(t *testing.T) {
	runtime := t.TempDir()
	d, err := sessiondir.Create(runtime, "held")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(d.Path(), "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := waitSessionLock(ctx, lock); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}
func TestTerminateSessionSafety(t *testing.T) {
	for _, pid := range []int{0, 1, os.Getpid()} {
		if err := terminateSession(sessiondir.Meta{PID: pid}); err == nil {
			t.Fatal(pid)
		}
	}
}

func TestRefuseDesktopRemoval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		meta    sessiondir.Meta
		refused bool
	}{
		{"desktop id", sessiondir.Meta{ID: domain.DesktopSessionID}, true},
		{"desktop kind under another id", sessiondir.Meta{ID: "x", Kind: "desktop"}, true},
		{"desktop id and kind", sessiondir.Meta{ID: "desktop", Kind: "desktop", PID: 123}, true},
		{"ephemeral", sessiondir.Meta{ID: "a", Profile: "ephemeral"}, false},
		{"persistent", sessiondir.Meta{ID: "b", Profile: "persistent"}, false},
		{"old meta without kind", sessiondir.Meta{ID: "c"}, false},
		{"unknown kind", sessiondir.Meta{ID: "d", Kind: "bogus"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseDesktopRemoval(tc.meta)
			if (err != nil) != tc.refused || tc.refused && !errors.Is(err, errDesktopSession) {
				t.Fatalf("err = %v, want refused %v", err, tc.refused)
			}
		})
	}
}

// `session rm desktop` is refused before it dials the control socket or looks
// at the process: nothing is sent, the lock is untouched, and no signal can
// follow.
func TestSessionRemoveRefusesDesktop(t *testing.T) {
	// The session's process is another one, alive and running this very
	// executable: terminateSession would signal it if the refusal came late.
	child := exec.Command(os.Args[0], "-test.run=^TestSessionHelperProcess$")
	child.Env = append(os.Environ(), "NEFERWL_TEST_SESSION_CHILD=hold")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	childPID := child.Process.Pid
	reaped := false
	defer func() {
		if !reaped {
			_ = stdin.Close()
			_ = child.Wait()
		}
	}()
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	d, err := sessiondir.Create(runtime, domain.DesktopSessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	path := filepath.Join(d.Path(), "control.sock")
	if err := d.WriteMeta(sessiondir.Meta{ID: "desktop", Kind: "desktop", Control: path, PID: childPID}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			connected <- conn
		}
		close(connected)
	}()
	terms := make(chan os.Signal, 1)
	signal.Notify(terms, syscall.SIGTERM)
	defer signal.Stop(terms)

	for _, args := range [][]string{{"session", "rm", "desktop"}, {"session", "rm", "--timeout", "1s", "desktop"}} {
		code, _, stderr := execute(t, args...)
		if code == 0 || !strings.Contains(stderr, "desktop session is not removable") {
			t.Fatalf("%v: %d %q", args, code, stderr)
		}
	}
	// The same refusal when only the meta says desktop.
	other, err := sessiondir.Create(runtime, "nested")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if err := other.WriteMeta(sessiondir.Meta{ID: "nested", Kind: "desktop", Control: filepath.Join(other.Path(), "none.sock"), PID: childPID}); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := execute(t, "session", "rm", "nested"); code == 0 || !strings.Contains(stderr, "desktop session is not removable") {
		t.Fatalf("%d %q", code, stderr)
	}

	// No request reached the control socket and no signal was raised.
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if conn, ok := <-connected; ok {
		_ = conn.Close()
		t.Fatal("the control socket was dialed")
	}
	select {
	case sig := <-terms:
		t.Fatalf("signal %v sent", sig)
	default:
	}
	// The process is still alive, and it was never sent a signal: it ends by
	// its own stdin closing, not by SIGTERM (exit status 11).
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("the session process is gone: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	reaped = true
	if err := child.Wait(); err != nil {
		t.Fatalf("the session process was signalled: %v", err)
	}
	// The session is still registered and live.
	metas, err := sessiondir.List(runtime)
	if err != nil || len(metas) != 2 {
		t.Fatalf("%+v %v", metas, err)
	}
}
