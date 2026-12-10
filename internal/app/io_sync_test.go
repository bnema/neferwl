package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bnema.dev/wlturbo"

	"golang.org/x/sys/unix"
)

func msUntil(end time.Time) int { return int(time.Until(end).Milliseconds()) }

// fileChangesWithin observes real filesystem publication, including atomic
// replacement. Install the watch before checking the file to avoid losing a
// publication. The returned wait reports false once budget has passed since
// the call (zero means 10 s per wait).
func fileChangesWithin(t *testing.T, dir string, budget time.Duration) func() bool {
	t.Helper()
	end := time.Now().Add(budget)
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO|unix.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		t.Helper()
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			ms := 10000
			if budget > 0 {
				ms = msUntil(end)
				if ms <= 0 {
					return false
				}
			}
			n, err := unix.Poll(fds, ms)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				return false
			}
			var buf [16384]byte
			if _, err := unix.Read(fd, buf[:]); err != nil && !errors.Is(err, unix.EAGAIN) {
				t.Fatal(err)
			}
			return true
		}
	}
}

// reapChildrenOnCleanup kills, when the test ends, the processes this test
// binary started (the launcher's detached terminals) whose environment points
// at runtimeDir, and waits for each to exit. A terminal outlives its session
// and would otherwise keep writing into the test's temporary directories.
// Only direct children are covered: a terminal's shell sees its pty hang up
// and exits on its own. Call it after creating the directories it must run
// before, and before startHeadless, whose join must run first.
func reapChildrenOnCleanup(t *testing.T, runtimeDir string) {
	t.Helper()
	want := []byte("XDG_RUNTIME_DIR=" + runtimeDir + "\x00")
	t.Cleanup(func() {
		ents, err := os.ReadDir("/proc")
		if err != nil {
			t.Errorf("reap terminals: %v", err)
			return
		}
		parent := "PPid:\t" + strconv.Itoa(os.Getpid()) + "\n"
		for _, e := range ents {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || !isOurs(e.Name(), parent, want) {
				continue
			}
			// Hold the process, then check it again: the pid could have been
			// reaped and reused by an unrelated process in between.
			fd, err := unix.PidfdOpen(pid, 0)
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			if err != nil {
				t.Errorf("reap terminals: pidfd %d: %v", pid, err)
				continue
			}
			if err := reapIfOurs(fd, e.Name(), parent, want); err != nil {
				t.Errorf("reap terminal %d: %v", pid, err)
			}
			_ = unix.Close(fd)
		}
	})
}

// isOurs reports whether pid is a child of this process with the wanted
// environment entry; false once it is gone.
func isOurs(pid, parent string, want []byte) bool {
	status, err := os.ReadFile("/proc/" + pid + "/status")
	if err != nil || !strings.Contains(string(status), parent) {
		return false
	}
	env, err := os.ReadFile("/proc/" + pid + "/environ")
	return err == nil && bytes.Contains(append([]byte{0}, env...), append([]byte{0}, want...))
}

// reapIfOurs kills the process held by pidfd when it is still ours (see
// isOurs), and waits up to 5 s for it to exit.
func reapIfOurs(pidfd int, pid, parent string, want []byte) error {
	if !isOurs(pid, parent, want) {
		return nil
	}
	if err := unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	// A pidfd turns readable when the process exits.
	ready, err := pollUntil(5*time.Second, pidfd)
	if err != nil {
		return err
	}
	if ready != pidfd {
		return errors.New("still running 5 s after SIGKILL")
	}
	return nil
}

// pollUntil waits until one of fds is readable and returns it, or returns -1
// once d has passed. One timerfd holds the deadline, so an interrupted poll
// resumes without extending it.
func pollUntil(d time.Duration, fds ...int) (int, error) {
	tfd, err := unix.TimerfdCreate(unix.CLOCK_MONOTONIC, unix.TFD_CLOEXEC)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(tfd) }()
	spec := unix.ItimerSpec{Value: unix.NsecToTimespec(d.Nanoseconds())}
	if err := unix.TimerfdSettime(tfd, 0, &spec, nil); err != nil {
		return -1, err
	}
	pfds := []unix.PollFd{{Fd: int32(tfd), Events: unix.POLLIN}}
	for _, fd := range fds {
		pfds = append(pfds, unix.PollFd{Fd: int32(fd), Events: unix.POLLIN})
	}
	for {
		_, err := unix.Poll(pfds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return -1, err
		}
		for _, p := range pfds[1:] {
			if p.Revents != 0 {
				return int(p.Fd), nil
			}
		}
		return -1, nil // the deadline
	}
}

