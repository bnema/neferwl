package permissions

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/fdwait"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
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
	return zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: out}).WithField("component", "permissions")
}

// uid owns every file the tests create, standing in for root.
var uid = uint32(os.Getuid())

// wallClock is a generated clock mock telling the wall time, whose ticker
// never fires and which arms no timer: for tests whose files carry no expiry.
func wallClock(t *testing.T) *portsmocks.MockClock {
	clk := portsmocks.NewMockClock(t)
	clk.EXPECT().Now().RunAndReturn(time.Now).Maybe()
	tick := portsmocks.NewMockTicker(t)
	tick.EXPECT().C().Return(make(chan time.Time)).Maybe()
	tick.EXPECT().Stop().Return().Maybe()
	clk.EXPECT().NewTicker(wallCheckInterval).Return(tick).Maybe()
	return clk
}

func newTestStore(t *testing.T, path string, log zerowrap.Logger) *Store {
	return NewStoreOwnedBy(path, uid, wallClock(t), log)
}

// peer is a peer running the file at exe, with that file's identity when it
// exists.
func peer(exe string) ports.Peer {
	p := ports.Peer{PID: 1, Exe: exe}
	if dev, ino, err := fileIdentity(exe); err == nil {
		p.Dev, p.Ino = dev, ino
	}
	return p
}

func fileIdentity(path string) (dev, ino uint64, err error) {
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
	path := filepath.Join(dir, "permissions")
	var out logBuf
	s := newTestStore(t, path, testLog(&out))
	if s.Policy() != nil {
		t.Fatal("missing file has a policy")
	}
	if got := s.Caps(peer("/usr/bin/neferwl")); got != 0 {
		t.Fatalf("caps = %v", got)
	}
	log := out.String()
	for _, want := range []string{`"level":"warn"`, "permissions missing", "sudo neferwl permission add -- <exe> <caps>", "reinstall the package", `"component":"permissions"`} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q: %s", want, log)
		}
	}
	// A missing holding directory is a missing file too.
	s = newTestStore(t, filepath.Join(dir, "sub", "permissions"), testLog(&out))
	if s.Caps(peer("/usr/bin/neferwl")) != 0 {
		t.Fatal("missing directory grants")
	}
}

func TestStoreStartupLoads(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, exe+" read,act\n", 0o644)
	var out logBuf
	s := newTestStore(t, path, testLog(&out))
	if got := s.Caps(peer(exe)); got != domain.CapRead|domain.CapAct {
		t.Fatalf("caps = %v", got)
	}
	if log := out.String(); !strings.Contains(log, "permissions loaded") || !strings.Contains(log, `"entries":1`) {
		t.Fatalf("log = %s", log)
	}
	bad := filepath.Join(dir, "bad")
	mustWrite(t, bad, exe+" read\n\n/usr/bin/b nope\n", 0o644)
	out = logBuf{}
	s = newTestStore(t, bad, testLog(&out))
	if s.Policy() != nil || s.Caps(peer(exe)) != 0 {
		t.Fatal("invalid file must grant nothing, valid lines included")
	}
	if log := out.String(); !strings.Contains(log, `"level":"error"`) || !strings.Contains(log, "permissions invalid") || !strings.Contains(log, `"line":3`) {
		t.Fatalf("log = %s", log)
	}
}

func TestStoreLogsEntryProblems(t *testing.T) {
	dir := t.TempDir()
	target := realExe(t, dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone")
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, target+" read\n"+link+" read\n"+gone+" read\n", 0o644)
	var out logBuf
	newTestStore(t, path, testLog(&out))
	var warnLink, debugGone bool
	for line := range strings.Lines(out.String()) {
		warnLink = warnLink || strings.Contains(line, `"level":"warn"`) && strings.Contains(line, link) && strings.Contains(line, "symbolic link")
		debugGone = debugGone || strings.Contains(line, `"level":"debug"`) && strings.Contains(line, gone)
		if strings.Contains(line, `"level":"warn"`) && strings.Contains(line, gone) {
			t.Errorf("missing entry warned: %s", line)
		}
	}
	if !warnLink || !debugGone {
		t.Fatalf("symlink warn %v, missing debug %v: %s", warnLink, debugGone, out.String())
	}
}

