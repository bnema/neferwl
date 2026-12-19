package wayland

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/zerowrap"
	source "github.com/bnema/go-wayland-bindings/server/extimagecapturesource"
	ext "github.com/bnema/go-wayland-bindings/server/extimagecopycapture"
	"github.com/bnema/go-wayland-bindings/server/virtualkeyboard"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/adapters/wayland/imagecapture"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
	"github.com/stretchr/testify/mock"
	"golang.org/x/sys/unix"
)

// listedExe makes a regular file and returns it as the executable of a peer.
func listedExe(t *testing.T, name string) peerexe.ExeFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(name), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return peerexe.ExeFile{Path: path, Dev: uint64(st.Dev), Ino: st.Ino}
}

func authHarness(t *testing.T, store *permissions.Store, peer peerExe) (*admissionHarness, *lockedBuffer) {
	t.Helper()
	return authHarnessWith(t, Options{Permissions: store, peer: peer})
}

func authHarnessWith(t *testing.T, opts Options) (*admissionHarness, *lockedBuffer) {
	t.Helper()
	var out lockedBuffer
	log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &out}).WithField("component", "wayland")
	return newAdmissionHarnessWith(t, maxCaptureInflight+2, opts, log), &out
}

// lastClient is the server side of the client that bound the output last
// (admissionHarness.clientOn waits for the bind to be processed).
func (h *admissionHarness) lastClient(t *testing.T) server.Client {
	t.Helper()
	var c server.Client
	if !h.s.display.Do(func() {
		rs := h.s.outputs[0].resources
		if len(rs) != 0 {
			c = rs[len(rs)-1].Client()
		}
	}) {
		t.Fatal("display stopped")
	}
	if c == (server.Client{}) {
		t.Fatal("no client bound the output")
	}
	return c
}

// onlyPeer is the one client with a peer entry.
func (h *admissionHarness) onlyPeer() server.Client {
	var c server.Client
	for c = range h.s.peers {
	}
	return c
}

// The executable behind a real client connection from this very process is
// the test binary: a file granting it capture lets the client capture. No
// test double for the peer lookup.
func TestPermissionRealPeer(t *testing.T) {
	h, out := authHarness(t, permStore(t, "# mine\n"+permLine(selfExe(t), domain.CapCapture)), nil)
	a := h.client(t)
	if _, ok := h.accepted(t, a.captureWlr(t)); !ok {
		t.Fatal("listed executable refused")
	}
	if strings.Contains(out.String(), `"message":"permission denied"`) {
		t.Fatalf("log = %s", out.String())
	}
}

func TestPermissionAllowAll(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 1)
	// No mock expectations: neither a full nor a cached check may look up the peer.
	peer := newMockpeerExe(t)
	h, out := authHarnessWith(t, Options{AllowAll: true, Permissions: permStore(t, ""), Denials: denials, peer: peer})
	typer, kb := virtualTyper(t, h.s, h.dir)
	a := h.clientOn(t, typer)
	req, ok := h.accepted(t, a.captureWlr(t))
	if !ok {
		t.Fatal("AllowAll refused capture with an empty permissions store")
	}
	h.complete(t, req, 0)

	c := h.lastClient(t)
	var allocs float64
	var allowed, sandboxAllowed bool
	if !h.s.display.Do(func() {
		allocs = testing.AllocsPerRun(100, func() {
			allowed = h.s.mayUse(c, domain.CapKeyboard) && h.s.mayUseCached(c, domain.CapCapture)
		})
		h.s.sandboxed[c] = &sandbox{}
		sandboxAllowed = h.s.mayUse(c, domain.CapKeyboard) || h.s.mayUseCached(c, domain.CapCapture)
		delete(h.s.sandboxed, c)
	}) {
		t.Fatal("display stopped")
	}
	if !allowed || sandboxAllowed || allocs != 0 {
		t.Fatalf("AllowAll: allowed=%v, sandbox allowed=%v, allocations=%v", allowed, sandboxAllowed, allocs)
	}

	// A keyboard granted at creation rejects keys before a keymap. An inert
	// keyboard silently ignores them, even if a later permission check allows.
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	expectProtocolError(t, typer, kb, uint32(virtualkeyboard.ZwpVirtualKeyboardV1ErrorNoKeymap))
	if len(drainDenials(denials)) != 0 || strings.Contains(out.String(), `"message":"permission denied"`) {
		t.Fatalf("AllowAll reported a denial: %s", out.String())
	}
}

func TestPermissionRealPeerRefused(t *testing.T) {
	self := selfExe(t)
	denials := make(chan domain.PermissionDenial, 8)
	h, out := authHarnessWith(t, Options{Permissions: permStore(t, permLine("/usr/bin/grim", domain.CapCapture)), Denials: denials})
	b := h.client(t)
	for i := 0; i < 3; i++ {
		if _, ok := h.accepted(t, b.captureWlr(t)); ok {
			t.Fatal("unlisted executable captured")
		}
	}
	log := out.String()
	if n := strings.Count(log, `"message":"permission denied"`); n != 1 {
		t.Fatalf("refusal logged %d times, want once per client: %s", n, log)
	}
	for _, want := range []string{`"component":"wayland"`, `"exe":"` + self + `"`, `"pid":` + strconv.Itoa(os.Getpid()), `"cap":"capture"`, `"level":"info"`} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %s: %s", want, log)
		}
	}
	if got := drainDenials(denials); len(got) != 1 || got[0] != selfDenial(t, domain.CapCapture) {
		t.Fatalf("denials = %+v, want one for %s", got, self)
	}
}

func selfDenial(t *testing.T, cap domain.Caps) domain.PermissionDenial {
	t.Helper()
	path := selfExe(t)
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return domain.PermissionDenial{Exe: path, Dev: uint64(st.Dev), Ino: st.Ino, Cap: cap}
}

