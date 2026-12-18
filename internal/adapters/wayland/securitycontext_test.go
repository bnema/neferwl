package wayland

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/securitycontext"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
	"golang.org/x/sys/unix"
)

// sandboxListener is what a sandbox engine prepares: a listening socket and
// the pipe whose hangup ends the context.
type sandboxListener struct {
	path     string
	listen   int // engine's copy; the compositor gets a dup
	closeR   int // goes to the compositor
	closeW   int // the engine keeps it; closing it hangs up closeR
	released bool
}

func newSandboxListener(t *testing.T) *sandboxListener {
	t.Helper()
	// Unix socket paths are short; t.TempDir can be long.
	dir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l := &sandboxListener{path: filepath.Join(dir, "s")}
	if l.listen, err = unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0); err != nil {
		t.Fatal(err)
	}
	if err = unix.Bind(l.listen, &unix.SockaddrUnix{Name: l.path}); err != nil {
		t.Fatal(err)
	}
	if err = unix.Listen(l.listen, 8); err != nil {
		t.Fatal(err)
	}
	var p [2]int
	if err = unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	l.closeR, l.closeW = p[0], p[1]
	t.Cleanup(func() {
		if !l.released {
			_ = unix.Close(l.listen)
		}
		_ = unix.Close(l.closeR)
		if l.closeW >= 0 {
			_ = unix.Close(l.closeW)
		}
	})
	return l
}

// handOver drops the engine's descriptors the compositor has its own copies
// of (the protocol: closing them is the only valid operation afterwards). The
// write end of the pipe stays with the engine.
func (l *sandboxListener) handOver() {
	_ = unix.Close(l.listen)
	_ = unix.Close(l.closeR)
	l.released, l.closeR = true, -1
}

func (l *sandboxListener) hangUp() {
	_ = unix.Close(l.closeW)
	l.closeW = -1
}

func (l *sandboxListener) connect(t *testing.T) *wlturbo.Display {
	t.Helper()
	c, err := wlturbo.Connect(l.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); forgetWireClient(c) })
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	return c
}

// refused reports whether nothing listens on the socket any more.
func (l *sandboxListener) refused() bool {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(fd) }()
	return errors.Is(unix.Connect(fd, &unix.SockaddrUnix{Name: l.path}), unix.ECONNREFUSED)
}

// watchSecurity arms the server's listener-lifecycle seams. created yields the
// client behind each create_listener; done is signalled once a listener
// goroutine has exited and closed its descriptors.
func (h *admissionHarness) watchSecurity(t *testing.T) (created <-chan server.Client, done <-chan struct{}) {
	t.Helper()
	cr, dn := make(chan server.Client, 8), make(chan struct{}, 8)
	if !h.s.display.Do(func() { h.s.securityCreated, h.s.securityDone = cr, dn }) {
		t.Fatal("display stopped")
	}
	return cr, dn
}

// onDestroy returns a channel closed once c is destroyed on the server.
func (h *admissionHarness) onDestroy(t *testing.T, c server.Client) <-chan struct{} {
	t.Helper()
	gone := make(chan struct{})
	if !h.s.display.Do(func() { c.OnDestroy(func() { close(gone) }) }) {
		t.Fatal("display stopped")
	}
	return gone
}

// onlySandboxed returns the one sandboxed server client.
func (h *admissionHarness) onlySandboxed(t *testing.T) server.Client {
	t.Helper()
	var out []server.Client
	if !h.s.display.Do(func() {
		for c := range h.s.sandboxed {
			out = append(out, c)
		}
	}) {
		t.Fatal("display stopped")
	}
	if len(out) != 1 {
		t.Fatalf("sandboxed clients = %d, want 1", len(out))
	}
	return out[0]
}

// contextClient is a client of the main socket with a security context being built.
type contextClient struct {
	c       *wlturbo.Display
	manager uint32
	ctx     uint32
}

func newContextClient(t *testing.T, h *admissionHarness) *contextClient {
	t.Helper()
	c := protocolClient(t, h.s, h.dir)
	return &contextClient{c: c, manager: bindProtocol(t, c, "wp_security_context_manager_v1")}
}