func TestStoreUnknownExeGrantsNothing(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, exe+" admin\n", 0o644)
	s := newTestStore(t, path, testLog(&logBuf{}))
	listed := peer(exe)
	withErr := listed
	withErr.ExeErr = errors.New("proc gone")
	for name, p := range map[string]ports.Peer{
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
	path := filepath.Join(dir, "permissions")
	s := newTestStore(t, path, testLog(&logBuf{}))
	var changes atomic.Int32
	removed := make(chan struct{}, 1)
	s.OnChange(func() {
		changes.Add(1)
		if s.Policy() == nil {
			select {
			case removed <- struct{}{}:
			default:
			}
		}
	})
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
	before := s.Policy()
	write(a + " read,act\n" + b + " admin\n")
	waitFor(t, reloaded, "swap", func() bool { return caps(b) == domain.CapAdmin })
	if got := caps(a); got != domain.CapRead|domain.CapAct {
		t.Fatalf("a = %v", got)
	}
	if s.Policy() == before {
		t.Fatal("reload kept the policy pointer")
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
	select {
	case <-removed:
	default:
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	waitForInvalidation(t, removed)
	if caps(d) != 0 {
		t.Fatal("removed file retained grants")
	}
	if n := changes.Load(); n < 6 {
		t.Fatalf("OnChange ran %d times, want one per swap (>= 6)", n)
	}
}

//testpolicy:realtime waits for the kernel inotify watch and the editor's atomic rename
func TestStoreKeepsGrantsDuringEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions")
	x := peer(realExe(t, dir, "x"))
	y := peer(realExe(t, dir, "y"))
	mustWrite(t, path, x.Exe+" read\n", 0o644)
	s := newTestStore(t, path, testLog(&logBuf{}))
	if s.Caps(x) != domain.CapRead {
		t.Fatal("startup grant missing")
	}

	reloaded := watchReloads(s)
	var published []*Policy // written by the watcher; read only after Run returns
	added := make(chan struct{}, 1)
	s.OnChange(func() {
		p := s.Policy()
		published = append(published, p)
		if p.Allows(y.Exe, y.Dev, y.Ino, domain.CapAct, t0) {
			select {
			case added <- struct{}{}:
			default:
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
		for i, p := range published {
			if !p.Allows(x.Exe, x.Dev, x.Ino, domain.CapRead, t0) {
				t.Errorf("policy publication %d lost the original grant: %+v", i, p.Entries())
			}
		}
	})

	deadline := time.After(5 * time.Second)
	// The initial reconciliation runs after inotify installs the watch.
	select {
	case <-reloaded:
	case <-deadline:
		t.Fatal("watch did not reconcile the initial policy")
	}
	if err := Edit(path, uid, editTestClock(t), nil, func(rs *Rules, now time.Time) error {
		return addOne(rs, y.Exe, domain.CapAct, 0, now)
	}); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	select {
	case <-added:
	case <-deadline:
		t.Fatal("watch did not publish the added grant")
	}
}

//testpolicy:realtime inotify watch retry on a directory that appears later
func TestStoreWaitsForMissingDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc", "neferwl")
	path := filepath.Join(dir, "permissions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := realExe(t, root, "old")
	mustWrite(t, path, old+" read\n", 0o644)
	s := newTestStore(t, path, testLog(&logBuf{}))
	if s.Caps(peer(old)) == 0 {
		t.Fatal("startup grant missing")
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	invalidated := make(chan struct{}, 1)
	s.OnChange(func() {
		if s.Policy() == nil {
			invalidated <- struct{}{}
		}
	})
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
	select {
	case <-invalidated:
	case <-time.After(5 * time.Second):
		t.Fatal("missing directory did not invalidate startup grants")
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

// clockDriver drives the store's clock in a bubble: Now reads the settable
// time, the ticker fires when the test sends on tick, and each armed timer
// reports its duration on armed and fires when the test sends on fire.
type clockDriver struct {
	now   atomic.Pointer[time.Time]
	tick  chan time.Time
	fire  chan time.Time
	armed chan time.Duration
}

func (d *clockDriver) set(t time.Time) { d.now.Store(&t) }

// drivenClock returns a generated clock mock driven by the returned driver.
// Call it inside a bubble, so the channels belong to it.
func drivenClock(t *testing.T, start time.Time) (*portsmocks.MockClock, *clockDriver) {
	d := &clockDriver{tick: make(chan time.Time), fire: make(chan time.Time), armed: make(chan time.Duration, 8)}
	d.set(start)
	clk := portsmocks.NewMockClock(t)
	clk.EXPECT().Now().RunAndReturn(func() time.Time { return *d.now.Load() }).Maybe()
	tick := portsmocks.NewMockTicker(t)
	tick.EXPECT().C().Return(d.tick).Maybe()
	tick.EXPECT().Stop().Return().Maybe()
	clk.EXPECT().NewTicker(wallCheckInterval).Return(tick).Maybe()
	clk.EXPECT().NewTimer(mock.Anything).RunAndReturn(func(dur time.Duration) ports.Timer {
		d.armed <- dur
		tm := portsmocks.NewMockTimer(t)
		tm.EXPECT().C().Return(d.fire).Maybe()
		tm.EXPECT().Stop().Return(true).Maybe()
		return tm
	}).Maybe()
	return clk, d
}

// expiryFixture writes a file granting exe read until until, and starts the
// store's Run in the bubble with a watch that cannot be set up, so that no
// real inotify read blocks the bubble.
func expiryFixture(t *testing.T, until time.Time, start time.Time) (s *Store, d *clockDriver, exe string, changes *atomic.Int32, stop func() error) {
	dir := t.TempDir()
	exe = realExe(t, dir, "app")
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, exe+" read until="+until.Format(time.RFC3339)+"\n", 0o644)
	clk, d := drivenClock(t, start)
	s = NewStoreOwnedBy(path, uid, clk, testLog(&logBuf{}))
	changes = new(atomic.Int32)
	s.OnChange(func() { changes.Add(1) })
	watches := newMockwatchInstaller(t)
	watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).Return(0, unix.EPERM).Once()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, watches) }()
	stop = sync.OnceValue(func() error { cancel(); return <-done })
	// A failed test still ends Run inside the bubble.
	t.Cleanup(func() { _ = stop() })
	return s, d, exe, changes, stop
}

var start = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// A grant ends when its timer fires: a new policy pointer, no cap, one
// OnChange call.
func TestStoreExpiresOnTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, d, exe, changes, stop := expiryFixture(t, start.Add(time.Hour), start)
		synctest.Wait()
		select {
		case got := <-d.armed:
			if got != time.Hour {
				t.Fatalf("timer armed for %v, want 1h", got)
			}
		default:
			t.Fatal("no expiry timer armed")
		}
		if !s.Policy().Allows(exe, peer(exe).Dev, peer(exe).Ino, domain.CapRead, start) || s.Caps(peer(exe)) != domain.CapRead {
			t.Fatal("grant not in force before expiry")
		}
		before := s.Policy()
		d.set(start.Add(time.Hour))
		d.fire <- start.Add(time.Hour)
		synctest.Wait()
		if s.Policy() == before {
			t.Fatal("expiry kept the policy pointer")
		}
		if s.Policy().Allows(exe, peer(exe).Dev, peer(exe).Ino, domain.CapRead, start.Add(time.Hour)) || s.Caps(peer(exe)) != 0 {
			t.Fatal("expired grant still in force")
		}
		if !s.Policy().Listed(exe) {
			t.Fatal("expired rule dropped from the policy")
		}
		if n := changes.Load(); n != 1 {
			t.Fatalf("OnChange ran %d times, want 1", n)
		}
		select {
		case got := <-d.armed:
			t.Fatalf("timer re-armed for %v with nothing left to expire", got)
		default:
		}
		if err := stop(); !errors.Is(err, unix.EPERM) {
			t.Fatalf("run = %v, want the watch error", err)
		}
	})
}