func TestPermissionDenialResetsWithPolicy(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 8)
	first, next := permStore(t, ""), permStore(t, "")
	h, out := authHarnessWith(t, Options{Permissions: first, Denials: denials})
	a := h.client(t)
	for _, store := range []*permissions.Store{first, next} {
		if !h.s.display.Do(func() { h.s.permissions = store }) {
			t.Fatal("display stopped")
		}
		for range 2 {
			if _, ok := h.accepted(t, a.captureWlr(t)); ok {
				t.Fatal("unlisted executable captured")
			}
		}
		if d := drainDenials(denials); len(d) != 1 || d[0] != selfDenial(t, domain.CapCapture) {
			t.Fatalf("denials = %+v, want one for this policy", d)
		}
	}
	if n := strings.Count(out.String(), `"message":"permission denied"`); n != 1 {
		t.Fatalf("logged %d refusals, want one", n)
	}
}

// drainDenials returns the denials queued so far.
func drainDenials(ch <-chan domain.PermissionDenial) []domain.PermissionDenial {
	var out []domain.PermissionDenial
	for {
		select {
		case d := <-ch:
			out = append(out, d)
		default:
			return out
		}
	}
}

// Every capture path asks: wlr-screencopy frames and ext sessions. A refused
// ext session is stopped at once, before any constraint.
func TestPermissionCaptureEveryPath(t *testing.T) {
	h, _ := authHarness(t, permStore(t, permLine("/usr/bin/grim", domain.CapCapture)), nil)
	a := h.client(t)
	if _, ok := h.accepted(t, a.captureWlr(t)); ok {
		t.Fatal("wlr capture allowed")
	}
	a.extSessionStopped(t)
}

// extSessionStopped opens an ext capture session and fails unless the
// compositor stopped it at once, as it does for a client that may not
// capture: stopped is the only event, and no constraint follows.
func (a *admissionClient) extSessionStopped(t *testing.T) {
	t.Helper()
	c := a.c
	sourceManager := bindProtocol(t, c, "ext_output_image_capture_source_manager_v1")
	manager := bindProtocol(t, c, "ext_image_copy_capture_manager_v1")
	src, session := c.AllocateID(), c.AllocateID()
	registerProtocol(t, c, src)
	requestProtocol(t, c, sourceManager, source.ExtOutputImageCaptureSourceManagerV1RequestCreateSource, src, a.output)
	events := &captureEvents{events: make(chan uint16, 16)}
	events.SetID(session)
	registerWireProxy(c, events)
	requestProtocol(t, c, manager, ext.ExtImageCopyCaptureManagerV1RequestCreateSession, session, src, uint32(0))
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	// The roundtrip dispatched everything sent before it: an absent event
	// is a failure, not something to wait for.
	if got := drainOpcodes(events.events); !slices.Equal(got, []uint16{uint16(ext.ExtImageCopyCaptureSessionV1EventStopped)}) {
		t.Fatalf("refused ext session got events %v, want only stopped (%d)", got, ext.ExtImageCopyCaptureSessionV1EventStopped)
	}
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	if got := drainOpcodes(events.events); len(got) != 0 {
		t.Fatalf("stopped ext session got events %v after stopped", got)
	}
}

// drainOpcodes returns the opcodes queued so far without waiting.
func drainOpcodes(ch <-chan uint16) []uint16 {
	var out []uint16
	for {
		select {
		case op := <-ch:
			out = append(out, op)
		default:
			return out
		}
	}
}

func TestPermissionCaptureFiles(t *testing.T) {
	self := selfExe(t)
	tests := []struct {
		name, content string
		want          bool
	}{
		{"listed", permLine(self, domain.CapCapture), true},
		{"listed with more", permLine(self, domain.CapCapture|domain.CapKeyboard), true},
		{"listed without capture", permLine(self, domain.CapKeyboard), false},
		{"other", permLine("/usr/bin/grim", domain.CapCapture), false},
		{"empty", "", false},
		{"expired", self + " capture until=2000-01-01T00:00:00Z\n", false},
		{"wildcard", "* capture\n", false},
		{"invalid", permLine(self, domain.CapCapture) + "not-absolute capture\n", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := authHarness(t, permStore(t, tc.content), nil)
			a := h.client(t)
			_, ok := h.accepted(t, a.captureWlr(t))
			if ok != tc.want {
				t.Fatalf("accepted = %v, want %v", ok, tc.want)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		store := permissions.NewStoreOwnedBy(filepath.Join(t.TempDir(), "absent"), uint32(os.Getuid()), clock.System{}, logging.For(context.Background(), "permissions"))
		h, _ := authHarness(t, store, nil)
		if _, ok := h.accepted(t, h.client(t).captureWlr(t)); ok {
			t.Fatal("missing file: nobody may capture")
		}
	})
	t.Run("no store", func(t *testing.T) {
		h, _ := authHarness(t, nil, nil)
		if _, ok := h.accepted(t, h.client(t).captureWlr(t)); ok {
			t.Fatal("capture allowed without a store: it must fail closed")
		}
	})
}

// gatedCaps are the caps a Wayland protocol is gated by.
var gatedCaps = []domain.Caps{domain.CapCapture, domain.CapKeyboard, domain.CapPointer, domain.CapInputMethod, domain.CapClipboard, domain.CapWindows, domain.CapOutputs}

// mayUse decides every gated cap the same way: listed with the cap, listed
// without it, unlisted, sandboxed, and without a store.
func TestPermissionMayUseEveryCap(t *testing.T) {
	self := selfExe(t)
	tests := []struct {
		name    string
		content func(domain.Caps) string // nil: no store
		sandbox bool
		want    bool
		denied  bool // one denial per cap on the channel
	}{
		{name: "listed with cap", content: func(c domain.Caps) string { return permLine(self, c) }, want: true},
		{name: "listed without cap", content: func(c domain.Caps) string { return permLine(self, domain.CapsEvery&^c&^domain.CapInput) }, denied: true},
		{name: "unlisted", content: func(c domain.Caps) string { return permLine("/usr/bin/grim", c) }, denied: true},
		{name: "sandboxed", content: func(c domain.Caps) string { return permLine(self, c) }, sandbox: true},
		{name: "no store", denied: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			denials := make(chan domain.PermissionDenial, 16)
			h, _ := authHarnessWith(t, Options{Denials: denials})
			h.client(t)
			c := h.lastClient(t)
			for _, want := range gatedCaps {
				var store *permissions.Store
				if tc.content != nil {
					store = permStore(t, tc.content(want))
				}
				var got [2]bool
				onDisplay(t, h.s, func() {
					h.s.permissions = store
					if tc.sandbox {
						h.s.sandboxed[c] = &sandbox{engine: "org.flatpak"}
						defer delete(h.s.sandboxed, c)
					}
					got[0], got[1] = h.s.mayUse(c, want), h.s.mayUse(c, want)
				})
				if got[0] != tc.want || got[1] != tc.want {
					t.Errorf("%s: mayUse = %v, want %v", want.Names(), got, tc.want)
				}
				d := drainDenials(denials)
				switch {
				case tc.denied && (len(d) != 1 || d[0] != selfDenial(t, want)):
					t.Errorf("%s: denials = %+v, want one", want.Names(), d)
				case !tc.denied && len(d) != 0:
					t.Errorf("%s: denials = %+v, want none", want.Names(), d)
				}
			}
		})
	}
}

