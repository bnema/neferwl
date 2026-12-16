package controlallow

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"github.com/stretchr/testify/mock"
	"golang.org/x/sys/unix"
)

// logBuf is a locked bytes.Buffer, a real io.Writer.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func testLog(out *logBuf) zerowrap.Logger {
	return zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: out}).WithField("component", "controlallow")
}

// uid owns every file the tests create, standing in for root.
var uid = uint32(os.Getuid())

func newTestStore(path string, log zerowrap.Logger) *Store { return NewStoreOwnedBy(path, uid, log) }

// peer is a peer running the file at exe, with that file's identity when it
// exists.
func peer(exe string) ports.ControlPeer {
	p := ports.ControlPeer{PID: 1, Exe: exe}
	if dev, ino, err := identity(exe); err == nil {
		p.Dev, p.Ino = dev, ino
	}
	return p
}

func identity(path string) (dev, ino uint64, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return uint64(st.Dev), st.Ino, nil //nolint:unconvert // Dev is not uint64 on every arch
}

// realExe creates an executable file named name in dir and returns its path.
func realExe(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	mustWrite(t, path, "#!/bin/sh\n", 0o755)
	return path
}

func mustWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // umask
		t.Fatal(err)
	}
}

func TestStoreMissingFileGrantsNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "control-allow")
	var out logBuf
	s := newTestStore(path, testLog(&out))
	if got := s.Caps(peer("/usr/bin/neferwl")); got != 0 {
		t.Fatalf("caps = %v", got)
	}
	log := out.String()
	if !strings.Contains(log, `"level":"info"`) || !strings.Contains(log, "control allowlist file missing") || !strings.Contains(log, `"component":"controlallow"`) {
		t.Fatalf("log = %s", log)
	}
	// A missing holding directory is a missing file too.
	s = newTestStore(filepath.Join(dir, "sub", "control-allow"), testLog(&out))
	if s.Caps(peer("/usr/bin/neferwl")) != 0 {
		t.Fatal("missing directory grants")
	}
}

func TestStoreStartupLoads(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "control-allow")
	mustWrite(t, path, exe+" read,act\n", 0o644)
	var out logBuf
	s := newTestStore(path, testLog(&out))
	if got := s.Caps(peer(exe)); got != domain.CapRead|domain.CapAct {
		t.Fatalf("caps = %v", got)
	}
	if !strings.Contains(out.String(), "control allowlist loaded") {
		t.Fatalf("log = %s", out.String())
	}
	bad := filepath.Join(filepath.Dir(path), "bad")
	mustWrite(t, bad, "/usr/bin/a read\n\n/usr/bin/b nope\n", 0o644)
	out = logBuf{}
	s = newTestStore(bad, testLog(&out))
	if s.Caps(peer("/usr/bin/a")) != 0 {
		t.Fatal("invalid file must grant nothing, valid lines included")
	}
	if log := out.String(); !strings.Contains(log, `"level":"error"`) || !strings.Contains(log, `"line":3`) {
		t.Fatalf("log = %s", log)
	}
}

func TestStoreUnknownExeGrantsNothing(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "control-allow")
	mustWrite(t, path, exe+" admin\n", 0o644)
	s := newTestStore(path, testLog(&logBuf{}))
	listed := peer(exe)
	withErr := listed
	withErr.ExeErr = errors.New("proc gone")
	for name, p := range map[string]ports.ControlPeer{
		"exe error":         withErr,
		"exe error no path": {PID: 1, ExeErr: errors.New("no pidfd")},
		"empty exe":         {PID: 1},
		"relative exe":      {PID: 1, Exe: "neferwl"},
		"unlisted":          peer(realExe(t, dir, "other")),
	} {
		if got := s.Caps(p); got != 0 {
			t.Errorf("%s: caps = %v", name, got)
		}
	}
	if got := s.Caps(listed); got != domain.CapAdmin {
		t.Fatalf("listed: caps = %v", got)
	}
}