// The timer does not run during suspend: the 10 s wall check catches a grant
// that ended meanwhile, and does nothing before that.
func TestStoreExpiresOnWallCheck(t *testing.T) {
	if wallCheckInterval != 10*time.Second {
		t.Fatalf("wall check interval = %v", wallCheckInterval)
	}
	synctest.Test(t, func(t *testing.T) {
		s, d, exe, changes, stop := expiryFixture(t, start.Add(time.Hour), start)
		synctest.Wait()
		<-d.armed
		before := s.Policy()
		d.set(start.Add(30 * time.Minute))
		d.tick <- start.Add(30 * time.Minute)
		synctest.Wait()
		if s.Policy() != before || changes.Load() != 0 || s.Caps(peer(exe)) != domain.CapRead {
			t.Fatal("wall check before the expiry changed the policy")
		}
		// Resume from a suspend past the expiry: the timer has not fired.
		d.set(start.Add(5 * time.Hour))
		d.tick <- start.Add(5 * time.Hour)
		synctest.Wait()
		if s.Policy() == before || s.Caps(peer(exe)) != 0 {
			t.Fatal("wall check missed the expiry")
		}
		if n := changes.Load(); n != 1 {
			t.Fatalf("OnChange ran %d times, want 1", n)
		}
		// A later wall check expires nothing more.
		after := s.Policy()
		d.tick <- start.Add(6 * time.Hour)
		synctest.Wait()
		if s.Policy() != after || changes.Load() != 1 {
			t.Fatal("a second check swapped again")
		}
		d.set(start)
		d.tick <- start
		synctest.Wait()
		p := peer(exe)
		if s.Policy().Allows(exe, p.Dev, p.Ino, domain.CapRead, start) {
			t.Fatal("clock rollback revived expired grant")
		}
		s.reload(false, false)
		if s.Policy().Allows(exe, p.Dev, p.Ino, domain.CapRead, start) {
			t.Fatal("reload revived expired grant")
		}
		mustWrite(t, s.path, exe+" read until="+start.Add(2*time.Hour).Format(time.RFC3339)+"\n", 0o644)
		s.reload(false, false)
		if !s.Policy().Allows(exe, p.Dev, p.Ino, domain.CapRead, start) {
			t.Fatal("tombstone suppressed a grant with a new deadline")
		}
		_ = stop()
	})
}