// A full or missing denials channel never blocks a refusal.
func TestPermissionDenialsNeverBlock(t *testing.T) {
	for name, ch := range map[string]chan domain.PermissionDenial{"nil": nil, "full": make(chan domain.PermissionDenial)} {
		t.Run(name, func(t *testing.T) {
			h, _ := authHarnessWith(t, Options{Permissions: permStore(t, ""), Denials: ch})
			if _, ok := h.accepted(t, h.client(t).captureWlr(t)); ok {
				t.Fatal("unlisted executable captured")
			}
		})
	}
}

// devNull is a stand-in pidfd the test can see closed.
func devNull(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Open("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// With a peer lookup mock: the pidfd is taken once per client and closed with
// it; the executable is read again at every wlr frame request and every ext
// session creation, but not at the frames of an ext session.
//
//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestPermissionResolvesEachRequest(t *testing.T) {
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).RunAndReturn(func(fd int) (*os.File, error) {
		if fd < 0 {
			t.Errorf("Pidfd(%d)", fd)
		}
		return pidfd, nil
	}).Once()
	var exes atomic.Int32
	grim := listedExe(t, "grim")
	peer.EXPECT().Exe(pidfd).RunAndReturn(func(*os.File) (peerexe.ExeFile, int, error) {
		exes.Add(1)
		return grim, 4242, nil
	})
	h, out := authHarness(t, permStore(t, permLine(grim.Path, domain.CapCapture)), peer)
	a := h.client(t)
	for i := 0; i < 3; i++ {
		req, ok := h.accepted(t, a.captureWlr(t))
		if !ok {
			t.Fatal("listed executable refused")
		}
		h.complete(t, req, h.inflight(t)-1)
	}
	if n := exes.Load(); n != 3 {
		t.Fatalf("resolved %d times for 3 wlr requests", n)
	}
	// One ext session (one resolution), then frames that do not resolve.
	p := a.captureExt(t)
	if n := exes.Load(); n != 4 {
		t.Fatalf("resolved %d times after the ext session", n)
	}
	req, ok := h.accepted(t, p)
	if !ok {
		t.Fatal("ext frame refused")
	}
	h.complete(t, req, 0)
	a.destroy(t, p)
	req, ok = h.accepted(t, a.captureExt(t))
	if !ok {
		t.Fatal("second ext frame refused")
	}
	h.complete(t, req, 0)
	if n := exes.Load(); n != 4 {
		t.Fatalf("resolved %d times, ext frames must reuse the session's", n)
	}
	if strings.Contains(out.String(), `"message":"permission denied"`) {
		t.Fatalf("log = %s", out.String())
	}
	peers := func() int {
		n := -1
		onDisplay(t, h.s, func() { n = len(h.s.peers) })
		return n
	}
	if peers() != 1 {
		t.Fatalf("peers = %d", peers())
	}
	disconnected := make(chan struct{}, 1)
	onDisplay(t, h.s, func() {
		for client := range h.s.peers {
			client.OnDestroy(func() { disconnected <- struct{}{} })
		}
	})
	_ = a.c.Close()
	select {
	case <-disconnected:
	case <-waylandDeadline(2 * time.Second):
		t.Fatal("client disconnect not processed")
	}
	if peers() != 0 {
		t.Fatal("peer entry kept after the client went")
	}
	if _, err := pidfd.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("pidfd not closed with the client: %v", err)
	}
}

// A client is pinned to the executable of its first resolution: once it runs
// another one (an exec after connecting), it holds no cap for the rest of its
// life, even back on the first one. Each distinct executable is logged once.
func TestPermissionIdentityPinned(t *testing.T) {
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
	grim := listedExe(t, "grim")
	evil, evil2 := peerexe.ExeFile{Path: "/usr/bin/evil", Dev: 1, Ino: 2}, peerexe.ExeFile{Path: "/usr/bin/evil2", Dev: 1, Ino: 3}
	seq := []peerexe.ExeFile{grim, evil, evil, grim, evil, evil2}
	i := 0
	peer.EXPECT().Exe(pidfd).RunAndReturn(func(*os.File) (peerexe.ExeFile, int, error) {
		e := seq[i]
		i++
		return e, 4242, nil
	})
	denials := make(chan domain.PermissionDenial, 8)
	h, out := authHarnessWith(t, Options{Permissions: permStore(t, permLine(grim.Path, domain.CapCapture)), peer: peer, Denials: denials})
	a := h.client(t)
	for n, want := range []bool{true, false, false, false, false, false} {
		req, ok := h.accepted(t, a.captureWlr(t))
		if ok != want {
			t.Fatalf("request %d (%s): accepted = %v", n, seq[n].Path, ok)
		}
		if ok {
			h.complete(t, req, 0)
		}
	}
	log := out.String()
	if c := strings.Count(log, `"message":"permission denied"`); c != 3 || strings.Count(log, `"reason":"executable changed"`) != 3 {
		t.Fatalf("want one refusal per distinct executable, as changed: %s", log)
	}
	for _, exe := range []string{evil.Path, evil2.Path, grim.Path} {
		if !strings.Contains(log, `"exe":"`+exe+`"`) {
			t.Fatalf("log lacks %s: %s", exe, log)
		}
	}
	if d := drainDenials(denials); len(d) != 0 {
		t.Fatalf("a changed executable is no grant to ask for: %+v", d)
	}
}

