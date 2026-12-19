package wayland

import (
	"errors"
	"os"
	"strings"
	"time"

	"bnema.dev/purego-libwayland/server"
	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
)

// mayUse is the one place that decides whether a client may use a privileged
// protocol gated by a cap (domain.Caps). Every gated path asks it; a refused
// client gets the failure its protocol defines. For CapCapture that is every
// capture path: wlr-screencopy frames, ext-image-copy-capture sessions and
// frames, whatever their source, and the attach of a layer surface to a
// capture exclusion. The same permissions file also gates the D-Bus
// screencast callers (adapters/screencast) and the control socket.
// In AllowAll mode, capture protection and sandbox checks still apply;
// refusals are silent.
// Otherwise, in order:
//
//  1. CapCapture only: while the session is protected (ext-session-lock) no
//     client may capture, so nothing of the locked session reaches a buffer.
//     Refused silently.
//  2. A sandboxed client (one that connected through a
//     wp_security_context_v1 listener, securitycontext.go) holds no cap,
//     whatever the file says: it goes through the desktop portal. The display
//     hides privileged globals from it; this check is defense in depth.
//     No denial is reported: granting would not help.
//  3. Without a store, or while the permissions file is missing, invalid or
//     untrusted (Policy is nil), nobody holds anything: fail closed.
//  4. The executable actually running behind the client's connection must
//     be listed in the permissions file (/etc/neferwl/permissions) with the
//     cap, for that very file (same device and inode) and with an unexpired
//     grant. peerIdentity resolves it afresh at every full check, from a
//     pidfd kept per client. The executable is pinned at the client's first
//     resolution: a client that later runs another one (an exec after
//     connecting) holds no cap for the rest of its life. Without
//     SO_PEERPIDFD nobody is identified, so nobody holds any cap.
//
// A refusal is logged once per client, cap, reason and executable, and, when
// the executable is known and listing it could help, reported on
// Options.Denials (never blocking). Display goroutine only.
func (s *Server) mayUse(c server.Client, want domain.Caps) bool {
	return s.mayUseWith(c, want, false)
}

// mayUseCached is mayUse for hot paths (the frames of an ext-image-copy-
// capture session): it does not read /proc again but uses the executable
// resolved at the client's latest check. The lock, the sandbox and the policy
// in force are still checked each time. The verdict is reused:
// peerID.verified holds the policy for which the latest full check computed
// the client's caps, and the executable's earliest relevant grant expiry. While the
// store still serves that very pointer, the cached caps hold want and that
// expiry has not passed, the call returns true without a stat and without
// allocating. Every reload or expiry swaps in a new pointer, which makes the
// next call run the full check. Display goroutine only.
func (s *Server) mayUseCached(c server.Client, want domain.Caps) bool {
	return s.mayUseWith(c, want, true)
}

// mayCapture is mayUse for CapCapture.
func (s *Server) mayCapture(c server.Client) bool { return s.mayUse(c, domain.CapCapture) }

// mayCaptureFrame is mayUseCached for CapCapture: the frames of an ext
// session. Frames are the hot path: no stat, no allocation.
func (s *Server) mayCaptureFrame(c server.Client) bool {
	return s.mayUseCached(c, domain.CapCapture)
}

// mayUseWith reuses a matching cached grant, or refreshes the peer identity.
// A watcher pass refreshes once per client and shares the result across
// capabilities, including denied or unresolved decisions, unless the policy
// changes or a grant expires during the pass.
func (s *Server) mayUseWith(c server.Client, want domain.Caps, cached bool) bool {
	if s.permissionTarget != (server.Client{}) && c != s.permissionTarget {
		return true // Leave other clients' objects alone during targeted revocation.
	}
	if want == domain.CapCapture && s.protected() {
		return false
	}
	if s.allowAll {
		return s.sandboxed[c] == nil
	}
	if s.permissionTarget != (server.Client{}) {
		return false // Its pinned identity has already been invalidated.
	}
	if s.sandboxed[c] != nil {
		s.refuseOnce(c, want, "sandboxed client", "", 0)
		return false
	}
	var pol *permissions.Policy
	if s.permissions != nil {
		pol = s.permissions.Policy()
	}
	now := s.clock.Now()
	id := s.peers[c]
	if s.permissionPass != 0 {
		// The pass shares one check per client, unless the policy changed
		// or the grant expired since: then it checks again.
		if id == nil || id.permissionPass != s.permissionPass || id.stale(pol, now) {
			id = s.refreshVerdict(c, pol, now)
			id.permissionPass = s.permissionPass
		}
	} else {
		if cached && id != nil && !id.changed {
			v := &id.verified
			if pol != nil && v.pol == pol && v.caps&want == want && (v.until.IsZero() || now.Before(v.until)) {
				return true
			}
		}
		id = s.refreshVerdict(c, pol, now)
	}
	if pol == nil {
		s.refuseOnce(c, want, "permissions unavailable", id.exe.Path, id.pid)
		if id.err == nil && !id.changed {
			s.reportDenial(id, want, pol)
		}
		return false
	}
	if id.err != nil {
		if !s.quietDenials { // spare the message on silent checks
			s.refuseOnce(c, want, "executable unknown: "+id.err.Error(), "", id.pid)
		}
		return false
	}
	if id.changed {
		s.refuseOnce(c, want, "executable changed", id.exe.Path, id.pid)
		return false
	}
	caps := id.verified.caps
	if caps&want == want {
		return true
	}
	listedMismatch := !id.verified.matched && pol.Listed(id.exe.Path)
	reason := "executable not in permissions"
	switch {
	case caps != 0:
		reason = "permission not granted"
	case id.verified.matched:
		reason = "grant expired"
	case listedMismatch:
		reason = "executable is not the listed file"
	}
	s.refuseOnce(c, want, reason, id.exe.Path, id.pid)
	// Prompting cannot help a peer whose listed path names a different file.
	if !listedMismatch {
		s.reportDenial(id, want, pol)
	}
	return false
}

