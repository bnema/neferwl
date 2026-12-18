package permissions

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/fdwait"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// DefaultPath is where the permissions file lives.
const DefaultPath = "/etc/neferwl/permissions"

// wallCheckInterval is how often Run compares the wall clock with the next
// expiry. Timers run on the monotonic clock, which stops during suspend, so
// a grant must not outlive its wall-clock end by a whole suspend.
const wallCheckInterval = 60 * time.Second

// missingFix tells the user how to create the file.
const missingFix = "sudo neferwl permission add -- <exe> <caps>, or reinstall the package"

// load reads the file at path, which must be trustworthy. owner is the uid
// that must own the file, and may own its directories besides root.
// Production passes 0; tests pass their own uid. Any failure gives a nil
// policy (no grants) and the error; a missing file gives an error wrapping
// fs.ErrNotExist. A broken or tampered-with file never grants anything.
//
// The file is opened without following a symlink and without blocking (a FIFO
// must not hang the compositor), then checked on the descriptor: a regular
// file, owned by owner, writable by nobody else. Every directory from / down
// to the file's own must be a real directory (not a symlink), owned by root or
// owner, and not group- or other-writable unless sticky.
func load(path string, owner uint32) (p *Policy, err error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s: path is not absolute", path)
	}
	missing, err := checkDirs(path, owner)
	if err != nil {
		return nil, err
	}
	if missing {
		return nil, &fs.PathError{Op: "open", Path: path, Err: unix.ENOENT}
	}
	var fd int
	for {
		fd, err = unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, &fs.PathError{Op: "open", Path: path, Err: unix.ENOENT}
		}
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%s: is a symbolic link", path)
		}
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() {
		// A failed close of the policy file fails closed.
		if cerr := f.Close(); cerr != nil {
			p, err = nil, errors.Join(err, &fs.PathError{Op: "close", Path: path, Err: cerr})
		}
	}()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return nil, fmt.Errorf("%s: not a regular file", path)
	case st.Uid != owner:
		return nil, fmt.Errorf("%s: owned by uid %d, want %d", path, st.Uid, owner)
	case st.Mode&0o022 != 0:
		return nil, fmt.Errorf("%s: writable by group or others (mode %04o)", path, st.Mode&0o7777)
	}
	// Reads of a regular file do not block; leave non-blocking mode off so the
	// os.File does not go through the poller.
	_ = unix.SetNonblock(fd, false)
	return Parse(f)
}

// checkDirs checks every directory from / to the one holding path. It reports
// missing when that last directory does not exist.
func checkDirs(path string, owner uint32) (missing bool, err error) {
	var chain []string
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		chain = append(chain, d)
		if d == "/" {
			break
		}
	}
	slices.Reverse(chain)
	for i, d := range chain {
		fi, err := os.Lstat(d)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && i == len(chain)-1 {
				return true, nil
			}
			return false, err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		switch {
		case !fi.IsDir():
			return false, fmt.Errorf("%s: not a real directory (symbolic link?)", d)
		case !ok:
			return false, fmt.Errorf("%s: owner unknown", d)
		case st.Uid != 0 && st.Uid != owner:
			return false, fmt.Errorf("%s: owned by uid %d, want root", d, st.Uid)
		case fi.Mode().Perm()&0o022 != 0 && fi.Mode()&os.ModeSticky == 0:
			return false, fmt.Errorf("%s: writable by group or others (mode %04o)", d, fi.Mode().Perm())
		}
	}
	return false, nil
}

// clone returns a new *Policy with the same rules. Policies are immutable, so
// the rules are shared; only the pointer differs, which tells holders of the
// old one that the policy in force changed (a grant expired).
func (p *Policy) clone() *Policy {
	if p == nil {
		return nil
	}
	return &Policy{rules: p.rules}
}

// equal reports whether p and o hold the same rules; two nil policies are
// equal.
func (p *Policy) equal(o *Policy) bool {
	if p == nil || o == nil {
		return p == o
	}
	return maps.EqualFunc(p.rules, o.rules, func(a, b rule) bool {
		return a.caps == b.caps && a.until.Equal(b.until)
	})
}

