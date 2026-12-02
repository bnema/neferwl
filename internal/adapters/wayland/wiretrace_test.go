package wayland

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/zerowrap"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/domain"
	"golang.org/x/sys/unix"
)

// wireTraceServer runs a server whose log goes to out.
func wireTraceServer(t *testing.T, out *lockedBuffer) (*Server, string) {
	t.Helper()
	return wireTraceServerAt(t, out, "info")
}

// wireTraceServerAt runs a server whose log, at level, goes to out.
func wireTraceServerAt(t *testing.T, out *lockedBuffer, level string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	log := zerowrap.New(zerowrap.Config{Level: level, Format: "json", Output: out}).WithField("component", "wayland")
	s, err := New(Options{RuntimeDir: dir, Outputs: domain.Layout{{Info: domain.OutputInfo{Name: "HEADLESS-1", Width: 8, Height: 8}, Width: 8, Height: 8, Scale: 1}}}, Channels{}, log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	run := guardedServerRun(t, s, ctx)
	go func() { done <- run() }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return s, dir
}

// disconnectEntries returns the decoded "client disconnected by the
// compositor" log entries.
func disconnectEntries(t *testing.T, out *lockedBuffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if !strings.Contains(l, `"client disconnected by the compositor"`) {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("bad log line %q: %v", l, err)
		}
		entries = append(entries, e)
	}
	return entries
}

// tracedGone returns a channel closed once the only traced client is
// destroyed. Its destroy listener runs after the trace's own, so the
// disconnect entry is already logged when it fires.
func tracedGone(t *testing.T, s *Server) <-chan struct{} {
	t.Helper()
	gone := make(chan struct{})
	var n int
	if !s.display.Do(func() {
		n = len(s.wireTraces)
		for c := range s.wireTraces {
			c.OnDestroy(func() { close(gone) })
		}
	}) {
		t.Fatal("display stopped")
	}
	if n != 1 {
		t.Fatalf("%d traced clients, want 1", n)
	}
	return gone
}

// waitGone waits for a tracedGone channel.
//
//testpolicy:realtime real Wayland unix socket: the display goroutine destroys the client when it services the connection
func waitGone(t *testing.T, gone <-chan struct{}) {
	t.Helper()
	select {
	case <-gone:
	case <-waylandDeadline(5 * time.Second):
		t.Fatal("client not destroyed")
	}
}

func recentOf(e map[string]any) []string {
	raw, _ := e["recent"].([]any)
	out := make([]string, len(raw))
	for i, r := range raw {
		out[i], _ = r.(string)
	}
	return out
}

// A protocol error logs the error and the client's last messages, ending
// with the request that caused it and the error event.
func TestWireTraceLogsProtocolError(t *testing.T) {
	var out lockedBuffer
	s, dir := wireTraceServer(t, &out)
	c := protocolClient(t, s, dir)
	comp := bindVersion(t, c, "wl_compositor", 3)
	surf := c.AllocateID()
	requestProtocol(t, c, comp, wayland.CompositorRequestCreateSurface, surf)
	registerProtocol(t, c, surf)
	gone := tracedGone(t, s)
	// wl_surface.set_buffer_scale(0) is invalid_scale (error 0).
	requestProtocol(t, c, surf, wayland.SurfaceRequestSetBufferScale, int32(0))
	expectProtocolError(t, c, surf, 0)
	waitGone(t, gone)
	entries := disconnectEntries(t, &out)
	if len(entries) != 1 {
		t.Fatalf("%d disconnect entries, want 1: %s", len(entries), out.String())
	}
	e := entries[0]
	if e["component"] != "wayland" || e["reason"] != "protocol_error" || e["error_object"] != "wl_surface#"+strconv.Itoa(int(surf)) || e["error_code"] != float64(0) || e["error_message"] != "buffer scale must be positive" || e["peer_closed"] != false || e["pid"] != float64(unix.Getpid()) {
		t.Fatalf("entry %v", e)
	}
	recent := recentOf(e)
	n := len(recent)
	if n < 3 || recent[n-2] != "-> wl_surface#"+strconv.Itoa(int(surf))+".set_buffer_scale" || recent[n-1] != "<- wl_display#1.error" {
		t.Fatalf("recent %q", recent)
	}
	// The next client, which may reuse the handle, starts a fresh trace.
	c2 := protocolClient(t, s, dir)
	gone = tracedGone(t, s)
	requestProtocol(t, c2, 999, 0)
	expectProtocolError(t, c2, 1, uint32(wayland.DisplayErrorInvalidObject))
	waitGone(t, gone)
	entries = disconnectEntries(t, &out)
	if len(entries) != 2 {
		t.Fatalf("%d disconnect entries, want 2", len(entries))
	}
	for _, r := range recentOf(entries[1]) {
		if strings.Contains(r, "wl_surface") {
			t.Fatalf("second trace holds the first client's messages: %q", recentOf(entries[1]))
		}
	}
}

