package wayland

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/domain"

	source "github.com/bnema/go-wayland-bindings/server/extimagecapturesource"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/zerowrap"
	ext "github.com/bnema/go-wayland-bindings/server/extimagecopycapture"
	"github.com/bnema/neferwl/internal/adapters/captureallow"
	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/wayland/imagecapture"
	"github.com/stretchr/testify/mock"
	"golang.org/x/sys/unix"
)

func allowStore(t *testing.T, content string) *captureallow.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "capture-allow")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return captureallow.NewStoreOwnedBy(path, uint32(os.Getuid()), zerowrap.Default())
}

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

func authHarness(t *testing.T, store *captureallow.Store, peer peerExe) (*admissionHarness, *lockedBuffer) {
	t.Helper()
	var out lockedBuffer
	log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &out}).WithField("component", "wayland")
	return newAdmissionHarnessWith(t, maxCaptureInflight+2, Options{CaptureAllow: store, peer: peer}, log), &out
}

// The executable behind a real client connection from this very process is
// the test binary: a list naming it lets the client capture, one naming
// something else does not. No test double for the peer lookup.
func TestCaptureAllowlistRealPeer(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, out := authHarness(t, allowStore(t, "# mine\n"+self+"\n"), nil)
	a := h.client(t)
	if _, ok := h.accepted(t, a.captureWlr(t)); !ok {
		t.Fatal("listed executable refused")
	}
	if strings.Contains(out.String(), `"message":"capture refused"`) {
		t.Fatalf("log = %s", out.String())
	}

}

func TestCaptureAllowlistRealPeerRefused(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h2, out2 := authHarness(t, allowStore(t, "/usr/bin/grim\n"), nil)
	b := h2.client(t)
	for i := 0; i < 3; i++ {
		if _, ok := h2.accepted(t, b.captureWlr(t)); ok {
			t.Fatal("unlisted executable captured")
		}
	}
	log := out2.String()
	if n := strings.Count(log, `"message":"capture refused"`); n != 1 {
		t.Fatalf("refusal logged %d times, want once per client: %s", n, log)
	}
	for _, want := range []string{`"component":"wayland"`, `"exe":"` + self + `"`, `"pid":` + strconv.Itoa(os.Getpid())} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %s: %s", want, log)
		}
	}
}

// Every capture path asks: wlr-screencopy frames and ext sessions. A refused
// ext session is stopped at once, before any constraint.
func TestCaptureAllowlistEveryPath(t *testing.T) {
	h, _ := authHarness(t, allowStore(t, "/usr/bin/grim\n"), nil)
	a := h.client(t)
	if _, ok := h.accepted(t, a.captureWlr(t)); ok {
		t.Fatal("wlr capture allowed")
	}
	if !a.extSessionStopped(t) {
		t.Fatal("ext session not refused")
	}
}

// extSessionStopped opens an ext capture session and reports whether the
// compositor stopped it at once, as it does for a client that may not capture.
func (a *admissionClient) extSessionStopped(t *testing.T) bool {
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
	return <-events.events == uint16(ext.ExtImageCopyCaptureSessionV1EventStopped)
}