// A grant already expired at load is judged then: no swap, no timer.
func TestStoreExpiredAtLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, d, exe, changes, stop := expiryFixture(t, start.Add(-time.Hour), start)
		synctest.Wait()
		select {
		case got := <-d.armed:
			t.Fatalf("timer armed for %v", got)
		default:
		}
		if s.Caps(peer(exe)) != 0 || changes.Load() != 0 {
			t.Fatal("expired grant in force or swapped")
		}
		_ = stop()
	})
}

// A watch that cannot be set up keeps the policy, is logged, and Run returns
// its error once ctx ends.
func TestStoreWatchFailureKeepsPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "permissions")
		exe := realExe(t, dir, "a")
		mustWrite(t, path, exe+" read\n", 0o644)
		clk, _ := drivenClock(t, start)
		var out logBuf
		s := NewStoreOwnedBy(path, uid, clk, testLog(&out))
		watches := newMockwatchInstaller(t)
		boom := errors.New("no inotify watches left")
		watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).Return(0, boom).Once()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.run(ctx, watches) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("run returned before ctx ended: %v", err)
		default:
		}
		if s.Caps(peer(exe)) != domain.CapRead {
			t.Fatal("policy lost")
		}
		if !strings.Contains(out.String(), "permissions watch failed") {
			t.Fatalf("log = %s", out.String())
		}
		cancel()
		if err := <-done; !errors.Is(err, boom) {
			t.Fatalf("run = %v", err)
		}
	})
}

// Every way the file or its directories can be untrustworthy grants nothing.
func TestLoadRefusesUntrusted(t *testing.T) {
	good := func(t *testing.T) (dir, path string) {
		dir = filepath.Join(t.TempDir(), "neferwl")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(dir, "permissions")
		mustWrite(t, path, "/usr/bin/a admin\n", 0o644)
		return dir, path
	}
	if p, err := Load(func() string { _, p := good(t); return p }(), uid); err != nil || !p.Listed("/usr/bin/a") {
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
			return filepath.Join(link, "permissions")
		}, uid, "not a real directory"},
		{"directory owned by someone else", func(t *testing.T, _, path string) string { return path }, 1, "owned by uid"},
		{"missing ancestor", func(t *testing.T, dir, _ string) string {
			return filepath.Join(dir, "gone", "deeper", "permissions")
		}, uid, "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, path := good(t)
			path = tc.setup(t, dir, path)
			p, err := Load(path, tc.owner)
			if err == nil || p != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("policy %v, err %v; want nil, %q", p, err, tc.want)
			}
		})
	}
	t.Run("missing holding directory", func(t *testing.T) {
		dir, _ := good(t)
		p, err := Load(filepath.Join(dir, "sub", "permissions"), uid)
		if !errors.Is(err, fs.ErrNotExist) || p != nil {
			t.Fatalf("policy %v, err %v", p, err)
		}
	})
	t.Run("sticky directory", func(t *testing.T) {
		dir, path := good(t)
		if err := os.Chmod(dir, 0o777|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
		if p, err := Load(path, uid); err != nil || len(p.Entries()) != 1 {
			t.Fatalf("policy %v, err %v", p, err)
		}
	})
	t.Run("relative path", func(t *testing.T) {
		if p, err := Load("permissions", uid); err == nil || p != nil {
			t.Fatalf("policy %v, err %v", p, err)
		}
	})
}