// Store holds the current policy, reloads it when the file changes and
// replaces it when a grant expires. Policy, Caps and OnChange are safe from
// any goroutine.
type Store struct {
	path  string
	owner uint32
	clock ports.Clock
	log   zerowrap.Logger
	cur   atomic.Pointer[Policy]
	// mu orders pointer swaps with checked, and guards callbacks.
	mu sync.Mutex
	// checked is the time the policy in force was last judged for expiry.
	checked   time.Time
	callbacks []func()
	// rearm tells the expiry loop that a reload swapped the policy.
	rearm chan struct{}
	// warned holds the keys whose warning was already logged.
	warned sync.Map
	// retryInterval is the wait before watching a missing directory again.
	retryInterval time.Duration
	// reloaded, when set (tests only), gets a non-blocking signal after every
	// policy reload so tests wait on the event instead of polling the policy.
	reloaded chan<- struct{}
}

// NewStore loads path once and logs the outcome: a Warn when the file is
// missing, an Error when it is invalid or untrusted (no client holds any cap
// in both cases). Run keeps it current. All time comes from clock.
func NewStore(path string, clock ports.Clock, log zerowrap.Logger) *Store {
	return NewStoreOwnedBy(path, 0, clock, log)
}

// NewStoreOwnedBy is NewStore for a file owned by owner instead of root, which
// then may also own its directories. For tests only, which cannot create
// root-owned files: the compositor uses NewStore.
func NewStoreOwnedBy(path string, owner uint32, clock ports.Clock, log zerowrap.Logger) *Store {
	s := &Store{
		path: path, owner: owner, clock: clock, log: log,
		rearm: make(chan struct{}, 1), retryInterval: 2 * time.Second,
	}
	s.reload(true, false)
	return s
}

// Policy is the policy in force; nil when the file is missing, invalid or
// untrusted, which grants nothing. A new pointer means the policy changed: a
// reload or an expired grant.
func (s *Store) Policy() *Policy { return s.cur.Load() }

// OnChange registers f to run after every policy swap (reload or expiry),
// outside any lock of the store, on the goroutine that swapped.
func (s *Store) OnChange(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callbacks = append(s.callbacks, f)
}

// Caps implements ports.Permissions. A peer whose executable is unknown
// holds nothing. The policy is read on every call, so a reload or an expiry
// takes effect on connections that are already open.
//
// A listed path is not enough: the peer's path is text in its own mount
// namespace, which a process of the same user can shape with a bind mount. The
// listed path is therefore stat'ed here, in the compositor's namespace, on
// every call (packages get upgraded, so nothing is cached), and the peer holds
// caps only when it runs that very file (same device and inode). A peer of
// unknown identity, a mismatch or a stat error holds nothing.
func (s *Store) Caps(peer ports.Peer) domain.Caps {
	if peer.ExeErr != nil || peer.Exe == "" {
		return 0
	}
	p, now := s.cur.Load(), s.clock.Now()
	if caps := p.Caps(peer.Exe, peer.Dev, peer.Ino, now); caps != 0 {
		return caps
	}
	if p == nil || !filepath.IsAbs(peer.Exe) {
		return 0
	}
	path := filepath.Clean(peer.Exe)
	if r, ok := p.rules[path]; !ok || !r.active(now) {
		return 0
	}
	// Listed and in force: the identity check refused. Say why, once.
	if peer.Dev == 0 && peer.Ino == 0 {
		s.warnOnce(path, "permissions peer has no file identity, holds no permission")
	} else if _, err := os.Stat(path); err != nil {
		s.warnOnce(path, "listed executable cannot be stat'ed, no peer holds its permissions", err)
	} else {
		s.warnOnce(path, "permissions peer runs another file than the listed executable, holds no permission")
	}
	return 0
}

var _ ports.Permissions = (*Store)(nil)

// warnOnce logs msg for path the first time only: a client that keeps asking
// must not flood the log.
func (s *Store) warnOnce(path, msg string, err ...error) {
	s.warnKeyed(path, path, msg, err...)
}

// warnKeyed is warnOnce with its own dedup key.
func (s *Store) warnKeyed(key, path, msg string, err ...error) {
	if _, seen := s.warned.LoadOrStore(key, struct{}{}); seen {
		return
	}
	e := s.log.Warn().Str("path", path)
	if len(err) > 0 {
		e = e.Err(err[0])
	}
	e.Msg(msg)
}

// swap puts p in force, judged for expiry at now, and runs the callbacks.
func (s *Store) swap(p *Policy, now time.Time) {
	s.mu.Lock()
	callbacks := s.swapLocked(p, now)
	s.mu.Unlock()
	for _, f := range callbacks {
		f()
	}
}