// Without SO_PEERPIDFD nobody is identified: fail closed, one Warn.
func TestPermissionNoPidfdFailsClosed(t *testing.T) {
	peer := newMockpeerExe(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(nil, peerexe.ErrNoPidfd).Times(3)
	h, out := authHarness(t, allowAllForTest(t, domain.CapCapture), peer)
	a := h.client(t)
	for i := 0; i < 3; i++ {
		if _, ok := h.accepted(t, a.captureWlr(t)); ok {
			t.Fatal("captured without a pidfd")
		}
	}
	log := out.String()
	if n := strings.Count(log, `"message":"kernel has no SO_PEERPIDFD`); n != 1 || !strings.Contains(log, `"level":"warn"`) || !strings.Contains(log, "every gated feature") || !strings.Contains(log, "Linux 6.5+") || strings.Contains(log, "`*`") {
		t.Fatalf("want one warning: %s", log)
	}
}

func TestPermissionUnresolvedExecutableRefused(t *testing.T) {
	for name, err := range map[string]error{"deleted": peerexe.ErrExeDeleted, "unknown": errors.New("no such process")} {
		t.Run(name, func(t *testing.T) {
			peer := newMockpeerExe(t)
			pidfd := devNull(t)
			peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
			peer.EXPECT().Exe(pidfd).Return(peerexe.ExeFile{}, 77, err).Times(2)
			h, out := authHarness(t, permStore(t, permLine("/usr/bin/grim", domain.CapCapture)), peer)
			a := h.client(t)
			for i := 0; i < 2; i++ {
				if _, ok := h.accepted(t, a.captureWlr(t)); ok {
					t.Fatal("unresolved executable captured")
				}
			}
			log := out.String()
			if strings.Count(log, `"message":"permission denied"`) != 1 || !strings.Contains(log, `"pid":77`) || !strings.Contains(log, err.Error()) {
				t.Fatalf("log = %s", log)
			}
		})
	}
}

// A protected (locked) session refuses capture without looking anything up
// and without logging.
func TestPermissionProtectedSkipsLookup(t *testing.T) {
	peer := newMockpeerExe(t) // any call fails the test
	security := portsmocks.NewMockSessionSecurity(t)
	security.EXPECT().Snapshot().Return(domain.SecurityState{Protected: true}).Maybe()
	h, out := authHarness(t, permStore(t, permLine(selfExe(t), domain.CapCapture)), peer)
	h.client(t)
	c := h.lastClient(t)
	onDisplay(t, h.s, func() {
		h.s.security = security
		defer func() { h.s.security = nil }()
		if h.s.mayCapture(c) || h.s.mayCaptureFrame(c) {
			t.Error("captured while protected")
		}
	})
	if strings.Contains(out.String(), "permission denied") {
		t.Fatalf("log = %s", out.String())
	}
}

//testpolicy:realtime observes a permissions reload driven by real filesystem events
func TestPermissionReloadApplies(t *testing.T) {
	path := permFile(t, permLine("/usr/bin/grim", domain.CapCapture))
	store := permissions.NewStoreOwnedBy(path, uint32(os.Getuid()), clock.System{}, logging.For(t.Context(), "permissions"))
	h, _ := authHarness(t, store, nil)
	a := h.client(t)
	if _, ok := h.accepted(t, a.captureWlr(t)); ok {
		t.Fatal("captured before listing")
	}
	want := selfDenial(t, domain.CapCapture)
	loaded := make(chan struct{}, 1)
	store.OnChange(func() {
		if store.Policy().Caps(want.Exe, want.Dev, want.Ino, time.Now())&want.Cap != 0 {
			select {
			case loaded <- struct{}{}:
			default:
			}
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- store.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("permissions worker: %v", err)
		}
	})
	replacement := path + ".new"
	if err := os.WriteFile(replacement, []byte(permLine(want.Exe, want.Cap)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	select {
	case <-loaded:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement policy did not grant capture")
	}
	req, ok := h.accepted(t, a.captureWlr(t))
	if !ok {
		t.Fatal("reloaded policy did not allow capture")
	}
	h.complete(t, req, 0)
}

// The real lookup, against a socket whose peer is this process.
func TestLinuxPeerExeSelf(t *testing.T) {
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
	var l linuxPeerExe
	pidfd, err := l.Pidfd(fds[0])
	if errors.Is(err, peerexe.ErrNoPidfd) {
		t.Skip("kernel without SO_PEERPIDFD")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pidfd.Close() }()
	exe, pid, err := l.Exe(pidfd)
	if err != nil {
		t.Fatal(err)
	}
	if exe.Path != self || exe.Ino == 0 || pid != os.Getpid() {
		t.Fatalf("Exe = %+v, %d; want %q, %d", exe, pid, self, os.Getpid())
	}

}

// The exclusion attach asks too: a HUD whose executable is not listed gets
// `unauthorized` even with the right token, while the recorder that owns the
// exclusion (listed) is unaffected.
func TestPermissionExclusionAttach(t *testing.T) {
	peer := newMockpeerExe(t)
	// The recorder connects first, the HUD second.
	p1, p2 := devNull(t), devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(p1, nil).Once()
	peer.EXPECT().Pidfd(mock.Anything).Return(p2, nil).Once()
	rec := listedExe(t, "nefercap")
	peer.EXPECT().Exe(p1).Return(rec, 11, nil)
	peer.EXPECT().Exe(p2).Return(peerexe.ExeFile{Path: "/usr/bin/other", Dev: 1, Ino: 9}, 12, nil)
	store := permStore(t, permLine(rec.Path, domain.CapCapture))
	h := newCaptureHarnessWith(t, func(o *Options, _ *Channels) {
		o.Permissions, o.peer = store, peer
	})
	_, _, _, _, token := h.exclusionOwner(t)
	hd := h.hud(t, domain.LayerOverlay, 2)
	att := hd.attach(t, token)
	expectAttachment(t, hd.c, att, imagecapture.NeferwlCaptureLayerV1EventFailed, int64(imagecapture.NeferwlCaptureLayerV1FailureUnauthorized))
}

// An ext frame uses the client's latest resolution: after a later wlr request
// failed to resolve the executable, the frame is refused as unknown, not as
// "not in permissions" with an empty path.
func TestPermissionFrameUnknownExecutable(t *testing.T) {
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
	var calls atomic.Int32
	grim := listedExe(t, "grim")
	peer.EXPECT().Exe(pidfd).RunAndReturn(func(*os.File) (peerexe.ExeFile, int, error) {
		if calls.Add(1) >= 2 {
			return peerexe.ExeFile{}, 55, errors.New("peer exited")
		}
		return grim, 55, nil
	})
	h, out := authHarness(t, permStore(t, permLine(grim.Path, domain.CapCapture)), peer)
	a := h.client(t)
	a.extMgr, a.session, _ = captureTestExt(t, a.c, a.output) // resolution 1: listed
	if _, ok := h.accepted(t, a.captureWlr(t)); ok {          // resolution 2: fails
		t.Fatal("unresolved wlr request captured")
	}
	frame, ev := a.newFrame()
	requestProtocol(t, a.c, a.session, ext.ExtImageCopyCaptureSessionV1RequestCreateFrame, frame)
	requestProtocol(t, a.c, frame, ext.ExtImageCopyCaptureFrameV1RequestAttachBuffer, a.buf)
	requestProtocol(t, a.c, frame, ext.ExtImageCopyCaptureFrameV1RequestCapture)
	if err := a.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.accepted(t, pendingCapture{frame: frame, events: ev, failed: uint16(ext.ExtImageCopyCaptureFrameV1EventFailed), ext: true}); ok {
		t.Fatal("ext frame captured after a failed resolution")
	}
	if !strings.Contains(out.String(), `"reason":"executable unknown: peer exited"`) {
		t.Fatalf("log = %s", out.String())
	}
}

func TestPermissionExpiredGrantPromptsForMatchingFile(t *testing.T) {
	grim, other := listedExe(t, "grim"), listedExe(t, "other")
	for _, tc := range []struct {
		name   string
		ino    uint64
		prompt bool
		reason string
	}{
		{"matched", grim.Ino, true, "grant expired"},
		{"mismatched", other.Ino, false, "executable is not the listed file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newMockpeerExe(t)
			pidfd := devNull(t)
			peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
			peer.EXPECT().Exe(pidfd).Return(peerexe.ExeFile{Path: grim.Path, Dev: grim.Dev, Ino: tc.ino}, 4242, nil)
			denials := make(chan domain.PermissionDenial, 1)
			store := permStore(t, grim.Path+" capture until=2000-01-01T00:00:00Z\n")
			h, out := authHarnessWith(t, Options{Permissions: store, peer: peer, Denials: denials})
			a := h.client(t)
			if _, ok := h.accepted(t, a.captureWlr(t)); ok {
				t.Fatal("expired grant allowed capture")
			}
			got := drainDenials(denials)
			want := domain.PermissionDenial{Exe: grim.Path, Dev: grim.Dev, Ino: grim.Ino, Cap: domain.CapCapture}
			if (tc.prompt && (len(got) != 1 || got[0] != want)) || (!tc.prompt && len(got) != 0) {
				t.Fatalf("denials = %+v, want prompt = %v", got, tc.prompt)
			}
			if !strings.Contains(out.String(), `"reason":"`+tc.reason+`"`) {
				t.Fatalf("log = %s", out.String())
			}
		})
	}
}

// A peer whose path is listed but whose file is another one (a bind mount
// over the listed path in its own namespace), or has no identity, is refused
// and logged as not the listed file.
func TestPermissionListedPathOtherFileRefused(t *testing.T) {
	for name, mod := range map[string]func(grim, other peerexe.ExeFile) peerexe.ExeFile{
		"other inode": func(grim, other peerexe.ExeFile) peerexe.ExeFile {
			return peerexe.ExeFile{Path: grim.Path, Dev: other.Dev, Ino: other.Ino}
		},
		"no identity": func(grim, _ peerexe.ExeFile) peerexe.ExeFile { return peerexe.ExeFile{Path: grim.Path} },
	} {
		t.Run(name, func(t *testing.T) {
			grim, other := listedExe(t, "grim"), listedExe(t, "other")
			peer := newMockpeerExe(t)
			pidfd := devNull(t)
			peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
			peer.EXPECT().Exe(pidfd).Return(mod(grim, other), 4242, nil)
			denials := make(chan domain.PermissionDenial, 1)
			h, out := authHarnessWith(t, Options{Permissions: permStore(t, permLine(grim.Path, domain.CapCapture)), peer: peer, Denials: denials})
			a := h.client(t)
			if _, ok := h.accepted(t, a.captureWlr(t)); ok {
				t.Fatal("listed path, other file: captured")
			}
			if d := drainDenials(denials); len(d) != 0 {
				t.Fatalf("identity mismatch prompted: %+v", d)
			}
			if !strings.Contains(out.String(), "executable is not the listed file") {
				t.Fatalf("log = %s", out.String())
			}
		})
	}
}

// Frames reuse the verdict of the client's latest full check: replacing the
// listed file on disk does not change them (no stat per frame), a new full
// check refuses, and a new policy (a reload) makes the next frame check again.
func TestCaptureFrameReusesVerdict(t *testing.T) {
	for name, reload := range map[string]bool{"file replaced": false, "policy reloaded": true} {
		t.Run(name, func(t *testing.T) { frameVerdict(t, reload) })
	}
}

// listedClient runs a harness whose one client runs grim, listed with
// content, and completes one capture so the client is verified.
func listedClient(t *testing.T, grim peerexe.ExeFile, content string) *admissionHarness {
	t.Helper()
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
	peer.EXPECT().Exe(pidfd).Return(grim, 4242, nil)
	h, _ := authHarness(t, permStore(t, content), peer)
	a := h.client(t)
	req, ok := h.accepted(t, a.captureWlr(t))
	if !ok {
		t.Fatal("listed executable refused")
	}
	h.complete(t, req, 0)
	return h
}

func frameVerdict(t *testing.T, reload bool) {
	grim := listedExe(t, "grim")
	h := listedClient(t, grim, permLine(grim.Path, domain.CapCapture))
	// The file is replaced by another inode at the listed path.
	other := grim.Path + ".new"
	if err := os.WriteFile(other, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, grim.Path); err != nil {
		t.Fatal(err)
	}
	reloaded := permStore(t, permLine(grim.Path, domain.CapCapture))
	onDisplay(t, h.s, func() {
		c := h.onlyPeer()
		for range 5 {
			if !h.s.mayCaptureFrame(c) {
				t.Error("frame refused: the session's verdict must be reused")
			}
		}
		if reload {
			h.s.permissions = reloaded
			if h.s.mayCaptureFrame(c) {
				t.Error("frame allowed after a policy change: must be checked again")
			}
			return
		}
		if h.s.mayCapture(c) {
			t.Error("full check allowed a replaced file")
		}
		if h.s.mayCaptureFrame(c) {
			t.Error("frame allowed after a failed check")
		}
	})
}

// A cached verdict lasts until the policy's next expiry: past it, the frame
// is checked again, and the expired grant refuses.
func TestCaptureFrameVerdictExpires(t *testing.T) {
	grim := listedExe(t, "grim")
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	h := listedClient(t, grim, grim.Path+" capture until="+until.Format(time.RFC3339)+"\n")
	var now atomic.Pointer[time.Time]
	clk := portsmocks.NewMockClock(t)
	clk.EXPECT().Now().RunAndReturn(func() time.Time { return *now.Load() }).Maybe()
	onDisplay(t, h.s, func() {
		c := h.onlyPeer()
		saved := h.s.clock
		h.s.clock = clk
		defer func() { h.s.clock = saved }()
		before, after := until.Add(-time.Minute), until.Add(time.Minute)
		now.Store(&before)
		if !h.s.mayCaptureFrame(c) {
			t.Error("frame refused before the grant expired")
		}
		now.Store(&after)
		if h.s.mayCaptureFrame(c) {
			t.Error("frame allowed past the grant's expiry")
		}
	})
}

// The per-frame permission decision of a granted client allocates nothing
// and allows every frame. This budgets the authorization check only, not the
// whole capture frame.
func TestCaptureFrameAllocations(t *testing.T) {
	grim := listedExe(t, "grim")
	h := listedClient(t, grim, permLine(grim.Path, domain.CapCapture))
	var n float64
	allowed := true
	onDisplay(t, h.s, func() {
		c := h.onlyPeer()
		n = testing.AllocsPerRun(100, func() { allowed = h.s.mayCaptureFrame(c) && allowed })
	})
	if !allowed {
		t.Fatal("frame decision refused a granted client")
	}
	if n != 0 {
		t.Fatalf("%v allocs per frame decision", n)
	}
}

func TestPermissionIdentityRefresh(t *testing.T) {
	for _, trigger := range []string{"reload", "expiry", "watcher"} {
		t.Run(trigger, func(t *testing.T) {
			grim, other := listedExe(t, "grim"), listedExe(t, "other")
			until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
			content := grim.Path + " capture until=" + until.Format(time.RFC3339) + "\n"
			store, next := permStore(t, content), permStore(t, content)
			peer := newMockpeerExe(t)
			pidfd := devNull(t)
			peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
			// Once is a strict call budget. Testify Times(0) means unlimited.
			peer.EXPECT().Exe(pidfd).Return(grim, 42, nil).Once()
			h, _ := authHarness(t, store, peer)
			h.client(t)
			c := h.lastClient(t)
			var initial, cached bool
			if !h.s.display.Do(func() {
				initial = h.s.mayCapture(c)
				cached = h.s.mayCaptureFrame(c)
			}) || !initial || !cached {
				t.Fatal("initial grant or matching cached grant refused")
			}
			peer.EXPECT().Exe(pidfd).Return(other, 42, nil).Once()
			clk := portsmocks.NewMockClock(t)
			if trigger == "expiry" {
				clk.EXPECT().Now().Return(until).Once()
			}
			var allowed, changed bool
			if !h.s.display.Do(func() {
				s := h.s
				switch trigger {
				case "watcher":
					s.onPermissionWatch(func() { allowed = s.mayCaptureFrame(c) })
					s.onPermissionWatch(func() { allowed = s.mayCapture(c) || allowed })
					s.onPermissionsChanged()
				case "expiry":
					s.clock = clk
					allowed = s.mayCaptureFrame(c)
				default:
					s.permissions = next
					allowed = s.mayCaptureFrame(c)
				}
				changed = s.peers[c].changed
			}) || allowed || !changed {
				t.Fatalf("%s: allowed=%v, executable change detected=%v", trigger, allowed, changed)
			}
		})
	}
}

func TestPermissionIdentityLossRevokesOnlyThatClient(t *testing.T) {
	for _, reason := range []string{"executable changed", "resolution failed"} {
		t.Run(reason, func(t *testing.T) { testPermissionIdentityLoss(t, reason == "resolution failed") })
	}
}

func testPermissionIdentityLoss(t *testing.T, failed bool) {
	t.Helper()
	grim := listedExe(t, "grim")
	peer := newMockpeerExe(t)
	p1, p2 := devNull(t), devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(p1, nil).Once()
	peer.EXPECT().Pidfd(mock.Anything).Return(p2, nil).Once()
	peer.EXPECT().Exe(p1).Return(grim, 41, nil).Once()
	if failed {
		peer.EXPECT().Exe(p1).Return(peerexe.ExeFile{}, 41, os.ErrNotExist).Twice()
	} else {
		peer.EXPECT().Exe(p1).Return(listedExe(t, "other"), 41, nil).Once()
	}
	peer.EXPECT().Exe(p2).Return(grim, 42, nil).Once()
	h, _ := authHarness(t, permStore(t, permLine(grim.Path, domain.CapCapture)), peer)
	h.client(t)
	c1 := h.lastClient(t)
	h.client(t)
	c2 := h.lastClient(t)
	var first, second, inline bool
	var passes int
	if !h.s.display.Do(func() {
		s := h.s
		first, second = s.mayCapture(c1), s.mayCapture(c2)
		s.onPermissionWatch(func() {
			passes++
			first, second = s.mayCaptureFrame(c1), s.mayCaptureFrame(c2)
		})
		inline = !first || !second || s.mayCapture(c1) || passes != 0
		if failed && s.mayCapture(c1) {
			t.Error("repeated failure allowed capture")
		}
	}) {
		t.Fatal("display stopped")
	}
	var gotFirst, gotSecond bool
	var gotPasses int
	if !h.s.display.Do(func() { gotFirst, gotSecond, gotPasses = first, second, passes }) {
		t.Fatal("display stopped before deferred revocation")
	}
	if inline || gotFirst || !gotSecond || gotPasses != 1 {
		t.Fatalf("inline=%v, first allowed=%v, second allowed=%v, passes=%d", inline, gotFirst, gotSecond, gotPasses)
	}
}

func TestWritePermissionWake(t *testing.T) {
	for _, final := range []error{nil, unix.EAGAIN, unix.EIO} {
		w := newMockpermissionWakeWriter(t)
		buf := make([]byte, 8)
		w.EXPECT().Write(7, buf).Return(-1, unix.EINTR).Twice()
		w.EXPECT().Write(7, buf).Return(8, final).Once()
		var out lockedBuffer
		s := &Server{log: zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: &out}).WithField("component", "wayland")}
		s.writePermissionWake(w, 7, buf)
		if final == unix.EIO {
			if got := out.String(); !strings.Contains(got, `"level":"warn"`) || !strings.Contains(got, unix.EIO.Error()) {
				t.Errorf("unexpected write error was not warned: %s", got)
			}
		} else if out.String() != "" {
			t.Errorf("final %v: unexpected log: %s", final, out.String())
		}
	}
}