// The real production check: this file is not root's, so load closes.
func TestLoadProductionOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	path := filepath.Join(t.TempDir(), "permissions")
	mustWrite(t, path, "/usr/bin/a admin\n", 0o644)
	if p, err := Load(path, 0); err == nil || p != nil {
		t.Fatalf("policy %v, err %v", p, err)
	}
}

func TestEventAction(t *testing.T) {
	name := []byte("permissions\x00\x00\x00")
	for _, tc := range []struct {
		mask uint32
		raw  []byte
		want watchAction
	}{
		{unix.IN_Q_OVERFLOW, nil, watchLost},
		{unix.IN_IGNORED, nil, watchLost},
		{unix.IN_MOVE_SELF, nil, watchLost},
		{unix.IN_DELETE_SELF, nil, watchLost},
		{unix.IN_MODIFY, name, writeStarted},
		{unix.IN_CLOSE_WRITE, name, writeFinished},
		{unix.IN_MOVED_TO, name, writeFinished},
		{unix.IN_ATTRIB, name, attributesChanged},
		{unix.IN_ATTRIB, nil, attributesChanged},
		{unix.IN_CLOSE_WRITE, []byte("other\x00"), noAction},
	} {
		if got := eventAction(tc.mask, tc.raw, "permissions"); got != tc.want {
			t.Errorf("mask %#x %q = %v; want %v", tc.mask, tc.raw, got, tc.want)
		}
	}
}

func TestStoreLogsUntrusted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	mustWrite(t, path, "/usr/bin/a admin\n", 0o666)
	var out logBuf
	s := newTestStore(t, path, testLog(&out))
	if s.Caps(peer("/usr/bin/a")) != 0 || !strings.Contains(out.String(), `"level":"error"`) || !strings.Contains(out.String(), "writable by group or others") {
		t.Fatalf("log = %s", out.String())
	}
}

// A peer is judged by the file it runs, not by the text of its path: another
// file behind the same path (a bind mount in the peer's namespace) holds nothing.
func TestStoreMatchesFileIdentity(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "neferwl")
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, exe+" admin\n", 0o644)
	s := newTestStore(t, path, testLog(&logBuf{}))
	dev, ino, err := fileIdentity(exe)
	if err != nil {
		t.Fatal(err)
	}
	at := func(dev, ino uint64) domain.Caps {
		return s.Caps(ports.Peer{PID: 1, Exe: exe, Dev: dev, Ino: ino})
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
	dev2, ino2, err := fileIdentity(exe2)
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
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, exe+" admin\n", 0o644)
	var out logBuf
	s := newTestStore(t, path, testLog(&out))
	dev, ino, err := fileIdentity(exe)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if s.Caps(ports.Peer{PID: 1, Exe: exe, Dev: dev, Ino: ino + 1}) != 0 {
			t.Fatal("mismatch grants")
		}
	}
	if n := strings.Count(out.String(), `"level":"warn"`); n != 1 {
		t.Fatalf("%d warnings, want 1: %s", n, out.String())
	}
	if !strings.Contains(out.String(), exe) || !strings.Contains(out.String(), `"component":"permissions"`) {
		t.Fatalf("log = %s", out.String())
	}
}

func TestStoreInvalidatesOnDirectoryMove(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "permissions")
	exe := realExe(t, root, "app")
	mustWrite(t, path, exe+" read\n", 0o644)
	s, reloaded, invalidated := newWatchedStore(t, path)
	startWatchedStore(t, s, reloaded, inotifyWatchInstaller{}, inotifyIO{})
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	waitForInvalidation(t, invalidated)
	if s.Policy() != nil {
		t.Fatal("moved directory retained grants")
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	mustWrite(t, tmp, exe+" act\n", 0o644)
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reloaded, "replacement directory policy", func() bool { return s.Caps(peer(exe)) == domain.CapAct })
}