// create sends create_listener with the engine's descriptors.
func (cc *contextClient) create(t *testing.T, listen, closeFD int) {
	t.Helper()
	cc.ctx = cc.c.AllocateID()
	if err := wireRequest(cc.c, cc.manager, uint16(securitycontext.WpSecurityContextManagerV1RequestCreateListener), []int{listen, closeFD}, cc.ctx); err != nil {
		t.Fatal(err)
	}
}

func (cc *contextClient) request(t *testing.T, op uint32, args ...any) {
	t.Helper()
	requestProtocol(t, cc.c, cc.ctx, op, args...)
}

// commit makes a context with an engine, like a Flatpak would, and waits for
// the compositor to have processed it.
func (cc *contextClient) commit(t *testing.T, l *sandboxListener, engine, app string) {
	t.Helper()
	cc.create(t, l.listen, l.closeR)
	cc.request(t, securitycontext.WpSecurityContextV1RequestSetSandboxEngine, engine)
	if app != "" {
		cc.request(t, securitycontext.WpSecurityContextV1RequestSetAppId, app)
	}
	cc.request(t, securitycontext.WpSecurityContextV1RequestCommit)
	if err := cc.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	l.handOver()
}

func (h *admissionHarness) sandboxedCount() int {
	n := -1
	h.s.display.Do(func() { n = len(h.s.sandboxed) })
	return n
}

// A client that connects through a committed context is sandboxed: it cannot
// capture, while a client of the main socket still can (the test binary is listed here).
func TestSecurityContextSandboxedClientCannotCapture(t *testing.T) {
	h := newAdmissionHarnessWith(t, maxCaptureInflight+2, Options{Permissions: allowAllForTest(t, domain.CapCapture)}, logging.For(context.Background(), "wayland"))
	plain := h.client(t)
	if w := toplevelMapper(t, plain.c, h.events)(); w.Sandbox != "" {
		t.Fatalf("plain sandbox = %q", w.Sandbox)
	}

	l := newSandboxListener(t)
	cc := newContextClient(t, h)
	cc.commit(t, l, "org.flatpak", "org.example.App")

	sandboxed := h.clientOn(t, l.connect(t))
	if w := toplevelMapper(t, sandboxed.c, h.events)(); w.Sandbox != "org.example.App" {
		t.Fatalf("sandbox = %q", w.Sandbox)
	}
	if _, ok := h.accepted(t, plain.captureWlr(t)); !ok {
		t.Fatal("plain client refused")
	}
	// adopt tags the client in the same display call that creates it, before
	// the client's first roundtrip is answered.
	if n := h.sandboxedCount(); n != 1 {
		t.Fatalf("sandboxed clients = %d, want 1", n)
	}
	gone := h.onDestroy(t, h.onlySandboxed(t))
	for i := 0; i < 2; i++ {
		if _, ok := h.accepted(t, sandboxed.captureWlr(t)); ok {
			t.Fatal("sandboxed wlr capture allowed")
		}
	}
	if !sandboxed.extSessionStopped(t) {
		t.Fatal("sandboxed ext capture allowed")
	}
	// The committing client is not sandboxed by it, and is unaffected.
	if _, ok := h.accepted(t, plain.captureWlr(t)); !ok {
		t.Fatal("plain client refused after the context")
	}
	// The tag goes with the client.
	_ = sandboxed.c.Close()
	<-gone // the tag's own OnDestroy was registered first and has run
	if n := h.sandboxedCount(); n != 0 {
		t.Fatalf("sandboxed clients after hangup = %d, want 0", n)
	}
}

// Sandboxed clients refuse even when the permissions file lists them, and
// report no denial: granting would not help.
func TestSecurityContextOverridesPermissions(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 8)
	h, out := authHarnessWith(t, Options{Permissions: allowAllForTest(t, domain.CapCapture), Denials: denials})
	l := newSandboxListener(t)
	newContextClient(t, h).commit(t, l, "org.flatpak", "")
	c := h.clientOn(t, l.connect(t))
	if w := toplevelMapper(t, c.c, h.events)(); w.Sandbox != "org.flatpak" {
		t.Fatalf("sandbox engine fallback = %q", w.Sandbox)
	}
	if _, ok := h.accepted(t, c.captureWlr(t)); ok {
		t.Fatal("sandboxed client captured while listed")
	}
	if !strings.Contains(out.String(), `"reason":"sandboxed client"`) {
		t.Fatalf("log = %s", out.String())
	}
	if d := drainDenials(denials); len(d) != 0 {
		t.Fatalf("denials = %+v", d)
	}
}