// One policy change revokes every live gated object of the client at once:
// the held virtual key is released, the data-control device and the
// toplevel manager are finished.
func TestPermissionChangeRevokesEveryGate(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapKeyboard|domain.CapClipboard|domain.CapWindows))
	target, proxy := focusedTarget(t, s, events, commands, dir)
	typer, kb := virtualTyper(t, s, dir)
	sendVirtualKeymap(t, typer, kb, keymapText(t))
	requestProtocol(t, typer, kb, virtualkeyboard.ZwpVirtualKeyboardV1RequestKey, uint32(1), uint32(30), uint32(1))
	roundtrip(t, typer, target)
	if want := [][2]uint32{{30, 1}}; !slices.Equal(proxy.keys, want) {
		t.Fatalf("press keys %v, want %v", proxy.keys, want)
	}
	proxy.keys = nil
	control := newControlClient(t, s, dir)
	i := slices.IndexFunc(gatedManagers, func(g gatedManager) bool { return g.iface == "zwlr_foreign_toplevel_manager_v1" })
	if i < 0 {
		t.Fatal("no toplevel manager gate")
	}
	g := gatedManagers[i]
	toplevels := bindGated(t, control.c, g)
	if got := opcodes(toplevels); control.dev.finished != 0 || !slices.Contains(got, g.announce) || slices.Contains(got, g.finished) {
		t.Fatalf("granted objects before the policy change: device finished %d, toplevel manager %v", control.dev.finished, got)
	}

	setPermissions(t, s, permStore(t, ""), true)
	roundtrip(t, target, control.c)
	if want := [][2]uint32{{30, uint32(wayland.KeyboardKeyStateReleased)}}; !slices.Equal(proxy.keys, want) {
		t.Errorf("virtual keyboard not revoked: keys %v, want %v", proxy.keys, want)
	}
	if control.dev.finished != 1 {
		t.Errorf("data-control device finished %d times, want 1", control.dev.finished)
	}
	if got := opcodes(toplevels); !slices.Equal(got, []uint32{g.finished}) {
		t.Errorf("toplevel manager got %v, want only finished (%d)", got, g.finished)
	}
	if n := listedOn(t, s, g); n != 0 {
		t.Errorf("revoked toplevel manager still listed: %d", n)
	}
}