func TestStoreDoesNotPublishIncompleteWrite(t *testing.T) {
	dir := t.TempDir()
	exe := realExe(t, dir, "app")
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, exe+" read\n", 0o644)
	s, reloaded, invalidated := newWatchedStore(t, path)
	armed := make(chan struct{}, 1)
	s.OnChange(func() {
		if s.Policy() == nil {
			select {
			case armed <- struct{}{}:
			default:
			}
		}
	})
	io, reconciled := watchPollBarrier(t, armed)
	startWatchedStore(t, s, reloaded, inotifyWatchInstaller{}, io)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(exe + " admin"); err != nil {
		t.Fatal(err)
	}
	waitForInvalidation(t, invalidated)
	waitForWatchPoll(t, reconciled)
	select {
	case <-reloaded:
		t.Fatal("reloaded while a write was in flight")
	default:
	}
	if s.Policy() != nil {
		t.Fatal("partial file granted permissions")
	}
	if _, err := f.WriteString(" until=2000-01-01T00:00:00Z\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reloaded, "completed write", func() bool { return s.Policy() != nil })
	if s.Caps(peer(exe)) != 0 {
		t.Fatal("completed expired grant authorizes")
	}
}

func newWatchedStore(t *testing.T, path string) (*Store, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	s := newTestStore(t, path, testLog(&logBuf{}))
	s.retryInterval = 20 * time.Millisecond
	reloaded := watchReloads(s)
	invalidated := make(chan struct{}, 1)
	s.OnChange(func() {
		if s.Policy() == nil {
			select {
			case invalidated <- struct{}{}:
			default:
			}
		}
	})
	return s, reloaded, invalidated
}

//testpolicy:realtime initial inotify watch installation is real kernel I/O
func startWatchedStore(t *testing.T, s *Store, reloaded <-chan struct{}, watches watchInstaller, io watchIO) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.watch(ctx, watches, io) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("initial watch not installed")
	}
}

// watchPollBarrier signals when the armed watcher returns to its indefinite
// poll. Any pending reconciliation that could reload has already run: it
// uses a zero timeout, not an indefinite poll.
func watchPollBarrier(t *testing.T, armed <-chan struct{}) (watchIO, <-chan struct{}) {
	t.Helper()
	reconciled := make(chan struct{}, 1)
	io := newMockwatchIO(t)
	io.EXPECT().Poll(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(p *fdwait.Poller, fds []unix.PollFd, timeout int) (int, error) {
		if timeout == -1 {
			select {
			case <-armed:
				select {
				case reconciled <- struct{}{}:
				default:
				}
			default:
			}
		}
		return p.Poll(fds, timeout)
	})
	io.EXPECT().Read(mock.Anything, mock.Anything).RunAndReturn(unix.Read)
	return io, reconciled
}

//testpolicy:realtime the barrier observes a real inotify event loop
func waitForWatchPoll(t *testing.T, reconciled <-chan struct{}) {
	t.Helper()
	select {
	case <-reconciled:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not return to blocking poll")
	}
}

//testpolicy:realtime invalidation is delivered by the real inotify watcher
func waitForInvalidation(t *testing.T, invalidated <-chan struct{}) {
	t.Helper()
	select {
	case <-invalidated:
	case <-time.After(5 * time.Second):
		t.Fatal("policy not invalidated")
	}
}