func TestCaptureAllowlistModes(t *testing.T) {
	self, _ := os.Executable()
	tests := []struct {
		name, content string
		want          bool
	}{
		{"star", "*\n", true},
		{"listed", self + "\n", true},
		{"other", "/usr/bin/grim\n", false},
		{"empty", "", false},
		{"invalid", self + "\nnot-absolute\n", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := authHarness(t, allowStore(t, tc.content), nil)
			a := h.client(t)
			_, ok := h.accepted(t, a.captureWlr(t))
			if ok != tc.want {
				t.Fatalf("accepted = %v, want %v", ok, tc.want)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		store := captureallow.NewStoreOwnedBy(filepath.Join(t.TempDir(), "absent"), uint32(os.Getuid()), zerowrap.Default())
		h, _ := authHarness(t, store, nil)
		if _, ok := h.accepted(t, h.client(t).captureWlr(t)); ok {
			t.Fatal("missing file: the built-in list must refuse a client it does not list")
		}
	})
	t.Run("no allowlist", func(t *testing.T) {
		h, _ := authHarness(t, nil, nil)
		if _, ok := h.accepted(t, h.client(t).captureWlr(t)); ok {
			t.Fatal("capture allowed without an allowlist: it must fail closed")
		}
	})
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
func TestCaptureAllowlistResolvesEachRequest(t *testing.T) {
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
	h, out := authHarness(t, allowStore(t, grim.Path+"\n"), peer)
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
	if strings.Contains(out.String(), `"message":"capture refused"`) {
		t.Fatalf("log = %s", out.String())
	}
	peers := func() int {
		n := -1
		h.s.display.Do(func() { n = len(h.s.peers) })
		return n
	}
	if peers() != 1 {
		t.Fatalf("peers = %d", peers())
	}
	disconnected := make(chan struct{}, 1)
	h.s.display.Do(func() {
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

// A program that execs another binary after connecting is judged by the new
// one at its next request; the refusal is logged once per distinct executable.
func TestCaptureAllowlistExecAfterConnect(t *testing.T) {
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
	h, out := authHarness(t, allowStore(t, grim.Path+"\n"), peer)
	a := h.client(t)
	for n, want := range []bool{true, false, false, true, false, false} {
		req, ok := h.accepted(t, a.captureWlr(t))
		if ok != want {
			t.Fatalf("request %d (%s): accepted = %v", n, seq[n].Path, ok)
		}
		if ok {
			h.complete(t, req, 0)
		}
	}
	log := out.String()
	if c := strings.Count(log, `"message":"capture refused"`); c != 2 || !strings.Contains(log, `"exe":"/usr/bin/evil"`) || !strings.Contains(log, `"exe":"/usr/bin/evil2"`) {
		t.Fatalf("want one refusal per distinct executable: %s", log)
	}
}

// Without SO_PEERPIDFD a list policy identifies nobody: fail closed, one Warn.
func TestCaptureAllowlistNoPidfdFailsClosed(t *testing.T) {
	h, out := authHarness(t, allowStore(t, "/usr/bin/grim\n"), linuxPeerExe{noPidfd: true})
	a := h.client(t)
	for i := 0; i < 3; i++ {
		if _, ok := h.accepted(t, a.captureWlr(t)); ok {
			t.Fatal("captured without a pidfd")
		}
	}
	log := out.String()
	if n := strings.Count(log, `"message":"kernel has no SO_PEERPIDFD`); n != 1 || !strings.Contains(log, `"level":"warn"`) {
		t.Fatalf("want one warning: %s", log)
	}
}

func TestCaptureAllowlistNoPidfdDisabled(t *testing.T) {
	// `*` needs no identity.
	h2, _ := authHarness(t, allowStore(t, "*\n"), linuxPeerExe{noPidfd: true})
	if _, ok := h2.accepted(t, h2.client(t).captureWlr(t)); !ok {
		t.Fatal("`*` must not need a pidfd")
	}
}

func TestCaptureAllowlistUnresolvedExecutableRefused(t *testing.T) {
	for name, err := range map[string]error{"deleted": peerexe.ErrExeDeleted, "unknown": errors.New("no such process")} {
		t.Run(name, func(t *testing.T) {
			peer := newMockpeerExe(t)
			pidfd := devNull(t)
			peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
			peer.EXPECT().Exe(pidfd).Return(peerexe.ExeFile{}, 77, err).Times(2)
			h, out := authHarness(t, allowStore(t, "/usr/bin/grim\n"), peer)
			a := h.client(t)
			for i := 0; i < 2; i++ {
				if _, ok := h.accepted(t, a.captureWlr(t)); ok {
					t.Fatal("unresolved executable captured")
				}
			}
			log := out.String()
			if strings.Count(log, `"message":"capture refused"`) != 1 || !strings.Contains(log, `"pid":77`) || !strings.Contains(log, err.Error()) {
				t.Fatalf("log = %s", log)
			}
		})
	}
}

// The check is off for `*`: the executable is never looked up.
func TestCaptureAllowlistDisabledSkipsLookup(t *testing.T) {
	peer := newMockpeerExe(t) // any call fails the test
	h, _ := authHarness(t, allowStore(t, "*\n"), peer)
	if _, ok := h.accepted(t, h.client(t).captureWlr(t)); !ok {
		t.Fatal("refused")
	}
}

//testpolicy:realtime Server.Run waits on its libwayland epoll fd through the netpoller and Do/Post wake it with an eventfd; that wait is not durably blocked, so synctest.Wait hangs even with no client socket (verified)
func TestCaptureAllowlistReloadApplies(t *testing.T) {
	self, _ := os.Executable()
	path := filepath.Join(t.TempDir(), "capture-allow")
	if err := os.WriteFile(path, []byte("/usr/bin/grim\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &lockedBuffer{wrote: make(chan struct{}, 16)}
	log := zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: out}).WithField("component", "captureallow")
	store := captureallow.NewStoreOwnedBy(path, uint32(os.Getuid()), log)
	h, _ := authHarness(t, store, nil)
	a := h.client(t)
	if _, ok := h.accepted(t, a.captureWlr(t)); ok {
		t.Fatal("captured before listing")
	}
	// Store.Run is exercised in its own package; here the swap is direct.
	if err := os.WriteFile(path, []byte(self+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	go func() { _ = store.Run(ctx) }()
	deadline := waylandDeadline(5 * time.Second)
	for !strings.Contains(out.String(), "capture allowlist reloaded") {
		select {
		case <-out.wrote:
		case <-deadline:
			t.Fatal("reload never applied")
		}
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
	if _, err := (linuxPeerExe{noPidfd: true}).Pidfd(fds[0]); !errors.Is(err, peerexe.ErrNoPidfd) {
		t.Fatalf("noPidfd: %v", err)
	}
}

// The exclusion attach asks too: a HUD whose executable is not listed gets
// `unauthorized` even with the right token, while the recorder that owns the
// exclusion (listed) is unaffected.
func TestCaptureAllowlistExclusionAttach(t *testing.T) {
	peer := newMockpeerExe(t)
	// The recorder connects first, the HUD second.
	p1, p2 := devNull(t), devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(p1, nil).Once()
	peer.EXPECT().Pidfd(mock.Anything).Return(p2, nil).Once()
	rec := listedExe(t, "nefercap")
	peer.EXPECT().Exe(p1).Return(rec, 11, nil)
	peer.EXPECT().Exe(p2).Return(peerexe.ExeFile{Path: "/usr/bin/other", Dev: 1, Ino: 9}, 12, nil)
	h := newCaptureHarnessWith(t, func(o *Options, _ *Channels) {
		o.CaptureAllow, o.peer = allowStore(t, rec.Path+"\n"), peer
	})
	_, _, _, _, token := h.exclusionOwner(t)
	hd := h.hud(t, domain.LayerOverlay, 2)
	att := hd.attach(t, token)
	expectAttachment(t, hd.c, att, imagecapture.NeferwlCaptureLayerV1EventFailed, int64(imagecapture.NeferwlCaptureLayerV1FailureUnauthorized))
}

// An ext frame uses the client's latest resolution: after a later wlr request
// failed to resolve the executable, the frame is refused as unknown, not as
// "not in allowlist" with an empty path.
func TestCaptureAllowlistFrameUnknownExecutable(t *testing.T) {
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
	var calls atomic.Int32
	grim := listedExe(t, "grim")
	peer.EXPECT().Exe(pidfd).RunAndReturn(func(*os.File) (peerexe.ExeFile, int, error) {
		if calls.Add(1) == 2 {
			return peerexe.ExeFile{}, 55, errors.New("peer exited")
		}
		return grim, 55, nil
	})
	h, out := authHarness(t, allowStore(t, grim.Path+"\n"), peer)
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

// A peer whose path is listed but whose file is another one (a bind mount
// over the listed path in its own namespace), or has no identity, is refused
// and logged as not the listed file.
func TestCaptureAllowlistListedPathOtherFileRefused(t *testing.T) {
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
			h, out := authHarness(t, allowStore(t, grim.Path+"\n"), peer)
			a := h.client(t)
			if _, ok := h.accepted(t, a.captureWlr(t)); ok {
				t.Fatal("listed path, other file: captured")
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

func frameVerdict(t *testing.T, reload bool) {
	{
		grim := listedExe(t, "grim")
		peer := newMockpeerExe(t)
		pidfd := devNull(t)
		peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
		peer.EXPECT().Exe(pidfd).Return(grim, 4242, nil)
		h, _ := authHarness(t, allowStore(t, grim.Path+"\n"), peer)
		a := h.client(t)
		req, ok := h.accepted(t, a.captureWlr(t))
		if !ok {
			t.Fatal("listed executable refused")
		}
		h.complete(t, req, 0)
		// The file is replaced by another inode at the listed path.
		other := grim.Path + ".new"
		if err := os.WriteFile(other, []byte("new"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(other, grim.Path); err != nil {
			t.Fatal(err)
		}
		h.s.display.Do(func() {
			var c server.Client
			for c = range h.s.peers {
			}
			for range 5 {
				if !h.s.mayCaptureFrame(c) {
					t.Error("frame refused: the session's verdict must be reused")
				}
			}
			if reload {
				h.s.captureAllow = allowStore(t, grim.Path+"\n")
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
}

// A frame decision allocates nothing.
func TestCaptureFrameAllocations(t *testing.T) {
	grim := listedExe(t, "grim")
	peer := newMockpeerExe(t)
	pidfd := devNull(t)
	peer.EXPECT().Pidfd(mock.Anything).Return(pidfd, nil).Once()
	peer.EXPECT().Exe(pidfd).Return(grim, 4242, nil)
	h, _ := authHarness(t, allowStore(t, grim.Path+"\n"), peer)
	a := h.client(t)
	req, ok := h.accepted(t, a.captureWlr(t))
	if !ok {
		t.Fatal("listed executable refused")
	}
	h.complete(t, req, 0)
	h.s.display.Do(func() {
		var c server.Client
		for c = range h.s.peers {
		}
		if n := testing.AllocsPerRun(100, func() { _ = h.s.mayCaptureFrame(c) }); n != 0 {
			t.Errorf("%v allocs per frame decision", n)
		}
	})
}