// headless is a session started by startHeadless.
type headless struct {
	// done receives Run's result once, for the readiness helpers.
	done     chan error
	finished chan struct{} // closed when Run returned
	exited   int           // eventfd readable once Run returned
	err      error         // Run's result, set before finished closes
	cancel   context.CancelFunc
	stopped  bool
	stopErr  error
}

// startHeadless runs a session and joins it when the test ends, on every
// path, after cancelling it. Register reapChildrenOnCleanup first.
func startHeadless(t *testing.T, opts Options) *headless {
	t.Helper()
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &headless{done: make(chan error, 1), finished: make(chan struct{}), exited: efd, cancel: cancel}
	go func() {
		h.err = Run(ctx, opts)
		close(h.finished)
		_, _ = unix.Write(efd, []byte{1, 0, 0, 0, 0, 0, 0, 0})
		h.done <- h.err
	}()
	t.Cleanup(func() {
		err := h.stop()
		// A join timeout always fails: workers may still touch the test's
		// directories. Run's own error was reported by the test already.
		if errors.Is(err, errSessionStuck) || err != nil && !t.Failed() && !t.Skipped() {
			t.Error(err)
		}
		if !errors.Is(err, errSessionStuck) {
			_ = unix.Close(efd)
		}
	})
	return h
}

var errSessionStuck = errors.New("session did not stop within 15 s")

// stop cancels the session and returns Run's result, or errSessionStuck when
// it does not return within 15 s. Later calls return the same result.
//
//testpolicy:realtime joins a real headless session's workers
func (h *headless) stop() error {
	if h.stopped {
		return h.stopErr
	}
	h.stopped = true
	h.cancel()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-h.finished:
		h.stopErr = h.err
	case <-timer.C:
		h.stopErr = errSessionStuck
	}
	return h.stopErr
}

// awaitPublished waits until ready holds for the files in dir, checking again
// after each change in dir, for at most 10 s overall. A session that ends
// meanwhile fails the wait at once, as its cause.
func awaitPublished(t *testing.T, h *headless, dir, what string, ready func() bool) {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO|unix.IN_CREATE); err != nil {
		t.Fatal(err)
	}
	tfd, err := unix.TimerfdCreate(unix.CLOCK_MONOTONIC, unix.TFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(tfd) }()
	spec := unix.ItimerSpec{Value: unix.NsecToTimespec((10 * time.Second).Nanoseconds())}
	if err := unix.TimerfdSettime(tfd, 0, &spec, nil); err != nil {
		t.Fatal(err)
	}
	pfds := []unix.PollFd{{Fd: int32(tfd), Events: unix.POLLIN}, {Fd: int32(h.exited), Events: unix.POLLIN}, {Fd: int32(fd), Events: unix.POLLIN}}
	for !ready() {
		if _, err := unix.Poll(pfds, -1); errors.Is(err, unix.EINTR) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		switch {
		case pfds[1].Revents != 0:
			<-h.finished
			t.Fatalf("%s: session ended first: %v", what, h.err)
		case pfds[0].Revents != 0:
			t.Fatalf("%s: not published in %s within 10 s", what, dir)
		}
		var buf [16384]byte
		if _, err := unix.Read(fd, buf[:]); err != nil && !errors.Is(err, unix.EAGAIN) {
			t.Fatal(err)
		}
	}
}

// waitProcessOutputUntil waits for new process output; false once timeout fires.
func waitProcessOutputUntil(b *lockedBuffer, timeout <-chan time.Time) bool {
	select {
	case <-b.changed:
		return true
	case <-timeout:
		return false
	}
}

// dispatchUntil dispatches wire events on c until ready, bounded by one timer that closes
// the connection; detail describes the state on timeout.
//
//testpolicy:realtime blocking Dispatch on the real Wayland socket against the headless compositor; the bounding timer closes the connection
func dispatchUntil(t *testing.T, c *wlturbo.Display, d time.Duration, detail func() string, ready func() bool) {
	t.Helper()
	var expired atomic.Bool
	timer := time.AfterFunc(d, func() { expired.Store(true); _ = c.Close() })
	defer timer.Stop()
	for !ready() {
		if err := c.Dispatch(); err != nil {
			if expired.Load() {
				t.Fatalf("timed out after %v: %s", d, detail())
			}
			t.Fatal(err)
		}
	}
}