func TestPruneSeveralLinesKeepsPublishedSnapshot(t *testing.T) {
	p, err := Parse(strings.NewReader("/a read\n/a act until=2026-12-18T13:00:00Z\n/a capture until=2026-12-18T14:00:00Z\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	next, expired := s.pruneLocked(p, t0.Add(time.Hour))
	if len(expired) != 1 || next == p || p.rules["/a"][1].caps != domain.CapAct {
		t.Fatalf("prune mutated original or missed expiry: %v", expired)
	}
	lines := next.rules["/a"]
	if lines[0].caps != domain.CapRead || lines[1].caps != 0 || lines[2].caps != domain.CapCapture {
		t.Fatalf("wrong lines pruned: %v", lines)
	}
	rewind, _ := s.pruneLocked(p, t0)
	if !rewind.equal(next) {
		t.Fatal("expired line revived after wall-clock rewind")
	}
}

//testpolicy:realtime watch reinstall waits for real inotify directory events
func TestStoreKeepsWritePendingAcrossWatchReinstall(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "permissions")
	exe := realExe(t, root, "app")
	mustWrite(t, path, exe+" read\n", 0o644)
	s, reloaded, invalidated := newWatchedStore(t, path)
	armed := make(chan struct{}, 1)
	io, reconciled := watchPollBarrier(t, armed)
	watches := newMockwatchInstaller(t)
	initial := watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(unix.InotifyAddWatch).Once()
	reinstalled := make(chan error, 1)
	watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(func(fd int, path string, mask uint32) (int, error) {
		// Restore the same directory and file before installing the new watch.
		if err := os.Rename(dir+".old", dir); err != nil {
			reinstalled <- err
			return -1, err
		}
		wd, err := unix.InotifyAddWatch(fd, path, mask)
		if err == nil {
			armed <- struct{}{}
		}
		reinstalled <- err
		return wd, err
	}).NotBefore(initial).Once()
	startWatchedStore(t, s, reloaded, watches, io)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	// Use a syntactically valid prefix so the newline rule cannot mask a
	// regression in preserving the observed write state across watch loss.
	if _, err := f.WriteString(exe + " admin\n"); err != nil {
		t.Fatal(err)
	}
	waitForInvalidation(t, invalidated)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-reinstalled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch not reinstalled")
	}
	waitForWatchPoll(t, reconciled)
	select {
	case <-reloaded:
		t.Fatal("watch reinstall reloaded an open file")
	default:
	}
	tmp := path + ".tmp"
	mustWrite(t, tmp, exe+" act\n", 0o644)
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	waitFor(t, reloaded, "atomic replacement", func() bool { return s.Caps(peer(exe)) == domain.CapAct })
}

func TestStoreRecoversFromWatchIOFailure(t *testing.T) {
	for _, tc := range []struct {
		name             string
		events           int16
		pollErr, readErr error
	}{
		{name: "poll failure", pollErr: unix.EIO},
		{name: "poll error event", events: unix.POLLERR | unix.POLLIN},
		{name: "poll hangup", events: unix.POLLHUP},
		{name: "poll invalid descriptor", events: unix.POLLNVAL},
		{name: "read failure", events: unix.POLLIN, readErr: unix.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "permissions")
			exe := realExe(t, dir, "app")
			mustWrite(t, path, exe+" admin\n", 0o644)
			synctest.Test(t, func(t *testing.T) {
				var logs logBuf
				clock := wallClock(t)
				timer := portsmocks.NewMockTimer(t)
				fire := make(chan time.Time, 1)
				fire <- t0
				timer.EXPECT().C().Return(fire).Once()
				clock.EXPECT().NewTimer(mock.Anything).Return(timer).Once()
				s := NewStoreOwnedBy(path, uid, clock, testLog(&logs))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				watches := newMockwatchInstaller(t)
				initial := watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(unix.InotifyAddWatch).Once()
				watches.EXPECT().AddWatch(mock.Anything, dir, uint32(watchMask)).RunAndReturn(func(fd int, dir string, mask uint32) (int, error) {
					if s.Policy() != nil {
						t.Fatal("stale grants survived until watch reinstall")
					}
					return unix.InotifyAddWatch(fd, dir, mask)
				}).NotBefore(initial).Once()
				io := newMockwatchIO(t)
				failure := io.EXPECT().Poll(mock.Anything, mock.Anything, 0).RunAndReturn(func(_ *fdwait.Poller, fds []unix.PollFd, _ int) (int, error) {
					if s.Caps(peer(exe)) != domain.CapAdmin {
						t.Fatal("missing startup grant")
					}
					fds[0].Revents = tc.events
					return 1, tc.pollErr
				}).Once()
				if tc.readErr != nil {
					io.EXPECT().Read(mock.Anything, mock.Anything).Return(-1, tc.readErr).Once()
				}
				reconcile := io.EXPECT().Poll(mock.Anything, mock.Anything, 0).Return(0, nil).NotBefore(failure).Once()
				io.EXPECT().Poll(mock.Anything, mock.Anything, -1).RunAndReturn(func(_ *fdwait.Poller, _ []unix.PollFd, _ int) (int, error) {
					cancel()
					return 0, nil
				}).NotBefore(reconcile).Once()
				if err := s.watch(ctx, watches, io); err != nil {
					t.Fatal(err)
				}
				if s.Caps(peer(exe)) != domain.CapAdmin {
					t.Fatal("reinstalled watch did not reconcile the policy")
				}
				for _, want := range []string{`"level":"error"`, `"component":"permissions"`, "permissions watch I/O failed; retrying"} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("missing %q in logs: %s", want, logs.String())
					}
				}
			})
		})
	}
}
