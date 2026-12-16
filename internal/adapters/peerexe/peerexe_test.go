package peerexe

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// The real lookup, against a socket whose peer is this process.
func TestPidfdSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fds[0]) }()
	defer func() { _ = unix.Close(fds[1]) }()
	pidfd, err := Pidfd(fds[0])
	if errors.Is(err, ErrNoPidfd) {
		t.Skip("kernel without SO_PEERPIDFD")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pidfd.Close() }()
	exe, pid, err := ExeFileOfPidfd(int(pidfd.Fd()))
	runtime.KeepAlive(pidfd)
	if err != nil {
		t.Fatal(err)
	}
	if exe.Path != self || pid != os.Getpid() {
		t.Fatalf("ExeFileOfPidfd = %q, %d; want %q, %d", exe.Path, pid, self, os.Getpid())
	}
}

// Open of the own pid names the own executable.
func TestOpenSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidfd, err := Open(os.Getpid())
	if err != nil {
		t.Skip("pidfd_open: ", err)
	}
	defer func() { _ = pidfd.Close() }()
	exe, pid, err := ExeFileOfPidfd(int(pidfd.Fd()))
	runtime.KeepAlive(pidfd)
	if err != nil {
		t.Fatal(err)
	}
	if exe.Path != self || pid != os.Getpid() {
		t.Fatalf("ExeFileOfPidfd = %q, %d; want %q, %d", exe.Path, pid, self, os.Getpid())
	}
}

func TestOpenMissingProcess(t *testing.T) {
	// Pids above the kernel's pid_max do not exist.
	if f, err := Open(1 << 30); err == nil {
		_ = f.Close()
		t.Fatal("Open of a missing pid succeeded")
	}
}

// The lookup names the file of the own process the way os.Executable and
// a stat of it do.
func TestExeFileOfPidfdSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	pidfd, err := Open(os.Getpid())
	if err != nil {
		t.Skip("pidfd_open: ", err)
	}
	defer func() { _ = pidfd.Close() }()
	got, pid, err := ExeFileOfPidfd(int(pidfd.Fd()))
	runtime.KeepAlive(pidfd)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != self || pid != os.Getpid() || got.Dev != uint64(st.Dev) || got.Ino != uint64(st.Ino) || got.Ino == 0 {
		t.Fatalf("ExeFileOfPidfd = %+v, %d; want %q dev %d ino %d", got, pid, self, st.Dev, st.Ino)
	}
}

// A deleted executable and an exited peer are refused.
func TestExeFileOfPidfdDeletedAndExited(t *testing.T) {
	path := filepath.Join(t.TempDir(), "child")
	src, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Skip("no /bin/sh")
	}
	if err := os.WriteFile(path, src, 0o755); err != nil {
		t.Fatal(err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdinW.Close() }()
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdoutR.Close() }()
	proc, err := os.StartProcess(path, []string{path, "-c", "echo ready; read _"}, &os.ProcAttr{Files: []*os.File{stdinR, stdoutW, nil}})
	_ = stdinR.Close()
	_ = stdoutW.Close()
	if err != nil {
		t.Skip("cannot run a copy of sh: ", err)
	}
	defer func() { _ = proc.Kill(); _, _ = proc.Wait() }()
	pidfd, err := unix.PidfdOpen(proc.Pid, 0)
	if err != nil {
		t.Skip("pidfd_open: ", err)
	}
	defer func() { _ = unix.Close(pidfd) }()
	line := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(stdoutR, line); err != nil || string(line) != "ready\n" {
		t.Skipf("copied sh did not start: %q, %v", line, err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	got, _, err := ExeFileOfPidfd(pidfd)
	if err != nil || got.Path != path || got.Dev != uint64(st.Dev) || got.Ino != uint64(st.Ino) {
		t.Fatalf("running copy = %+v, %v; want %q dev %d ino %d", got, err, path, st.Dev, st.Ino)
	}
	_ = os.Remove(path)
	if _, _, err := ExeFileOfPidfd(pidfd); !errors.Is(err, ErrExeDeleted) {
		t.Fatalf("deleted executable not refused: %v", err)
	}
	_ = proc.Kill()
	_, _ = proc.Wait()
	if got, _, err := ExeFileOfPidfd(pidfd); err == nil {
		t.Fatalf("exited peer resolved to %+v", got)
	}
}