// swapLocked is swap under s.mu; it returns the callbacks to run once s.mu
// is released.
func (s *Store) swapLocked(p *Policy, now time.Time) []func() {
	s.cur.Store(p)
	s.checked = now
	return slices.Clone(s.callbacks)
}

// reload loads the file and logs the outcome. With quiet set it neither swaps
// nor logs when the rules did not change: the check that closes the gap
// between the first load and the watch must not repeat the startup line.
func (s *Store) reload(startup, quiet bool) {
	if s.reloaded != nil {
		defer func() {
			select {
			case s.reloaded <- struct{}{}:
			default:
			}
		}()
	}
	p, err := load(s.path, s.owner)
	if quiet && s.cur.Load().equal(p) {
		return
	}
	s.swap(p, s.clock.Now())
	select {
	case s.rearm <- struct{}{}:
	default:
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.warnKeyed("missing", s.path, "permissions missing, no client holds any permission; to fix: "+missingFix)
		return
	case err != nil:
		e := s.log.Error().Err(err).Str("path", s.path)
		var pe *ParseError
		if errors.As(err, &pe) {
			e = e.Int("line", pe.Line)
		}
		e.Msg("permissions invalid, no client holds any permission")
		return
	}
	// A later disappearance warns again.
	s.warned.Delete("missing")
	s.checkEntries(p)
	msg := "permissions reloaded"
	if startup {
		msg = "permissions loaded"
	}
	s.log.Info().Str("path", s.path).Int("entries", len(p.rules)).Msg(msg)
}

// checkEntries warns, once per path, about listed entries that are symbolic
// links, and notes missing ones at Debug. The file stays valid.
func (s *Store) checkEntries(p *Policy) {
	for _, path := range p.UnsafeEntries() {
		s.warnKeyed("lstat:"+path, path, "permissions entry is a symbolic link, entries must be real paths")
	}
	for _, e := range p.Entries() {
		if _, err := os.Lstat(e.Exe); errors.Is(err, fs.ErrNotExist) {
			s.log.Debug().Str("path", e.Exe).Msg("permissions entry missing")
		}
	}
}

// checkExpiry replaces the policy with a new pointer to the same rules when
// a grant expired since the policy was last judged, and runs the callbacks.
func (s *Store) checkExpiry() {
	now := s.clock.Now()
	s.mu.Lock()
	p := s.cur.Load()
	next, ok := p.NextExpiry(s.checked)
	if !ok || next.After(now) {
		s.checked = now
		s.mu.Unlock()
		return
	}
	var expired []string
	for _, e := range p.Entries() {
		if !e.Until.IsZero() && e.Until.After(s.checked) && !e.Until.After(now) {
			expired = append(expired, e.Exe)
		}
	}
	// Under the same lock as the read: a concurrent reload is never replaced
	// by a clone of the policy it replaced.
	callbacks := s.swapLocked(p.clone(), now)
	s.mu.Unlock()
	for _, exe := range expired {
		s.log.Info().Str("path", exe).Msg("permission grant expired")
	}
	for _, f := range callbacks {
		f()
	}
}

// expire replaces the policy whenever a grant expires, until ctx is done. One
// timer is armed at the next expiry; the wall clock is also compared every
// wallCheckInterval, since the timer does not run during suspend.
func (s *Store) expire(ctx context.Context) {
	tick := s.clock.NewTicker(wallCheckInterval)
	defer tick.Stop()
	var timer ports.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	// The loop reads the policy in force first: a swap signalled before it
	// started (the startup load) needs no re-arm.
	select {
	case <-s.rearm:
	default:
	}
	for {
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		// From the last judgement, not from now: an expiry passed meanwhile
		// fires at once.
		s.mu.Lock()
		next, ok := s.cur.Load().NextExpiry(s.checked)
		s.mu.Unlock()
		var fire <-chan time.Time
		if ok {
			timer = s.clock.NewTimer(max(0, next.Sub(s.clock.Now())))
			fire = timer.C()
		}
		select {
		case <-ctx.Done():
			return
		case <-fire:
			s.checkExpiry()
		case <-tick.C():
			s.checkExpiry()
		case <-s.rearm:
		}
	}
}

// Run keeps the policy current until ctx is done: it reloads the file
// whenever it changes and replaces the policy when a grant expires. It
// watches the parent directory, so an atomic replacement is seen; a
// symlinked file's target is not watched. While the directory is missing it
// retries every two seconds. When the watch cannot be set up, the error is
// logged, the policy stays as loaded ("restart to apply"), grants keep
// expiring, and Run returns the error once ctx is done.
func (s *Store) Run(ctx context.Context) error {
	return s.run(ctx, inotifyWatchInstaller{})
}