// watchReloads makes s signal every policy reload; call it before Run.
func watchReloads(s *Store) <-chan struct{} {
	ch := make(chan struct{}, 16)
	s.reloaded = ch
	return ch
}

// waitFor waits for reloads until cond holds, within one deadline.
//
//testpolicy:realtime inotify reloads and missing-directory retries require kernel I/O
func waitFor(t *testing.T, reloaded <-chan struct{}, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case <-reloaded:
		case <-deadline:
			t.Fatal("timeout: " + what)
		}
	}
}

func TestStoreReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "control-allow")
	s := newTestStore(path, testLog(&logBuf{}))
	reloaded := watchReloads(s)
	watches := newMockwatchInstaller(t)
	watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(unix.InotifyAddWatch).Once()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, watches) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
	}()
	write := func(content string) {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil { // atomic, as packages and editors do
			t.Fatal(err)
		}
	}
	caps := func(exe string) domain.Caps { return s.Caps(peer(exe)) }
	a, b, c, d := realExe(t, dir, "a"), realExe(t, dir, "b"), realExe(t, dir, "c"), realExe(t, dir, "d")

	write(a + " read\n")
	waitFor(t, reloaded, "first grant", func() bool { return caps(a) == domain.CapRead })
	write(a + " read,input\n" + b + " admin\n")
	waitFor(t, reloaded, "swap", func() bool { return caps(b) == domain.CapAdmin })
	if got := caps(a); got != domain.CapRead|domain.CapInput {
		t.Fatalf("a = %v", got)
	}
	// An invalid file after a valid one denies everything: the old policy is not kept.
	write(a + " read\n" + b + " bogus\n")
	waitFor(t, reloaded, "invalid", func() bool { return caps(a) == 0 })
	if caps(b) != 0 {
		t.Fatal("invalid file grants")
	}
	write(c + " act\n")
	waitFor(t, reloaded, "recovered", func() bool { return caps(c) == domain.CapAct })
	if caps(a) != 0 {
		t.Fatal("a survived the rewrite")
	}
	// In-place rewrite.
	if err := os.WriteFile(path, []byte(d+" read\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reloaded, "in place", func() bool { return caps(d) == domain.CapRead && caps(c) == 0 })
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reloaded, "removed", func() bool { return caps(d) == 0 })
}

