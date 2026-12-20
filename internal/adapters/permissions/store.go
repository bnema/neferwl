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
// expiry as a fallback for wall-clock jumps and suspend. The monotonic timer
// cannot detect either; polling bounds the additional detection delay.
const wallCheckInterval = 10 * time.Second

// missingFix tells the user how to create the file.
const missingFix = "sudo neferwl permission add -- <exe> <caps>, or reinstall the package"

// Load reads the permissions file at path with the trust checks of the
// compositor; the file must be trustworthy. A missing file gives an error
// wrapping fs.ErrNotExist, an invalid one a *ParseError. owner is the uid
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
func Load(path string, owner uint32) (p *Policy, err error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s: path is not absolute", path)
	}
	dir, err := openPolicyDir(path, owner, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dir) }()
	f, err := openPolicyFile(dir, path, owner)
	if err != nil {
		return nil, err
	}
	defer func() {
		// A failed close of the policy file fails closed.
		if cerr := f.Close(); cerr != nil {
			p, err = nil, errors.Join(err, cerr)
		}
	}()
	return Parse(f)
}

// equal reports whether p and o hold the same rules; two nil policies are
// equal.
func (p *Policy) equal(o *Policy) bool {
	if p == nil || o == nil {
		return p == o
	}
	return p.allowAll == o.allowAll && maps.EqualFunc(p.rules, o.rules, func(a, b []rule) bool {
		return slices.EqualFunc(a, b, func(a, b rule) bool { return a.caps == b.caps && a.until.Equal(b.until) })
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
	// mu orders pointer swaps and guards tombstones and callbacks.
	mu sync.Mutex
	// expired remembers grants that must not revive after a clock correction.
	// It keeps one entry per distinct executable and expiry seen expiring over
	// the compositor lifetime, bounded by the maximum policy size times the
	// number of policy versions loaded (including the initial load).
	expired   map[grantEnd]struct{}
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
	if !slices.ContainsFunc(p.rules[path], func(r rule) bool { return r.caps != 0 && r.active(now) }) {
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

type grantEnd struct {
	exe   string
	until time.Time
}

// pruneLocked clears expired grants without losing their listing metadata.
// Published policy snapshots are immutable.
func (s *Store) pruneLocked(p *Policy, now time.Time) (*Policy, []string) {
	if p == nil {
		return nil, nil
	}
	out := p
	var expired []string
	for exe, lines := range p.rules {
		copied := false
		for i, r := range lines {
			if r.until.IsZero() || r.caps == 0 {
				continue
			}
			key := grantEnd{exe, r.until.UTC()}
			_, dead := s.expired[key]
			if !dead && r.until.After(now) {
				continue
			}
			if !dead {
				if s.expired == nil {
					s.expired = make(map[grantEnd]struct{})
				}
				s.expired[key] = struct{}{}
				expired = append(expired, exe)
			}
			if out == p {
				out = &Policy{rules: maps.Clone(p.rules), allowAll: p.allowAll}
			}
			if !copied {
				out.rules[exe] = slices.Clone(lines)
				copied = true
			}
			r.caps = 0
			out.rules[exe][i] = r
		}
	}
	return out, expired
}

// publishLocked puts p in force and returns the callbacks to run unlocked.
func (s *Store) publishLocked(p *Policy) []func() {
	s.cur.Store(p)
	select {
	case s.rearm <- struct{}{}:
	default:
	}
	return slices.Clone(s.callbacks)
}

func (s *Store) invalidate() {
	s.mu.Lock()
	var callbacks []func()
	if s.cur.Load() != nil {
		s.pruneLocked(s.cur.Load(), s.clock.Now())
		callbacks = s.publishLocked(nil)
	}
	s.mu.Unlock()
	for _, f := range callbacks {
		f()
	}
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
	p, err := Load(s.path, s.owner)
	s.mu.Lock()
	now := s.clock.Now()
	s.pruneLocked(s.cur.Load(), now)
	p, _ = s.pruneLocked(p, now)
	if quiet && s.cur.Load().equal(p) {
		s.mu.Unlock()
		return
	}
	callbacks := s.publishLocked(p)
	s.mu.Unlock()
	for _, f := range callbacks {
		f()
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
	if p.allowAll {
		s.log.Warn().Str("path", s.path).Msg("permissions allow-all: every program holds every permission; to restore checks: sudo neferwl permission allow-all off")
	}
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

// checkExpiry removes expired grants and runs callbacks after the swap.
func (s *Store) checkExpiry() {
	s.mu.Lock()
	old := s.cur.Load()
	p, expired := s.pruneLocked(old, s.clock.Now())
	var callbacks []func()
	if p != old {
		s.cur.Store(p)
		callbacks = slices.Clone(s.callbacks)
	}
	s.mu.Unlock()
	for _, exe := range expired {
		s.log.Info().Str("path", exe).Msg("permission grant expired")
	}
	for _, f := range callbacks {
		f()
	}
}

// nextGrantEnd finds the earliest deadline among grants not yet tombstoned.
func nextGrantEnd(p *Policy) time.Time {
	var next time.Time
	if p != nil {
		for _, lines := range p.rules {
			for _, r := range lines {
				if r.caps != 0 && !r.until.IsZero() && (next.IsZero() || r.until.Before(next)) {
					next = r.until
				}
			}
		}
	}
	return next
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
		next := nextGrantEnd(s.cur.Load())
		var fire <-chan time.Time
		if !next.IsZero() {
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
// symlinked file's target is not watched. Writers must use atomic replacement;
// in-place write detection is a fail-closed precaution, not a writer protocol. While the directory is missing it
// retries every two seconds. When the watch cannot be set up, the error is
// logged, the policy stays as loaded ("restart to apply"), grants keep
// expiring, and Run returns the error once ctx is done.
func (s *Store) Run(ctx context.Context) error {
	return s.run(ctx, inotifyWatchInstaller{})
}

func (s *Store) run(ctx context.Context, watches watchInstaller) error {
	var expiry sync.WaitGroup
	expiry.Go(func() { s.expire(ctx) })
	err := s.watch(ctx, watches, inotifyIO{})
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

// watchIO exposes only the operations whose failures require rebuilding the
// inotify descriptor and its poller.
type watchIO interface {
	Poll(*fdwait.Poller, []unix.PollFd, int) (int, error)
	Read(int, []byte) (int, error)
}

type inotifyIO struct{}

func (inotifyIO) Poll(p *fdwait.Poller, fds []unix.PollFd, timeout int) (int, error) {
	return p.Poll(fds, timeout)
}

func (inotifyIO) Read(fd int, buf []byte) (int, error) { return unix.Read(fd, buf) }

func (s *Store) watch(ctx context.Context, watches watchInstaller, io watchIO) error {
	writing := false
	for ctx.Err() == nil {
		restart, err := s.watchOnce(ctx, watches, io, &writing)
		if !restart {
			return err
		}
		s.invalidate()
		s.log.Error().Err(err).Str("path", s.path).Msg("permissions watch I/O failed; retrying")
		timer := s.clock.NewTimer(s.retryInterval)
		select {
		case <-timer.C():
		case <-ctx.Done():
			timer.Stop()
			return nil
		}
	}
	return nil
}

func (s *Store) watchOnce(ctx context.Context, watches watchInstaller, io watchIO, writing *bool) (restart bool, err error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, unix.Close(fd)) }()
	waiter, err := fdwait.New()
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, waiter.Close()) }()
	waiter.StopOn(ctx)
	if err := waiter.Pin(int32(fd)); err != nil {
		return false, err
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	dir, name := filepath.Dir(s.path), filepath.Base(s.path)
	wd := -1
	var retry time.Time
	pending, quiet := false, false
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil {
			return false, nil
		}
		if wd < 0 && (retry.IsZero() || !s.clock.Now().Before(retry)) {
			retry = time.Time{}
			w, err := watches.AddWatch(fd, dir, watchMask)
			switch {
			case err == nil:
				wd = w
				// The file may have changed before the watch existed.
				pending, quiet = true, true
				// Losing the watch is not evidence that an in-place write
				// finished. Only observed completion or absence clears it.
				if *writing {
					if _, err := os.Lstat(s.path); errors.Is(err, fs.ErrNotExist) {
						*writing = false
					}
				}
			case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
				s.invalidate()
				retry = s.clock.Now().Add(s.retryInterval)
			default:
				return false, err
			}
		}
		// Sleep until an event, the shutdown, or the next deadline.
		timeout := -1
		if !retry.IsZero() {
			timeout = s.untilMillis(retry)
		}
		if pending && !*writing {
			timeout = 0
		}

		fds[0].Revents = 0
		if _, err := io.Poll(waiter, fds, timeout); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return true, fmt.Errorf("poll inotify: %w", err)
		}
		if events := fds[0].Revents & (unix.POLLERR | unix.POLLHUP | unix.POLLNVAL); events != 0 {
			return true, fmt.Errorf("poll inotify: unexpected events %#x", events)
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			if pending && !*writing {
				s.reload(false, quiet)
				pending = false
			}
			continue
		}
		for {
			n, err := io.Read(fd, buf)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) {
				break
			}
			if err != nil {
				return true, fmt.Errorf("read inotify: %w", err)
			}
			if n == 0 {
				return true, errors.New("read inotify: unexpected EOF")
			}
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				size := unix.SizeofInotifyEvent + int(ev.Len)
				if off+size > n {
					break
				}
				if wd >= 0 && (int(ev.Wd) == wd || ev.Mask&unix.IN_Q_OVERFLOW != 0) {
					raw := buf[off+unix.SizeofInotifyEvent : off+size]
					switch eventAction(ev.Mask, raw, name) {
					case watchLost:
						s.invalidate()
						_, _ = unix.InotifyRmWatch(fd, uint32(wd))
						wd, pending = -1, false
					case writeStarted:
						s.invalidate()
						pending, *writing = false, true
					case fileRemoved:
						s.invalidate()
						pending, *writing = false, false
					case writeFinished:
						pending, quiet, *writing = true, false, false
					case attributesChanged:
						if !*writing {
							pending, quiet = true, false
						}
					}
				}
				off += size
			}
		}
	}
}

// watchMask watches completed writes, invalidations and loss of the directory.
const watchMask = unix.IN_CLOSE_WRITE | unix.IN_CREATE | unix.IN_MODIFY | unix.IN_MOVED_TO | unix.IN_MOVED_FROM | unix.IN_DELETE | unix.IN_ATTRIB | unix.IN_MOVE_SELF | unix.IN_DELETE_SELF

type watchAction uint8

const (
	noAction watchAction = iota
	watchLost
	writeStarted
	writeFinished
	fileRemoved
	attributesChanged
)

func eventAction(mask uint32, raw []byte, name string) watchAction {
	if mask&(unix.IN_Q_OVERFLOW|unix.IN_IGNORED|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF) != 0 {
		return watchLost
	}
	for len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	if len(raw) == 0 && mask&unix.IN_ATTRIB != 0 {
		return attributesChanged
	}
	if string(raw) != name {
		return noAction
	}
	switch {
	case mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO) != 0:
		return writeFinished
	case mask&(unix.IN_MOVED_FROM|unix.IN_DELETE) != 0:
		return fileRemoved
	case mask&(unix.IN_MODIFY|unix.IN_CREATE) != 0:
		return writeStarted
	case mask&unix.IN_ATTRIB != 0:
		return attributesChanged
	default:
		return noAction
	}
}