func TestPermissionsChangedEventFD(t *testing.T) {
	fd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "permissions wake eventfd")
	defer func() { _ = f.Close() }()
	raw, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var out lockedBuffer
	s := &Server{
		permissionsWake: raw,
		log:             zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: &out}).WithField("component", "wayland"),
	}
	s.permissionsWakeWrite = s.signalPermissionsWake
	if allocs := testing.AllocsPerRun(100, s.PermissionsChanged); allocs != 0 {
		t.Errorf("allocations per permission wake: %v, want 0", allocs)
	}
	s.permissionsWakeClosing.Store(true)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	s.PermissionsChanged()
	if got := out.String(); got != "" {
		t.Errorf("permission wake logged an unexpected warning: %s", got)
	}
}

//testpolicy:realtime a real eventfd wakes the libwayland display loop through kernel epoll
func TestPermissionsChangedWake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := New(Options{RuntimeDir: t.TempDir()}, Channels{}, logging.For(ctx, "wayland"))
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	var runErr error
	go func() {
		runErr = s.Run(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
		if runErr != nil {
			t.Error(runErr)
		}
	})

	woke := make(chan int, 1)
	var displayThread int
	if !s.display.Do(func() {
		// Display.Run locks the display goroutine to this OS thread.
		displayThread = unix.Gettid()
		s.onPermissionWatch(func() {
			select {
			case woke <- unix.Gettid():
			default:
			}
		})
	}) {
		t.Fatal("display stopped before registering watcher")
	}

	checked := make(chan int, 1)
	go func() {
		s.PermissionsChanged()
		select {
		case tid := <-woke:
			cancel()
			<-stopped
			s.PermissionsChanged()
			checked <- tid
		case <-ctx.Done():
		}
	}()
	select {
	case tid := <-checked:
		if tid != displayThread {
			t.Fatalf("watcher ran on thread %d, want display thread %d", tid, displayThread)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not run or PermissionsChanged blocked")
	}
}