//testpolicy:realtime inotify watch retry on a directory that appears later
func TestStoreWaitsForMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "etc", "neferwl")
	path := filepath.Join(dir, "control-allow")
	s := newTestStore(path, testLog(&logBuf{}))
	s.retryInterval = 20 * time.Millisecond
	reloaded := watchReloads(s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	attempted := make(chan error, 1)
	watches := newMockwatchInstaller(t)
	watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(func(fd int, dir string, mask uint32) (int, error) {
		wd, err := unix.InotifyAddWatch(fd, dir, mask)
		select {
		case attempted <- err:
		default:
		}
		return wd, err
	}).Once()
	watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(unix.InotifyAddWatch)
	go func() { done <- s.run(ctx, watches) }()
	defer func() { cancel(); discardedErr := <-done; _ = discardedErr }()
	select {
	case err := <-attempted:
		if !errors.Is(err, unix.ENOENT) {
			t.Fatalf("initial watch: %v, want ENOENT", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no initial watch attempt")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	other := realExe(t, dir, "other")
	if err := os.WriteFile(path, []byte(other+" read\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reloaded, "grant after mkdir", func() bool { return s.Caps(peer(other)) == domain.CapRead })
}

func TestStoreWatchFailureKeepsPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "control-allow")
	exe := realExe(t, dir, "a")
	mustWrite(t, path, exe+" read\n", 0o644)
	s := newTestStore(path, testLog(&logBuf{}))
	watches := newMockwatchInstaller(t)
	boom := errors.New("no inotify watches left")
	watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).Return(0, boom).Once()
	if err := s.run(context.Background(), watches); !errors.Is(err, boom) {
		t.Fatalf("run = %v", err)
	}
	if s.Caps(peer(exe)) != domain.CapRead {
		t.Fatal("policy lost")
	}
}

// Every way the file or its directories can be untrustworthy grants nothing.
func TestLoadRefusesUntrusted(t *testing.T) {
	good := func(t *testing.T) (dir, path string) {
		dir = filepath.Join(t.TempDir(), "neferwl")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(dir, "control-allow")
		mustWrite(t, path, "/usr/bin/a admin\n", 0o644)
		return dir, path
	}
	if p, err := load(func() string { _, p := good(t); return p }(), uid); err != nil || p.Caps("/usr/bin/a") != domain.CapAdmin {
		t.Fatalf("trusted file: %v", err)
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir, path string) string
		owner uint32
		want  string
	}{
		{"group writable file", func(t *testing.T, _, path string) string {
			mustWrite(t, path, "/usr/bin/a admin\n", 0o664)
			return path
		}, uid, "writable by group or others"},
		{"other writable file", func(t *testing.T, _, path string) string {
			mustWrite(t, path, "/usr/bin/a admin\n", 0o646)
			return path
		}, uid, "writable by group or others"},
		{"wrong owner", func(t *testing.T, _, path string) string { return path }, uid + 1, "owned by uid"},
		{"symlink file", func(t *testing.T, dir, path string) string {
			link := filepath.Join(dir, "link")
			if err := os.Symlink(path, link); err != nil {
				t.Fatal(err)
			}
			return link
		}, uid, "symbolic link"},
		{"fifo", func(t *testing.T, dir, _ string) string {
			p := filepath.Join(dir, "fifo")
			if err := unix.Mkfifo(p, 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		}, uid, "not a regular file"},
		{"group writable directory", func(t *testing.T, dir, path string) string {
			if err := os.Chmod(dir, 0o775); err != nil {
				t.Fatal(err)
			}
			return path
		}, uid, "writable by group or others"},
		{"symlinked directory", func(t *testing.T, dir, path string) string {
			link := filepath.Join(filepath.Dir(dir), "via")
			if err := os.Symlink(dir, link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, "control-allow")
		}, uid, "not a real directory"},
		{"directory owned by someone else", func(t *testing.T, _, path string) string { return path }, 1, "owned by uid"},
		{"missing ancestor", func(t *testing.T, dir, _ string) string {
			return filepath.Join(dir, "gone", "deeper", "control-allow")
		}, uid, "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, path := good(t)
			path = tc.setup(t, dir, path)
			p, err := load(path, tc.owner)
			if err == nil || p.Len() != 0 || p.Caps("/usr/bin/a") != 0 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("len %d, err %v; want closed, %q", p.Len(), err, tc.want)
			}
		})
	}
	t.Run("missing holding directory", func(t *testing.T) {
		dir, _ := good(t)
		p, err := load(filepath.Join(dir, "sub", "control-allow"), uid)
		if !errors.Is(err, fs.ErrNotExist) || p.Len() != 0 {
			t.Fatalf("len %d, err %v", p.Len(), err)
		}
	})
	t.Run("sticky directory", func(t *testing.T) {
		dir, path := good(t)
		if err := os.Chmod(dir, 0o777|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
		if p, err := load(path, uid); err != nil || p.Len() != 1 {
			t.Fatalf("len %d, err %v", p.Len(), err)
		}
	})
	t.Run("relative path", func(t *testing.T) {
		if p, err := load("control-allow", uid); err == nil || p.Len() != 0 {
			t.Fatalf("len %d, err %v", p.Len(), err)
		}
	})
}

// The real production check: this file is not root's, so load closes.
func TestLoadProductionOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	path := filepath.Join(t.TempDir(), "control-allow")
	mustWrite(t, path, "/usr/bin/a admin\n", 0o644)
	if p, err := load(path, 0); err == nil || p.Len() != 0 {
		t.Fatalf("len %d, err %v", p.Len(), err)
	}
}