// The listener keeps serving after the client that created it is gone, takes
// several connections, and stops when close_fd hangs up.
func TestSecurityContextListenerLifecycle(t *testing.T) {
	h := newAdmissionHarness(t, maxCaptureInflight+2)
	created, listenerDone := h.watchSecurity(t)
	l := newSandboxListener(t)
	cc := newContextClient(t, h)
	cc.commit(t, l, "org.flatpak", "org.example.App")
	creator := <-created
	creatorGone := h.onDestroy(t, creator)
	_ = cc.c.Close() // the protocol: the listener outlives the client that made it
	<-creatorGone
	a, b := h.clientOn(t, l.connect(t)), h.clientOn(t, l.connect(t))
	if n := h.sandboxedCount(); n != 2 {
		t.Fatalf("sandboxed clients = %d, want 2", n)
	}
	for _, c := range []*admissionClient{a, b} {
		if _, ok := h.accepted(t, c.captureWlr(t)); ok {
			t.Fatal("sandboxed client captured")
		}
	}
	if h.s.securityLive.Load() != 1 {
		t.Fatalf("listeners = %d", h.s.securityLive.Load())
	}
	l.hangUp()
	<-listenerDone
	if h.s.securityLive.Load() != 0 || !l.refused() {
		t.Fatalf("listener left behind: live=%d refused=%v", h.s.securityLive.Load(), l.refused())
	}
	// Clients already connected are untouched.
	if err := a.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
}

// Compositor shutdown ends the listeners and closes their sockets.
//
//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestSecurityContextStopsWithTheCompositor(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{RuntimeDir: dir}, Channels{}, logging.For(context.Background(), "wayland"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	run := guardedServerRun(t, s, ctx)
	go func() { done <- run() }()
	defer cancel()
	c := protocolClient(t, s, dir)
	manager := bindProtocol(t, c, "wp_security_context_manager_v1")
	l := newSandboxListener(t)
	id := c.AllocateID()
	if err := wireRequest(c, manager, uint16(securitycontext.WpSecurityContextManagerV1RequestCreateListener), []int{l.listen, l.closeR}, id); err != nil {
		t.Fatal(err)
	}
	requestProtocol(t, c, id, securitycontext.WpSecurityContextV1RequestSetSandboxEngine, "org.flatpak")
	requestProtocol(t, c, id, securitycontext.WpSecurityContextV1RequestCommit)
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	l.handOver()
	// Commit counts the listener on the display goroutine, before the roundtrip.
	if s.securityLive.Load() != 1 {
		t.Fatalf("listeners = %d, want 1", s.securityLive.Load())
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-waylandDeadline(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if s.securityLive.Load() != 0 || !l.refused() {
		t.Fatalf("listener left behind: live=%d refused=%v", s.securityLive.Load(), l.refused())
	}
}

// Destroying a context that was never committed closes the descriptors: the
// socket stops listening.
func TestSecurityContextDestroyBeforeCommit(t *testing.T) {
	h := newAdmissionHarness(t, 2)
	l := newSandboxListener(t)
	cc := newContextClient(t, h)
	cc.create(t, l.listen, l.closeR)
	if err := cc.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	l.handOver()
	if l.refused() {
		t.Fatal("socket stopped listening before the context was destroyed")
	}
	cc.request(t, securitycontext.WpSecurityContextV1RequestDestroy)
	if err := cc.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	// release runs when the display destroys the context, before the roundtrip.
	if !l.refused() {
		t.Fatal("descriptors not closed on destroy")
	}
	if h.s.securityLive.Load() != 0 {
		t.Fatal("an uncommitted context listens")
	}
}

func TestSecurityContextErrors(t *testing.T) {
	const (
		ctxAlreadyUsed = uint32(securitycontext.WpSecurityContextV1ErrorAlreadyUsed)
		ctxAlreadySet  = uint32(securitycontext.WpSecurityContextV1ErrorAlreadySet)
		ctxInvalidMeta = uint32(securitycontext.WpSecurityContextV1ErrorInvalidMetadata)
	)
	engine := uint32(securitycontext.WpSecurityContextV1RequestSetSandboxEngine)
	app := uint32(securitycontext.WpSecurityContextV1RequestSetAppId)
	inst := uint32(securitycontext.WpSecurityContextV1RequestSetInstanceId)
	commit := uint32(securitycontext.WpSecurityContextV1RequestCommit)
	type step struct {
		op  uint32
		arg []any
	}
	tests := []struct {
		name  string
		steps []step
		code  uint32
	}{
		{"engine twice", []step{{engine, []any{"a"}}, {engine, []any{"b"}}}, ctxAlreadySet},
		{"app id twice", []step{{app, []any{"a"}}, {app, []any{"b"}}}, ctxAlreadySet},
		{"instance id twice", []step{{inst, []any{"a"}}, {inst, []any{"b"}}}, ctxAlreadySet},
		{"empty engine", []step{{engine, []any{""}}}, ctxInvalidMeta},
		{"control characters", []step{{app, []any{"a\x01b"}}}, ctxInvalidMeta},
		{"oversized", []step{{app, []any{strings.Repeat("x", maxSecurityMetadata+1)}}}, ctxInvalidMeta},
		{"commit without engine", []step{{commit, nil}}, ctxInvalidMeta},
		{"set after commit", []step{{engine, []any{"a"}}, {commit, nil}, {app, []any{"a"}}}, ctxAlreadyUsed},
		{"commit twice", []step{{engine, []any{"a"}}, {commit, nil}, {commit, nil}}, ctxAlreadyUsed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdmissionHarness(t, 2)
			l := newSandboxListener(t)
			cc := newContextClient(t, h)
			cc.create(t, l.listen, l.closeR)
			for _, s := range tc.steps {
				cc.request(t, s.op, s.arg...)
			}
			expectProtocolError(t, cc.c, cc.ctx, tc.code)
			l.handOver()
		})
	}
}