func (s *Server) refreshVerdict(c server.Client, pol *permissions.Policy, now time.Time) *peerID {
	id := s.peerIdentity(c)
	if pol != nil && id.err == nil && !id.changed {
		caps, until, matched := pol.Match(id.exe.Path, id.exe.Dev, id.exe.Ino, now)
		id.verified = verdict{pol: pol, caps: caps, until: until, matched: matched}
	}
	return id
}

// stale reports whether id's verdict no longer holds: the policy in force is
// another one, or its grant expired. Only a resolved, unchanged identity has
// a verdict to go stale; the others keep the pass result.
func (id *peerID) stale(pol *permissions.Policy, now time.Time) bool {
	if pol == nil || id.err != nil || id.changed {
		return false
	}
	v := &id.verified
	return v.pol != pol || !v.until.IsZero() && !now.Before(v.until)
}

// verdict is the outcome of a client's latest full check: the caps it held
// under pol, valid until the executable's earliest relevant grant expiry (zero: none).
// The zero verdict matches no policy.
type verdict struct {
	pol     *permissions.Policy
	caps    domain.Caps
	until   time.Time
	matched bool
}

// peerID is what is known of a client, dropped when it is destroyed. Only the
// pidfd and the pinned executable are kept across decisions: the executable is
// read again at each full check, so an exec after connecting is seen.
type peerID struct {
	pidfd *os.File        // pins the peer process; closed with the client
	exe   peerexe.ExeFile // the last resolution, for mayUseCached
	pid   int
	err   error
	// pinned is the executable of the client's first successful resolution;
	// changed is set for good once a later one differs.
	pinned         peerexe.ExeFile
	changed        bool
	teardownQueued bool
	// verified is the latest full check's verdict; zero when unknown.
	verified       verdict
	permissionPass uint64
	// refused holds the refusals already logged (cap, reason and
	// executable), so a client is logged once per distinct one; bounded.
	refused map[refusalKey]struct{}
	// Prompts are independent of log deduplication and reset on policy changes.
	denialPolicy *permissions.Policy
	denied       map[domain.Caps]struct{}
}

// maxRefusalsLogged bounds peerID.refused.
const maxRefusalsLogged = 8

// peerEntry is the entry of c, dropped when the client is destroyed.
func (s *Server) peerEntry(c server.Client) *peerID {
	if id := s.peers[c]; id != nil {
		return id
	}
	id := &peerID{}
	s.peers[c] = id
	c.OnDestroy(func() {
		if id.pidfd != nil {
			_ = id.pidfd.Close()
		}
		delete(s.peers, c)
	})
	return id
}

// peerIdentity resolves the executable behind c now: the pidfd is opened on
// the first call and kept, /proc/<pid>/exe and the pidfd's liveness are read
// on every call. Failures are not cached. The first successful resolution
// pins the executable; a later different one marks the client changed.
func (s *Server) peerIdentity(c server.Client) *peerID {
	id := s.peerEntry(c)
	id.exe, id.err, id.verified = peerexe.ExeFile{}, nil, verdict{}
	cred, _ := c.Credentials()
	id.pid = cred.PID
	if id.pidfd == nil {
		fd, err := c.FD()
		if err != nil {
			id.err = err
			return id
		}
		id.pidfd, err = s.peer.Pidfd(fd)
		if err != nil {
			id.pidfd, id.err = nil, err
			if errors.Is(err, peerexe.ErrNoPidfd) && !s.noPidfdWarned {
				s.noPidfdWarned = true
				s.log.Warn().Msg("kernel has no SO_PEERPIDFD: clients cannot be identified, so every gated feature (capture, virtual input, clipboard, ...) is denied; Linux 6.5+ is needed")
			}
			return id
		}
	}
	exe, pid, err := s.peer.Exe(id.pidfd)
	id.exe, id.err = exe, err
	if pid > 0 {
		id.pid = pid
	}
	switch {
	case err != nil:
		if id.pinned != (peerexe.ExeFile{}) {
			s.schedulePeerTeardown(c, id)
		}
	case id.pinned == (peerexe.ExeFile{}):
		id.pinned = exe
	case !id.changed && id.pinned != exe:
		id.changed = true
		s.schedulePeerTeardown(c, id)
	}
	return id
}