func TestPermissionCaptureRevocation(t *testing.T) {
	rec, hudExe := listedExe(t, "recorder"), listedExe(t, "hud")
	peer := newMockpeerExe(t)
	p1, p2 := devNull(t), devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(p1, nil).Once()
	peer.EXPECT().Pidfd(mock.Anything).Return(p2, nil).Once()
	peer.EXPECT().Exe(p1).Return(rec, 11, nil)
	peer.EXPECT().Exe(p2).Return(hudExe, 12, nil)
	recorderGrant := permLine(rec.Path, domain.CapCapture)
	store := permStore(t, recorderGrant+permLine(hudExe.Path, domain.CapCapture))
	h := newCaptureHarnessWith(t, func(o *Options, _ *Channels) { o.Permissions, o.peer = store, peer })
	_, _, open, _, token := h.exclusionOwner(t)
	hd := h.hud(t, domain.LayerOverlay, 0)
	att := hd.attach(t, token)
	layer := nextEvent[ports.CaptureExclusionLayer](t, h.events)
	st := active(open.ID)
	st.Exclusion, st.Revision, st.Layers = true, 2, []domain.WindowID{layer.Layer}
	h.send(st)
	expectAttachment(t, hd.c, att, imagecapture.NeferwlCaptureLayerV1EventAttached)
	mapLayer(t, hd)
	nextEvent[ports.LayerChanged](t, h.events)
	setPermissions(t, h.s, permStore(t, recorderGrant), true)
	expectAttachment(t, hd.c, att, imagecapture.NeferwlCaptureLayerV1EventDetached)
	if l := nextEvent[ports.LayerChanged](t, h.events); len(l.Layers) != 0 {
		t.Fatalf("revoked layer remains mapped: %+v", l)
	}
	if l := nextEvent[ports.CaptureExclusionLayer](t, h.events); l.Attached || l.Layer != layer.Layer {
		t.Fatalf("wrong attachment removed: %+v", l)
	}
	setPermissions(t, h.s, permStore(t, ""), true)
	if close := nextEvent[ports.CaptureSessionClose](t, h.events); close.ID != open.ID {
		t.Fatalf("wrong capture session closed: %+v", close)
	}
	if !h.s.display.Do(func() {
		if h.s.excl != nil || len(h.s.captureSessions) != 0 {
			t.Error("revoked capture retained its session or exclusion")
		}
	}) {
		t.Fatal("display stopped")
	}
}