// A request libwayland itself rejects (unknown object) is explained too.
func TestWireTraceLogsInvalidObject(t *testing.T) {
	var out lockedBuffer
	s, dir := wireTraceServer(t, &out)
	c := protocolClient(t, s, dir)
	gone := tracedGone(t, s)
	requestProtocol(t, c, 999, 0)
	expectProtocolError(t, c, 1, uint32(wayland.DisplayErrorInvalidObject))
	waitGone(t, gone)
	entries := disconnectEntries(t, &out)
	if len(entries) != 1 || entries[0]["reason"] != "protocol_error" || entries[0]["error_message"] != "invalid object 999" || entries[0]["error_object"] != "wl_display#1" {
		t.Fatalf("entries %v", entries)
	}
}

// A client that closes its connection is not reported.
func TestWireTraceQuietOnClientExit(t *testing.T) {
	var out lockedBuffer
	s, dir := wireTraceServer(t, &out)
	c := protocolClient(t, s, dir)
	bindProtocol(t, c, "wl_compositor")
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	gone := tracedGone(t, s)
	_ = c.Close()
	waitGone(t, gone)
	if entries := disconnectEntries(t, &out); len(entries) != 0 {
		t.Fatalf("logged a client exit: %v", entries)
	}
}

// A client that stops reading is dropped on the next failed send; the trace
// names it while its socket is still open.
func TestWireTraceLogsDroppedClient(t *testing.T) {
	var out lockedBuffer
	s, dir := wireTraceServer(t, &out)
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(dir, s.SocketName()), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	sendSync := func(callback uint32) {
		b := make([]byte, 12)
		binary.NativeEndian.PutUint32(b, 1)          // wl_display
		binary.NativeEndian.PutUint32(b[4:], 12<<16) // size 12, opcode 0 (sync)
		binary.NativeEndian.PutUint32(b[8:], callback)
		if _, err := conn.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	// wl_display.sync and its done + delete_id replies: the client is traced.
	sendSync(2)
	if _, err := io.ReadFull(conn, make([]byte, 24)); err != nil {
		t.Fatal(err)
	}
	gone := tracedGone(t, s)
	// Shutting the read side makes the compositor's next send fail with
	// EPIPE while its end shows no hangup.
	if err := conn.CloseRead(); err != nil {
		t.Fatal(err)
	}
	sendSync(3)
	waitGone(t, gone)
	entries := disconnectEntries(t, &out)
	if len(entries) != 1 || entries[0]["reason"] != reasonDropped || entries[0]["pid"] != float64(unix.Getpid()) {
		t.Fatalf("entries %v\n%s", entries, out.String())
	}
	recent := recentOf(entries[0])
	if n := len(recent); n < 3 || recent[n-3] != "-> wl_display#1.sync" || recent[n-2] != "<- wl_callback#3.done" {
		t.Fatalf("recent %q", recent)
	}
}

// Xwayland is traced from adoption, and named as such: its socketpair was
// created by the compositor, so its peer pid would be the compositor's.
func TestWireTraceNamesXwayland(t *testing.T) {
	var out lockedBuffer
	s, _ := wireTraceServer(t, &out)
	wl := xwaylandPair(t)
	s.AttachXwayland(wl[0])
	gone := tracedGone(t, s)
	b := make([]byte, 8)
	binary.NativeEndian.PutUint32(b, 999) // unknown object
	binary.NativeEndian.PutUint32(b[4:], 8<<16)
	if _, err := unix.Write(wl[1], b); err != nil {
		t.Fatal(err)
	}
	waitGone(t, gone)
	entries := disconnectEntries(t, &out)
	if len(entries) != 1 || entries[0]["client"] != "xwayland" || entries[0]["reason"] != reasonProtocolError {
		t.Fatalf("entries %v", entries)
	}
	if _, ok := entries[0]["pid"]; ok {
		t.Fatalf("xwayland entry has a pid: %v", entries[0])
	}
	if r := recentOf(entries[0]); len(r) != 1 || r[0] != "<- wl_display#1.error" {
		t.Fatalf("recent %q", r)
	}
}

// A client that hangs up after the compositor posted an error is still
// reported, with peer_closed set.
func TestWireTraceProtocolErrorAfterHangup(t *testing.T) {
	var out lockedBuffer
	s, _ := wireTraceServer(t, &out)
	wl := xwaylandPair(t)
	s.AttachXwayland(wl[0]) // a socketpair client traced from adoption
	gone := tracedGone(t, s)
	if !s.display.Do(func() {
		s.xwayland.client.PostImplementationError("test error")
		_ = unix.Close(wl[1])
		wl[1] = -1
	}) {
		t.Fatal("display stopped")
	}
	waitGone(t, gone)
	entries := disconnectEntries(t, &out)
	if len(entries) != 1 || entries[0]["reason"] != reasonProtocolError || entries[0]["peer_closed"] != true || entries[0]["error_message"] != "test error" {
		t.Fatalf("entries %v", entries)
	}
}

// With log.level = error, disconnects are not traced nor logged.
func TestWireTraceOffBelowWarn(t *testing.T) {
	var out lockedBuffer
	s, dir := wireTraceServerAt(t, &out, "error")
	c := protocolClient(t, s, dir)
	requestProtocol(t, c, 999, 0)
	expectProtocolError(t, c, 1, uint32(wayland.DisplayErrorInvalidObject))
	var n int
	if !s.display.Do(func() { n = len(s.wireTraces) }) {
		t.Fatal("display stopped")
	}
	if n != 0 || s.wireTracing {
		t.Fatalf("%d traces with tracing %v", n, s.wireTracing)
	}
	if entries := disconnectEntries(t, &out); len(entries) != 0 {
		t.Fatalf("logged below the level: %v", entries)
	}
}

// Clients destroyed by a shutdown are not reported.
func TestWireTraceQuietOnShutdown(t *testing.T) {
	var out lockedBuffer
	dir := t.TempDir()
	log := zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &out}).WithField("component", "wayland")
	s, err := New(Options{RuntimeDir: dir, Outputs: domain.Layout{{Info: domain.OutputInfo{Name: "HEADLESS-1", Width: 8, Height: 8}, Width: 8, Height: 8, Scale: 1}}}, Channels{}, log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	run := guardedServerRun(t, s, ctx)
	go func() { done <- run() }()
	var runErr error
	stop := sync.OnceFunc(func() { cancel(); runErr = <-done })
	t.Cleanup(stop)
	c := protocolClient(t, s, dir)
	bindProtocol(t, c, "wl_compositor")
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	gone := tracedGone(t, s)
	stop()
	if runErr != nil {
		t.Fatal(runErr)
	}
	waitGone(t, gone)
	if entries := disconnectEntries(t, &out); len(entries) != 0 {
		t.Fatalf("logged a shutdown: %v", entries)
	}
}