func (s *Store) run(ctx context.Context, watches watchInstaller) error {
	var expiry sync.WaitGroup
	expiry.Go(func() { s.expire(ctx) })
	err := s.watch(ctx, watches)
	if err != nil && ctx.Err() == nil {
		s.log.Warn().Err(err).Str("path", s.path).Msg("permissions watch failed, restart to apply file changes; grants still expire")
	}
	<-ctx.Done()
	expiry.Wait()
	return err
}

// watchInstaller keeps the actual watch attempt observable in package tests.
type watchInstaller interface {
	AddWatch(fd int, path string, mask uint32) (int, error)
}

type inotifyWatchInstaller struct{}

func (inotifyWatchInstaller) AddWatch(fd int, path string, mask uint32) (int, error) {
	return unix.InotifyAddWatch(fd, path, mask)
}

// untilMillis is the poll timeout, in milliseconds, until t.
func (s *Store) untilMillis(t time.Time) int {
	return max(0, int(t.Sub(s.clock.Now()).Milliseconds())+1)
}

func (s *Store) watch(ctx context.Context, watches watchInstaller) (err error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unix.Close(fd)) }()
	waiter, err := fdwait.New()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, waiter.Close()) }()
	waiter.StopOn(ctx)
	if err := waiter.Pin(int32(fd)); err != nil {
		return err
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	dir, name := filepath.Dir(s.path), filepath.Base(s.path)
	wd := -1
	var retry, pending time.Time
	quiet := false
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil {
			return nil
		}
		if wd < 0 && (retry.IsZero() || !s.clock.Now().Before(retry)) {
			retry = time.Time{}
			w, err := watches.AddWatch(fd, dir, watchMask)
			switch {
			case err == nil:
				wd = w
				// The file may have changed before the watch existed.
				pending, quiet = s.clock.Now(), true
			case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
				retry = s.clock.Now().Add(s.retryInterval)
			default:
				return err
			}
		}
		// Sleep until an event, the shutdown, or the next deadline.
		timeout := -1
		if !retry.IsZero() {
			timeout = s.untilMillis(retry)
		}
		if !pending.IsZero() {
			if !s.clock.Now().Before(pending) {
				pending = time.Time{}
				s.reload(false, quiet)
				quiet = false
				continue
			}
			if ms := s.untilMillis(pending); timeout < 0 || ms < timeout {
				timeout = ms
			}
		}
		fds[0].Revents = 0
		if _, err := waiter.Poll(fds, timeout); err != nil {
			if err == unix.EINTR {
				continue
			}
			return err
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		for {
			n, err := unix.Read(fd, buf)
			if err == unix.EINTR {
				continue
			}
			if err != nil || n == 0 {
				break
			}
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				size := unix.SizeofInotifyEvent + int(ev.Len)
				if off+size > n {
					break
				}
				reload, lost := eventAction(ev.Mask, buf[off+unix.SizeofInotifyEvent:off+size], name)
				if lost {
					// The directory is gone: watch again once it is back.
					wd = -1
					retry = s.clock.Now().Add(s.retryInterval)
				}
				if reload {
					// Every write restarts the debounce: never read half a file.
					pending, quiet = s.clock.Now().Add(100*time.Millisecond), false
				}
				off += size
			}
		}
	}
}

// watchMask is what the directory watch listens for.
const watchMask = unix.IN_CLOSE_WRITE | unix.IN_MODIFY | unix.IN_MOVED_TO | unix.IN_MOVED_FROM | unix.IN_CREATE | unix.IN_DELETE | unix.IN_ATTRIB

// eventAction says what one inotify event asks for: reload the file, and
// watch the directory again because it was removed. A queue overflow means
// events were lost, so the file is reloaded whatever it was.
func eventAction(mask uint32, raw []byte, name string) (reload, lost bool) {
	if mask&unix.IN_Q_OVERFLOW != 0 {
		return true, false
	}
	if mask&unix.IN_IGNORED != 0 {
		reload, lost = true, true
	}
	for len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	switch {
	case len(raw) == 0 && mask&unix.IN_ATTRIB != 0:
		reload = true // the directory itself was chmod'ed or chown'ed
	case len(raw) > 0 && mask&watchMask != 0 && string(raw) == name:
		reload = true
	}
	return reload, lost
}