func TestGetExclusionChecksCurrentPermission(t *testing.T) {
	h := newCaptureHarness(t)
	cc := h.client(t)
	session, ev := cc.session(t, cc.outputSource(t))
	constraints(t, cc, ev)
	h.open(t)
	setPermissions(t, h.s, permStore(t, ""), false)
	_, msgs := cc.exclusion(t, session)
	if m := waitMsg(t, cc.c, msgs); uint32(m.op) != imagecapture.NeferwlCaptureExclusionV1EventFailed || m.numbers[0] != int64(imagecapture.NeferwlCaptureExclusionV1FailureSessionStopped) {
		t.Fatalf("unauthorized exclusion: %+v", m)
	}
	if !h.s.display.Do(func() {
		if h.s.excl != nil {
			t.Error("unauthorized exclusion occupied the slot")
		}
	}) {
		t.Fatal("display stopped")
	}
}

func TestCaptureVerdictIgnoresUnrelatedExpiry(t *testing.T) {
	grim, other := listedExe(t, "grim"), listedExe(t, "other")
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	store := permStore(t, permLine(grim.Path, domain.CapCapture)+other.Path+" capture until="+until.Format(time.RFC3339)+"\n")
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
	peer.EXPECT().Exe(pidfd).Return(grim, 42, nil).Once()
	h, _ := authHarness(t, store, peer)
	h.client(t)
	c := h.lastClient(t)
	clk := portsmocks.NewMockClock(t)
	clk.EXPECT().Now().Return(until).Once()
	var granted, cached bool
	if !h.s.display.Do(func() {
		granted = h.s.mayCapture(c)
		h.s.clock = clk
		cached = h.s.mayCaptureFrame(c)
	}) || !granted || !cached {
		t.Fatalf("unrelated expiry invalidated the capture grant: initial=%v cached=%v", granted, cached)
	}
}

// The allow-all line grants every cap to an unlisted client.
func TestPermissionAllowAllLine(t *testing.T) {
	path := permFile(t, permissions.AllowAllLine+"\n")
	store := permissions.NewStoreOwnedBy(path, uint32(os.Getuid()), clock.System{}, logging.For(t.Context(), "permissions"))
	h, _ := authHarness(t, store, nil)
	a := h.client(t)
	req, ok := h.accepted(t, a.captureWlr(t))
	if !ok {
		t.Fatal("allow-all did not allow capture")
	}
	h.complete(t, req, 0)
}