// A full watcher pass is already tearing down denied resources. Outside it,
// defer teardown so the current request can finish using its resources.
func (s *Server) schedulePeerTeardown(c server.Client, id *peerID) {
	if s.permissionPass != 0 || id.teardownQueued {
		return
	}
	id.teardownQueued = true
	s.display.Post(func() {
		if s.peers[c] != id {
			return // Client was destroyed before the posted pass.
		}
		id.teardownQueued = false
		s.permissionTarget = c
		defer func() { s.permissionTarget = server.Client{} }()
		s.onPermissionsChanged()
	})
}

type refusalKey struct {
	cap         domain.Caps
	reason, exe string
}

// refuseOnce logs a refused cap once per client, cap, reason and executable.
func (s *Server) refuseOnce(c server.Client, want domain.Caps, reason, exe string, pid int) {
	if s.quietDenials {
		return
	}
	id := s.peerEntry(c)
	if len(id.refused) >= maxRefusalsLogged {
		return
	}
	key := refusalKey{cap: want, reason: reason, exe: exe}
	if _, done := id.refused[key]; done {
		return
	}
	if id.refused == nil {
		id.refused = make(map[refusalKey]struct{})
	}
	id.refused[key] = struct{}{}
	name := strings.Join(want.Names(), ",")
	if pid == 0 {
		if cred, err := c.Credentials(); err == nil {
			pid = cred.PID
		}
	}
	e := s.log.Info().Int("pid", pid)
	if exe != "" {
		e = e.Str("exe", exe)
	}
	e.Str("cap", name).Str("reason", reason).Msg("permission denied")
}

// reportDenial offers one notification per cap under the current policy,
// independently of log deduplication. A full channel drops the notification.
func (s *Server) reportDenial(id *peerID, want domain.Caps, pol *permissions.Policy) {
	if s.quietDenials || s.denials == nil || id.exe.Path == "" || (id.exe.Dev == 0 && id.exe.Ino == 0) {
		return
	}
	if id.denialPolicy != pol {
		clear(id.denied)
		id.denialPolicy = pol
	}
	if _, done := id.denied[want]; done {
		return
	}
	if id.denied == nil {
		id.denied = make(map[domain.Caps]struct{})
	}
	id.denied[want] = struct{}{}
	select {
	case s.denials <- domain.PermissionDenial{Exe: id.exe.Path, Dev: id.exe.Dev, Ino: id.exe.Ino, Cap: want}:
	default:
	}
}

// onPermissionWatch registers f, a revalidator run on the display goroutine
// after every change of the policy in force (onPermissionsChanged): a gate
// that granted a long-lived object re-checks its holder there. Display
// goroutine only.
func (s *Server) onPermissionWatch(f func()) {
	s.permissionWatchers = append(s.permissionWatchers, f)
}

// onPermissionsChanged runs every registered revalidator. It runs on the
// display goroutine, woken by the store's change callback (PermissionsChanged)
// through the display's eventfd.
func (s *Server) onPermissionsChanged() {
	s.permissionGeneration++
	s.permissionPass = s.permissionGeneration
	defer func() { s.permissionPass = 0 }()
	for _, f := range s.permissionWatchers {
		f()
	}
	s.activatePending()
}

// pendingGrant is an object refused at creation: it stays alive and silent,
// and activate runs on the first policy change that grants cap to client.
type pendingGrant struct {
	client   server.Client
	cap      domain.Caps
	activate func()
}

// deferGrant keeps an object refused at creation until a policy change
// grants want to c. Its requests must be ignored without a permission check
// until then. The returned forget drops it; call it when the object dies.
// Display goroutine only.
func (s *Server) deferGrant(c server.Client, want domain.Caps, activate func()) (forget func()) {
	g := &pendingGrant{client: c, cap: want, activate: activate}
	if s.pendingGrants == nil {
		s.pendingGrants = make(map[*pendingGrant]struct{})
	}
	s.pendingGrants[g] = struct{}{}
	return func() { delete(s.pendingGrants, g) }
}

// activatePending activates the pending objects whose client now holds
// their cap. The check is silent: a client still refused is not reported
// again. A targeted pass (permissionTarget) leaves them alone, since it
// answers yes for every other client.
func (s *Server) activatePending() {
	if len(s.pendingGrants) == 0 || s.permissionTarget != (server.Client{}) {
		return
	}
	// Each object is checked right before it activates, so it never runs
	// on a grant withdrawn or expired meanwhile. An activation that
	// destroys another pending object removes it from the map, and range
	// then skips it.
	for g := range s.pendingGrants {
		s.quietDenials = true
		ok := s.mayUse(g.client, g.cap)
		s.quietDenials = false
		if ok {
			delete(s.pendingGrants, g)
			g.activate()
		}
	}
}