func TestWireTraceRing(t *testing.T) {
	var tr wireTrace
	for i := range wireTraceSize + 3 {
		tr.add("wl_surface", "commit", uint32(i), i%2 == 1)
	}
	got := tr.recent()
	if len(got) != wireTraceSize || got[0] != "<- wl_surface#3.commit" || got[len(got)-1] != "-> wl_surface#34.commit" {
		t.Fatalf("recent %q", got)
	}
	var empty wireTrace
	if len(empty.recent()) != 0 {
		t.Fatal("empty trace not empty")
	}
}

func TestPeerState(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fds[0]) }()
	if got := peerState(fds[0]); got != socketOpen {
		t.Fatalf("open socket: %d", got)
	}
	if err := unix.Shutdown(fds[1], unix.SHUT_RD); err != nil {
		t.Fatal(err)
	}
	if got := peerState(fds[0]); got != socketOpen {
		t.Fatalf("peer shut its read side: %d, want open", got)
	}
	_ = unix.Close(fds[1])
	if got := peerState(fds[0]); got != socketHangup {
		t.Fatalf("closed peer: %d, want hangup", got)
	}
}

func TestClientAppIDsBounded(t *testing.T) {
	s := &Server{windows: map[domain.WindowID]*window{}}
	add := func(id string) { s.windows[domain.WindowID(len(s.windows)+1)] = &window{appID: id} }
	add(strings.Repeat("a", maxAppIDLen+10))
	add("dup")
	add("dup")
	ids := s.clientAppIDs(server.Client{})
	slices.Sort(ids)
	if len(ids) != 2 || len(ids[0]) != maxAppIDLen || ids[1] != "dup" {
		t.Fatalf("ids %q", ids)
	}
	for i := range maxLoggedAppIDs {
		add("app" + strconv.Itoa(i))
	}
	if ids := s.clientAppIDs(server.Client{}); len(ids) != maxLoggedAppIDs {
		t.Fatalf("%d ids, want %d", len(ids), maxLoggedAppIDs)
	}
}

// The adapter's per-message work for a traced client: map lookup and ring
// write. The C-to-Go callback itself is measured by purego-libwayland's
// BenchmarkProtocolLogger.
func wireTraceStep(s *Server, c server.Client) {
	s.wireTraceFor(c).add("wl_surface", "commit", 3, false)
}

func wireTraceTestServer() *Server {
	s := &Server{wireTraces: map[server.Client]*wireTrace{}, wireDying: map[server.Client]struct{}{}, wireTracing: true}
	wireTraceStep(s, server.Client{}) // the first message allocates the trace
	return s
}

func TestWireTraceAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates in the background")
	}
	s := wireTraceTestServer()
	if allocs := testing.AllocsPerRun(100, func() { wireTraceStep(s, server.Client{}) }); allocs != 0 {
		t.Fatalf("%.1f allocs per message, want 0", allocs)
	}
}

func BenchmarkWireTrace(b *testing.B) {
	s := wireTraceTestServer()
	b.ReportAllocs()
	for b.Loop() {
		wireTraceStep(s, server.Client{})
	}
}