func TestEventAction(t *testing.T) {
	name := []byte("control-allow\x00\x00\x00")
	for _, tc := range []struct {
		mask         uint32
		raw          []byte
		reload, lost bool
	}{
		{unix.IN_Q_OVERFLOW, nil, true, false},
		{unix.IN_IGNORED, nil, true, true},
		{unix.IN_CLOSE_WRITE, name, true, false},
		{unix.IN_ATTRIB, name, true, false},
		{unix.IN_ATTRIB, nil, true, false},
		{unix.IN_CLOSE_WRITE, []byte("other\x00\x00\x00"), false, false},
	} {
		if reload, lost := eventAction(tc.mask, tc.raw, "control-allow"); reload != tc.reload || lost != tc.lost {
			t.Errorf("mask %#x %q = %v, %v; want %v, %v", tc.mask, tc.raw, reload, lost, tc.reload, tc.lost)
		}
	}
}

func TestStoreLogsUntrusted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control-allow")
	mustWrite(t, path, "/usr/bin/a admin\n", 0o666)
	var out logBuf
	s := newTestStore(path, testLog(&out))
	if s.Caps(peer("/usr/bin/a")) != 0 || !strings.Contains(out.String(), `"level":"error"`) || !strings.Contains(out.String(), "writable by group or others") {
		t.Fatalf("log = %s", out.String())
	}
}

// A peer is judged by the file it runs, not by the text of its path: another
// file behind the same path (a bind mount in the peer's namespace) holds nothing.
func TestStoreMatchesFileIdentity(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "control-allow")
	mustWrite(t, path, exe+" admin\n", 0o644)
	var out logBuf
	s := newTestStore(path, testLog(&out))
	dev, ino, err := identity(exe)
	if err != nil {
		t.Fatal(err)
	}
	at := func(dev, ino uint64) domain.Caps {
		return s.Caps(ports.ControlPeer{PID: 1, Exe: exe, Dev: dev, Ino: ino})
	}
	if got := at(dev, ino); got != domain.CapAdmin {
		t.Fatalf("same file: caps = %v", got)
	}
	if got := at(dev, ino+1); got != 0 {
		t.Fatalf("other inode: caps = %v", got)
	}
	if got := at(dev+1, ino); got != 0 {
		t.Fatalf("other device: caps = %v", got)
	}
	if got := at(0, 0); got != 0 {
		t.Fatalf("unknown identity: caps = %v", got)
	}
	// A listed file that cannot be stat'ed grants nothing.
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if got := at(dev, ino); got != 0 {
		t.Fatalf("stat error: caps = %v", got)
	}
	// The identity is read at check time: an upgraded file is the new listed one.
	exe2 := realExe(t, dir, "neferwl")
	dev2, ino2, err := identity(exe2)
	if err != nil {
		t.Fatal(err)
	}
	if got := at(dev2, ino2); got != domain.CapAdmin {
		t.Fatalf("replaced file: caps = %v", got)
	}
	if got := at(dev, ino); ino != ino2 && got != 0 {
		t.Fatalf("replaced file, old identity: caps = %v", got)
	}
}

// The mismatch is logged once per path, not at every request.
func TestStoreWarnsOncePerPath(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "control-allow")
	mustWrite(t, path, exe+" admin\n", 0o644)
	var out logBuf
	s := newTestStore(path, testLog(&out))
	dev, ino, err := identity(exe)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if s.Caps(ports.ControlPeer{PID: 1, Exe: exe, Dev: dev, Ino: ino + 1}) != 0 {
			t.Fatal("mismatch grants")
		}
	}
	if n := strings.Count(out.String(), `"level":"warn"`); n != 1 {
		t.Fatalf("%d warnings, want 1: %s", n, out.String())
	}
	if !strings.Contains(out.String(), exe) || !strings.Contains(out.String(), `"component":"controlallow"`) {
		t.Fatalf("log = %s", out.String())
	}
}