func TestSecurityContextInvalidListenFD(t *testing.T) {
	h := newAdmissionHarness(t, 2)
	// A connected socket, a regular pipe and a datagram socket listen on nothing.
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(pair[1]) }()
	dgram, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dgram) }()
	pipe := make([]int, 2)
	if err := unix.Pipe2(pipe, unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(pipe[1]) }()
	for name, fd := range map[string]int{"connected": pair[0], "datagram": dgram, "pipe": pipe[0]} {
		t.Run(name, func(t *testing.T) {
			cc := newContextClient(t, h)
			r, w := mustPipe(t)
			defer func() { _ = unix.Close(w) }()
			cc.create(t, fd, r)
			expectProtocolError(t, cc.c, cc.manager, uint32(securitycontext.WpSecurityContextManagerV1ErrorInvalidListenFd))
			_ = unix.Close(r)
		})
	}
}

func mustPipe(t *testing.T) (r, w int) {
	t.Helper()
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	return p[0], p[1]
}

// A sandboxed client may bind the manager (binding every global is common)
// but create_listener is the nested error.
func TestSecurityContextNestedForbidden(t *testing.T) {
	h := newAdmissionHarness(t, 2)
	l := newSandboxListener(t)
	newContextClient(t, h).commit(t, l, "org.flatpak", "")
	c := l.connect(t)
	manager := bindProtocol(t, c, "wp_security_context_manager_v1")
	if n := h.sandboxedCount(); n != 1 {
		t.Fatalf("sandboxed clients = %d, want 1", n)
	}
	inner := newSandboxListener(t)
	id := c.AllocateID()
	if err := wireRequest(c, manager, uint16(securitycontext.WpSecurityContextManagerV1RequestCreateListener), []int{inner.listen, inner.closeR}, id); err != nil {
		t.Fatal(err)
	}
	expectProtocolError(t, c, manager, uint32(securitycontext.WpSecurityContextManagerV1ErrorNested))
	// The compositor closed its copies: nothing listens on the inner socket
	// once ours goes too.
	inner.handOver()
	// CreateListener closes its copies before it posts the error.
	if !inner.refused() {
		t.Fatal("inner socket still listening")
	}
}
