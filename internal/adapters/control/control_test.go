package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/adapters/xkb"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
	"github.com/stretchr/testify/mock"
)

//testpolicy:realtime Unix socket exchanges and server shutdown need bounded waits outside synctest.
func TestProtocol(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session", "control.sock")
	s, err := Listen(path, workspaceid.WithPrefix("test"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for path, want := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("permissions %s: %v %v", path, info, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan ports.ControlRequest)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	exchange := func(line string) map[string]json.RawMessage {
		t.Helper()
		if _, err := conn.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		data, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	hello := exchange(`{"id":"hello","op":"hello"}`)
	if string(hello["id"]) != `"hello"` || string(hello["ok"]) != "true" || string(hello["v"]) != "1" {
		t.Fatal(hello)
	}
	// A line that is not JSON has no id to echo: null.
	if bad := exchange(`{broken`); string(bad["id"]) != "null" || string(bad["error"]) != `"bad-request"` {
		t.Fatal(bad)
	}
	if long := exchange(`{"id":9,"op":"do","action":"none","timeout":"6m"}`); string(long["detail"]) != `"timeout exceeds 5m"` {
		t.Fatal(long)
	}
	// The id is optional and echoed as null.
	if anon := exchange(`{"op":"hello"}`); string(anon["id"]) != "null" || string(anon["ok"]) != "true" {
		t.Fatal(anon)
	}
	var commands []command
	if err := json.Unmarshal(hello["commands"], &commands); err != nil {
		t.Fatal(err)
	}
	if len(commands) != len(domain.Commands()) || commands[0].Name != domain.Commands()[0].Name || len(commands[0].Caps) == 0 {
		t.Fatal(commands)
	}
	for i, spec := range domain.Commands() {
		if commands[i].Kind != spec.Kind.String() {
			t.Errorf("command %q kind = %q, want %q", spec.Name, commands[i].Kind, spec.Kind.String())
		}
	}
	var caps []string
	if err := json.Unmarshal(hello["caps"], &caps); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(caps, []string{"read", "act", "input", "capture", "admin"}) {
		t.Fatal(caps)
	}
	for _, line := range []string{`{broken`, `{"id":2,"op":"unknown"}`, `{"id":3,"op":"do","action":"none","wait":"bad"}`, `{"id":4,"op":"do","action":"none","until":"bad"}`, `{"id":5,"op":"do","action":"none","timeout":"bad"}`, `{"id":5,"op":"do","action":"none","timeout":"6m"}`, `{"op":"do"}`, `{"id":9,"op":"do","action":"none","target":"a"}`, `{"id":9,"op":"do","action":"none","target":"mark:"}`, `{"id":9,"op":"do","action":"none","target":"mark:a b"}`, `{"id":9,"op":"do","action":"none","target":"mark:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, `{"id":9,"op":"do","action":"none","target":""}`} {
		got := exchange(line)
		if string(got["error"]) != `"bad-request"` || string(got["ok"]) != "false" {
			t.Fatal(got)
		}
	}
	coreDone := make(chan struct{})
	go func() {
		defer close(coreDone)
		for i := 0; i < 3; i++ {
			select {
			case message := <-out:
				switch req := message.(type) {
				case ports.ControlDo:
					if req.Action != "none" || req.Caps != domain.CapsAll || cap(req.Reply) != 1 {
						t.Errorf("do: %+v", req)
					}
					if i == 0 {
						if req.Wait != domain.WaitPresented || req.Timeout != 2*time.Second || req.Until == nil || req.Until.Kind != domain.UntilFocused || req.Until.AppID != "foot" || req.Target != "a" {
							t.Errorf("explicit: %+v", req)
						}
					} else if req.Wait != domain.DefaultWait || req.Timeout != 10*time.Second || req.Until != nil || req.Target != "" {
						t.Errorf("defaults: %+v", req)
					}
					// Core may reach less than the requested level; preserve its report.
					timedOut := ""
					if i == 1 {
						timedOut = ports.ControlErrTimeout
					}
					req.Reply <- ports.ControlReply{Done: domain.WaitCommitted, Err: timedOut, Diff: domain.StateDiff{FocusFrom: 1, FocusTo: 2, FocusChanged: true}, Late: []domain.WindowID{3}}
				case ports.ControlQuery:
					if req.What != "state" || req.Caps != domain.CapsAll || cap(req.Reply) != 1 {
						t.Errorf("query: %+v", req)
					}
					req.Reply <- ports.ControlReply{Done: domain.WaitCommitted, State: domain.State{Outputs: []domain.OutputState{{Name: "A", WorkspaceID: 7}}}}
				default:
					t.Errorf("unexpected %T", message)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	got := exchange(`{"id":6,"op":"do","action":"none","wait":"presented","until":"focused app_id=foot","timeout":"2s","target":"mark:a"}`)
	if string(got["id"]) != "6" || string(got["done"]) != `"committed"` || string(got["ok"]) != "true" {
		t.Fatal(got)
	}
	if _, present := got["error"]; present {
		t.Fatalf("successful reply includes error: %s", got["error"])
	}
	var d map[string]any
	if err := json.Unmarshal(got["diff"], &d); err != nil {
		t.Fatal(err)
	}
	if d["focus_from"] != float64(1) || d["focus_to"] != float64(2) || d["focus_changed"] != true {
		t.Fatal(d)
	}
	got = exchange(`{"id":7,"op":"do","action":"none"}`)
	if string(got["error"]) != `"timeout"` || string(got["late"]) != "[3]" {
		t.Fatal(got)
	}
	got = exchange(`{"id":8,"op":"query","what":"state"}`)
	var state struct {
		Outputs []struct {
			WorkspaceID string `json:"workspace_id"`
		}
	}
	if err := json.Unmarshal(got["state"], &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Outputs) != 1 || state.Outputs[0].WorkspaceID != "test-7" {
		t.Fatal(state)
	}
	<-coreDone
	// Leave one request awaiting core forever; cancellation must release it.
	if _, err := conn.Write([]byte("{\"id\":9,\"op\":\"query\",\"what\":\"state\"}\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-out:
	case <-time.After(10 * time.Second):
		t.Fatal("request not received")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestListenPreservesLiveSocketAndFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	ids := workspaceid.WithPrefix("test")
	s, err := Listen(path, ids, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if other, err := Listen(path, ids, Options{}); err == nil {
		_ = other.Close()
		t.Fatal("replaced live listener")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if other, err := Listen(path, ids, Options{}); err == nil {
		_ = other.Close()
		t.Fatal("replaced regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "keep" {
		t.Fatal(string(data), err)
	}
}

func TestListenRemovesStaleSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Listen(path, workspaceid.WithPrefix("test"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

//testpolicy:realtime Socket reads and cancellation completion are bounded real I/O waits.
func TestConnectionOrderingAndClose(t *testing.T) {
	s, err := Listen(filepath.Join(t.TempDir(), "control.sock"), workspaceid.WithPrefix("test"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan ports.ControlRequest, 2)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("{\"id\":1,\"op\":\"query\",\"what\":\"state\"}\n{\"id\":2,\"op\":\"query\",\"what\":\"state\"}\n")); err != nil {
		t.Fatal(err)
	}
	var first ports.ControlQuery
	select {
	case req := <-out:
		first = req.(ports.ControlQuery)
	case <-time.After(10 * time.Second):
		t.Fatal("first request missing")
	}
	// A second connection's hello is an I/O barrier while the first awaits core.
	barrier, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = barrier.Close() }()
	if err := barrier.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := barrier.Write([]byte("{\"id\":0,\"op\":\"hello\"}\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(barrier).ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	select {
	case <-out:
		t.Fatal("read next request before core replied")
	default:
	}
	first.Reply <- ports.ControlReply{}
	reader := bufio.NewReader(conn)
	if _, err := reader.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-out:
		req.(ports.ControlQuery).Reply <- ports.ControlReply{}
	case <-time.After(10 * time.Second):
		t.Fatal("second request missing")
	}
	if _, err := reader.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	// Both handlers now block reading; Close must release them and the accept loop.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not stop Run")
	}
}

//testpolicy:realtime A real Unix socket verifies the reply is written before shutdown cancellation.
func TestQuitReplyBeforeShutdown(t *testing.T) {
	s, err := Listen(filepath.Join(t.TempDir(), "control.sock"), workspaceid.WithPrefix("quit"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out := make(chan ports.ControlRequest)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("{\"op\":\"do\",\"action\":\"quit\"}\n")); err != nil {
		t.Fatal(err)
	}
	var req ports.ControlDo
	select {
	case message := <-out:
		req = message.(ports.ControlDo)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if req.Wait != domain.DefaultWait {
		t.Fatalf("wait: %v", req.Wait)
	}
	req.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	s.WaitQuitReplies(ctx)
	cancel()
	var response reply
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if !response.OK || response.Done != "committed" {
		t.Fatalf("reply: %+v", response)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// grantsRig is a server whose peer identity and grants are mocked.
type grantsRig struct {
	t      *testing.T
	out    chan ports.ControlRequest
	addr   string
	conn   net.Conn
	reader *bufio.Reader

	mu     sync.Mutex
	exe    string
	ino    uint64
	exeErr error
	grants map[string]domain.Caps
	seen   []ports.Peer
}

func (r *grantsRig) setExe(exe string) { r.mu.Lock(); r.exe = exe; r.mu.Unlock() }

// setIno changes the inode of the file the peer runs, whatever its path says.
func (r *grantsRig) setIno(ino uint64) { r.mu.Lock(); r.ino = ino; r.mu.Unlock() }
func (r *grantsRig) grant(exe string, caps domain.Caps) {
	r.mu.Lock()
	r.grants[exe] = caps
	r.mu.Unlock()
}

func newGrantsRig(t *testing.T, pidfdErr error) *grantsRig {
	t.Helper()
	return newGrantsRigEvents(t, pidfdErr, nil, nil)
}

// newGrantsRigEvents is newGrantsRig with a subscription event source.
func newGrantsRigEvents(t *testing.T, pidfdErr error, events <-chan domain.StateEvent, input <-chan struct{}) *grantsRig {
	t.Helper()
	return newGrantsRigOpts(t, pidfdErr, Options{Events: events, UserInput: input})
}

// newGrantsRigOpts is newGrantsRig with extra options; the rig sets
// Permissions, resolver and Keymap.
func newGrantsRigOpts(t *testing.T, pidfdErr error, opts Options) *grantsRig {
	t.Helper()
	r := &grantsRig{t: t, out: make(chan ports.ControlRequest), grants: map[string]domain.Caps{}, ino: 9}
	resolver := newMockpeerResolver(t)
	if pidfdErr != nil {
		resolver.EXPECT().Pidfd(mock.Anything).Return(nil, pidfdErr).Once()
	} else {
		resolver.EXPECT().Pidfd(mock.Anything).RunAndReturn(func(int) (*os.File, error) { return os.Open(os.DevNull) }).Once()
		resolver.EXPECT().Exe(mock.Anything).RunAndReturn(func(*os.File) (peerexe.ExeFile, int, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return peerexe.ExeFile{Path: r.exe, Dev: 7, Ino: r.ino}, 4242, r.exeErr
		})
	}
	grants := portsmocks.NewMockPermissions(t)
	grants.EXPECT().Caps(mock.Anything).RunAndReturn(func(p ports.Peer) domain.Caps {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.seen = append(r.seen, p)
		if p.ExeErr != nil || p.Exe == "" { // as the real store does
			return 0
		}
		return r.grants[p.Exe]
	}).Maybe() // never asked about a peer that is unidentified or no longer the pinned one
	// Listen owns the keymap and closes it with the server.
	km, err := xkb.New(xkb.RMLVO{Layout: "us"})
	if err != nil {
		if strings.Contains(err.Error(), "libxkbcommon.so.0") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	opts.Permissions, opts.resolver, opts.Keymap = grants, resolver, km
	s, err := Listen(filepath.Join(t.TempDir(), "control.sock"), workspaceid.WithPrefix("test"), opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, r.out) }()
	r.addr = s.listener.Addr().String()
	t.Cleanup(func() {
		if r.conn != nil {
			_ = r.conn.Close()
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
		_ = s.Close()
	})
	return r
}

// connect dials on the first request, not in newGrantsRig: the server pins the
// peer's executable when it accepts, so tests set it before connecting.
func (r *grantsRig) connect() {
	r.t.Helper()
	if r.conn != nil {
		return
	}
	conn, err := net.Dial("unix", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}
	r.conn = conn
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		r.t.Fatal(err)
	}
	r.reader = bufio.NewReader(conn)
}

func (r *grantsRig) exchange(line string) map[string]json.RawMessage {
	r.t.Helper()
	r.connect()
	if _, err := r.conn.Write([]byte(line + "\n")); err != nil {
		r.t.Fatal(err)
	}
	data, err := r.reader.ReadBytes('\n')
	if err != nil {
		r.t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(data, &got); err != nil {
		r.t.Fatal(err)
	}
	return got
}

// forbidden checks that line is refused and that core never saw it.
func (r *grantsRig) forbidden(line string) {
	r.t.Helper()
	got := r.exchange(line)
	if string(got["error"]) != `"forbidden"` || string(got["ok"]) != "false" {
		r.t.Fatalf("%s = %v", line, got)
	}
	select {
	case m := <-r.out:
		r.t.Fatalf("%s reached core: %T", line, m)
	default:
	}
}

func (r *grantsRig) hello() (caps []string, commands []string) {
	r.t.Helper()
	got := r.exchange(`{"id":1,"op":"hello"}`)
	if string(got["ok"]) != "true" {
		r.t.Fatal(got)
	}
	var list []command
	if err := json.Unmarshal(got["caps"], &caps); err != nil {
		r.t.Fatal(err)
	}
	if err := json.Unmarshal(got["commands"], &list); err != nil {
		r.t.Fatal(err)
	}
	for _, c := range list {
		commands = append(commands, c.Name)
	}
	return caps, commands
}

const (
	exeReader = "/usr/bin/reader"
	exeOther  = "/usr/bin/other"
)

func TestGrantsReadOnlyPeer(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapRead)
	caps, commands := r.hello()
	if !reflect.DeepEqual(caps, []string{"read"}) || !reflect.DeepEqual(commands, []string{"state", "subscribe"}) {
		t.Fatalf("caps %v commands %v", caps, commands)
	}
	r.mu.Lock()
	if len(r.seen) == 0 || r.seen[0].Exe != exeReader || r.seen[0].PID != 4242 || r.seen[0].ExeErr != nil {
		t.Fatalf("peer = %+v", r.seen)
	}
	r.mu.Unlock()
	for _, line := range []string{
		`{"id":2,"op":"inject","kind":"key","combo":"a"}`,
		`{"id":3,"op":"shot"}`,
		`{"id":4,"op":"shot","every_frame":true}`,
		`{"id":5,"op":"shot","stop":true}`,
		`{"id":6,"op":"do","action":"none"}`,
		`{"id":7,"op":"do","action":"none","shot":true}`,
		`{"id":8,"op":"output-add","mode":"800x600"}`,
		`{"id":9,"op":"output-rm","name":"X"}`,
	} {
		r.forbidden(line)
	}
	// The one granted op still works, and core sees the peer's caps.
	go func() {
		m := <-r.out
		q, ok := m.(ports.ControlQuery)
		if !ok || q.Caps != domain.CapRead {
			t.Errorf("query = %#v", m)
			return
		}
		q.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	}()
	if got := r.exchange(`{"id":10,"op":"query","what":"state"}`); string(got["ok"]) != "true" {
		t.Fatal(got)
	}
}

func TestGrantsActPeerCannotCapture(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapAct)
	r.forbidden(`{"id":1,"op":"do","action":"none","shot":true}`)
	r.forbidden(`{"id":2,"op":"query","what":"state"}`)
	r.forbidden(`{"id":3,"op":"inject","kind":"key","combo":"a"}`)
}

// The executable is pinned at accept: a peer that connects as an unlisted
// program and later runs a listed one (execve, or a child sharing the socket
// of a parent that exec'ed) does not borrow the caps of the program it became.
func TestGrantsPeerIsPinnedAtAccept(t *testing.T) {
	t.Run("unlisted at accept, admin later", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe("/usr/bin/unlisted")
		r.grant(exeReader, domain.CapsAll)
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		r.setExe(exeReader)
		r.forbidden(`{"id":2,"op":"query","what":"state"}`)
		r.forbidden(`{"id":3,"op":"inject","kind":"key","combo":"a"}`)
		if caps, commands := r.hello(); len(caps) != 0 || len(commands) != 0 {
			t.Fatalf("caps %v commands %v", caps, commands)
		}
	})
	t.Run("listed at accept, another program later", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapRead|domain.CapInput)
		r.grant(exeOther, domain.CapRead)
		if caps, _ := r.hello(); !reflect.DeepEqual(caps, []string{"read", "input"}) {
			t.Fatalf("caps = %v", caps)
		}
		r.setExe(exeOther)
		r.forbidden(`{"id":2,"op":"query","what":"state"}`)
		if caps, _ := r.hello(); len(caps) != 0 {
			t.Fatalf("after execve caps = %v", caps)
		}
		// Back to the pinned program: the caps return, nothing was granted anew.
		r.setExe(exeReader)
		if caps, _ := r.hello(); !reflect.DeepEqual(caps, []string{"read", "input"}) {
			t.Fatalf("caps = %v", caps)
		}
	})
	t.Run("same path, another file", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapRead)
		if caps, _ := r.hello(); !reflect.DeepEqual(caps, []string{"read"}) {
			t.Fatalf("caps = %v", caps)
		}
		r.setIno(10)
		r.forbidden(`{"id":2,"op":"query","what":"state"}`)
	})
}

func TestGrantsRevokedOnOpenConnection(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapRead)
	go func() {
		q := (<-r.out).(ports.ControlQuery)
		q.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	}()
	if got := r.exchange(`{"id":1,"op":"query","what":"state"}`); string(got["ok"]) != "true" {
		t.Fatal(got)
	}
	r.grant(exeReader, 0) // policy reload
	r.forbidden(`{"id":2,"op":"query","what":"state"}`)
	if caps, _ := r.hello(); len(caps) != 0 {
		t.Fatalf("caps = %v", caps)
	}
	r.grant(exeReader, domain.CapRead) // and granted again
	go func() {
		q := (<-r.out).(ports.ControlQuery)
		q.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	}()
	if got := r.exchange(`{"id":3,"op":"query","what":"state"}`); string(got["ok"]) != "true" {
		t.Fatal(got)
	}
}

func TestGrantsZeroCapsRefuseEverythingButHello(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader) // not listed
	caps, commands := r.hello()
	if len(caps) != 0 || len(commands) != 0 {
		t.Fatalf("caps %v commands %v", caps, commands)
	}
	if string(r.exchange(`{"op":"hello"}`)["caps"]) != "[]" {
		t.Fatal("caps must be an empty list, not null")
	}
	for _, line := range []string{
		`{"id":2,"op":"query","what":"state"}`,
		`{"id":3,"op":"do","action":"none"}`,
		`{"id":4,"op":"inject","kind":"key","combo":"a"}`,
		`{"id":5,"op":"shot"}`,
		`{"id":6,"op":"shot","every_frame":true}`,
		`{"id":7,"op":"output-add","mode":"800x600"}`,
		`{"id":8,"op":"output-rm","name":"X"}`,
		`{"id":9,"op":"unknown"}`,
		`{"id":10}`,
	} {
		r.forbidden(line)
	}
}

func TestGrantsUnidentifiedPeerHoldsNothing(t *testing.T) {
	t.Run("exe error", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapsAll)
		// Resolved at accept, the executable was already deleted.
		r.mu.Lock()
		r.exeErr = peerexe.ErrExeDeleted
		r.mu.Unlock()
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.seen) != 0 {
			t.Fatalf("grants asked about an unidentified peer: %+v", r.seen)
		}
	})
	t.Run("exe error after accept", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapsAll)
		if caps, _ := r.hello(); len(caps) == 0 {
			t.Fatal("no caps at accept")
		}
		r.mu.Lock()
		r.exeErr = peerexe.ErrExeDeleted
		r.mu.Unlock()
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
	})
	t.Run("no pidfd", func(t *testing.T) {
		r := newGrantsRig(t, peerexe.ErrNoPidfd)
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.seen) != 0 {
			t.Fatalf("grants asked about an unidentified peer: %+v", r.seen)
		}
	})
}

// Without permissions (a headless session) every client holds every cap, the
// peer is never identified and nothing is reported as denied.
func TestNilPermissionsGiveCapsAll(t *testing.T) {
	resolver := newMockpeerResolver(t) // no expectation: any call fails the test
	denials := make(chan domain.PermissionDenial, 4)
	s, err := Listen(filepath.Join(t.TempDir(), "control.sock"), workspaceid.WithPrefix("test"), Options{resolver: resolver, Denials: denials})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan ports.ControlRequest)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
	}()
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	if _, err := conn.Write([]byte("{\"op\":\"hello\"}\n")); err != nil {
		t.Fatal(err)
	}
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var hello struct {
		Caps     []string
		Commands []command
	}
	if err := json.Unmarshal(line, &hello); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hello.Caps, []string{"read", "act", "input", "capture", "admin"}) || len(hello.Commands) != len(domain.Commands()) {
		t.Fatalf("hello = %+v", hello)
	}
	go func() {
		q := (<-out).(ports.ControlQuery)
		if q.Caps != domain.CapsAll {
			t.Errorf("caps = %v", q.Caps)
		}
		q.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	}()
	if _, err := conn.Write([]byte("{\"id\":1,\"op\":\"query\",\"what\":\"state\"}\n")); err != nil {
		t.Fatal(err)
	}
	if line, err = reader.ReadBytes('\n'); err != nil || !json.Valid(line) {
		t.Fatalf("%s %v", line, err)
	}
	if len(denials) != 0 {
		t.Fatalf("denials = %d, want 0", len(denials))
	}
}

// replyKeys runs line and returns the keys of the reply, answered by core with
// a state, a diff and late windows, as a real reply is.
func (r *grantsRig) replyKeys(line string) map[string]json.RawMessage {
	r.t.Helper()
	go func() {
		m := <-r.out
		full := ports.ControlReply{Done: domain.WaitCommitted, State: domain.State{Windows: []domain.WindowState{{ID: 7, AppID: "secret-app"}}}, Diff: domain.StateDiff{Mapped: []domain.WindowID{7}}, Late: []domain.WindowID{7}}
		switch q := m.(type) {
		case ports.ControlDo:
			q.Reply <- full
		case ports.ControlInject:
			q.Admission <- ports.ControlAdmission{}
			q.Reply <- full
		case ports.ControlQuery:
			q.Reply <- full
		case ports.ControlOutput:
			q.Reply <- full
		}
	}()
	return r.exchange(line)
}

func TestGrantsReplyWithoutReadCarriesNoState(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps domain.Caps
		line string
	}{
		{"do with act", domain.CapAct, `{"id":1,"op":"do","action":"none"}`},
		{"inject with input", domain.CapInput, `{"id":1,"op":"inject","kind":"key","combo":"a"}`},
		{"output with admin", domain.CapAdmin, `{"id":1,"op":"output-rm","name":"X"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGrantsRig(t, nil)
			r.setExe(exeReader)
			r.grant(exeReader, tc.caps)
			got := r.replyKeys(tc.line)
			if string(got["ok"]) != "true" || string(got["done"]) != `"committed"` {
				t.Fatal(got)
			}
			for _, key := range []string{"state", "diff", "late"} {
				if _, present := got[key]; present {
					t.Errorf("%s leaked: %s", key, got[key])
				}
			}
		})
	}
	t.Run("with read", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapAct|domain.CapRead)
		got := r.replyKeys(`{"id":1,"op":"do","action":"none"}`)
		if !strings.Contains(string(got["state"]), "secret-app") || string(got["late"]) != "[7]" || !strings.Contains(string(got["diff"]), "7") {
			t.Fatalf("state, diff or late missing: %v", got)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		r := newGrantsRig(t, nil)
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapAct)
		got := r.exchange(`{"id":1,"op":"query","what":"state"}`)
		if string(got["error"]) != `"forbidden"` || got["state"] != nil {
			t.Fatal(got)
		}
	})
}

func TestGrantsUntilNeedsRead(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapAct|domain.CapInput)
	r.forbidden(`{"id":1,"op":"do","action":"none","until":"window-mapped app_id=foot"}`)
	r.forbidden(`{"id":2,"op":"inject","kind":"key","combo":"a","until":"focused app_id=foot"}`)
	// Without until, the same requests pass.
	got := r.replyKeys(`{"id":3,"op":"do","action":"none"}`)
	if string(got["ok"]) != "true" {
		t.Fatal(got)
	}
	// With read, until is allowed.
	r.grant(exeReader, domain.CapAct|domain.CapRead)
	go func() {
		m := <-r.out
		if d, ok := m.(ports.ControlDo); !ok || d.Until == nil {
			t.Errorf("message = %#v", m)
			return
		}
		m.(ports.ControlDo).Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	}()
	if got := r.exchange(`{"id":4,"op":"do","action":"none","until":"window-mapped app_id=foot"}`); string(got["ok"]) != "true" {
		t.Fatal(got)
	}
}

// startConnRig runs a server with the given options on a real socket.
func startConnRig(t *testing.T, opts Options) (*Server, chan ports.ControlRequest) {
	t.Helper()
	s, err := Listen(filepath.Join(t.TempDir(), "control.sock"), workspaceid.WithPrefix("test"), opts)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan ports.ControlRequest)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Run(ctx, out)
	}()
	t.Cleanup(func() {
		cancel()
		_ = s.Close()
		<-done
	})
	return s, out
}

//testpolicy:realtime real Unix socket disconnect and write timeout
func nextRequest(t *testing.T, out <-chan ports.ControlRequest) ports.ControlRequest {
	t.Helper()
	select {
	case req := <-out:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("no request")
		return nil
	}
}

func TestConnectionCloseSendsControlClosed(t *testing.T) {
	s, out := startConnRig(t, Options{})
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(`{"id":1,"op":"do","action":"none","wait":"settled","until":"focused app_id=x"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	do, ok := nextRequest(t, out).(ports.ControlDo)
	if !ok || do.Conn == 0 {
		t.Fatalf("request %+v", do)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	closed, ok := nextRequest(t, out).(ports.ControlClosed)
	if !ok || closed.Conn != do.Conn {
		t.Fatalf("closed %+v for conn %d", closed, do.Conn)
	}
}

//testpolicy:realtime real Unix socket disconnect and write timeout
func TestHalfCloseStillGetsReply(t *testing.T) {
	s, out := startConnRig(t, Options{})
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(`{"id":1,"op":"query","what":"state"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	q, ok := nextRequest(t, out).(ports.ControlQuery)
	if !ok {
		t.Fatal("not a query")
	}
	// Past several watcher ticks: a half-close must not cancel the request.
	select {
	case req := <-out:
		t.Fatalf("early %T before the reply", req)
	case <-time.After(3 * watchInterval):
	}
	q.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	data, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil || !strings.Contains(string(data), `"ok":true`) {
		t.Fatalf("reply %q: %v", data, err)
	}
	// The client sees EOF before core reads ControlClosed from out.
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("after the reply: %v, want EOF", err)
	}
	if closed, ok := nextRequest(t, out).(ports.ControlClosed); !ok || closed.Conn == 0 {
		t.Fatalf("closed %+v", closed)
	}
}

func TestWriteTimeoutClosesConnection(t *testing.T) {
	s, out := startConnRig(t, Options{WriteTimeout: 50 * time.Millisecond})
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte(`{"id":1,"op":"query","what":"state"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	q := nextRequest(t, out).(ports.ControlQuery)
	// The client never reads: the reply is far larger than the socket buffers.
	windows := make([]domain.WindowState, 20000)
	for i := range windows {
		windows[i] = domain.WindowState{ID: domain.WindowID(i + 1), AppID: "app.example.Long"}
	}
	q.Reply <- ports.ControlReply{Done: domain.WaitCommitted, State: domain.State{Windows: windows}}
	if _, ok := nextRequest(t, out).(ports.ControlClosed); !ok {
		t.Fatal("no ControlClosed after the write timeout")
	}
}

func TestDoWindowIDTargetWire(t *testing.T) {
	s, out := startConnRig(t, Options{})
	conn, reader := dialRead(t, s)
	write := func(target string) {
		t.Helper()
		if _, err := fmt.Fprintf(conn, "{\"op\":\"do\",\"action\":\"close-window\",\"target\":%q}\n", target); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []string{"id:0", "id:x", "id:", "id:-1", "id:+1", "id:0x1", "id:18446744073709551616"} {
		write(target)
		if got := readObj(t, reader); string(got["error"]) != `"bad-request"` {
			t.Fatalf("target %q: got %v, want bad-request", target, got)
		}
	}
	write("id:18446744073709551615")
	req, ok := nextRequest(t, out).(ports.ControlDo)
	if !ok || req.TargetID != ^domain.WindowID(0) || req.Target != "" {
		t.Fatalf("bad ID target request: %+v", req)
	}
	req.Reply <- ports.ControlReply{Err: ports.ControlErrNoTarget}
	if got := readObj(t, reader); string(got["error"]) != `"no-target"` {
		t.Fatalf("got %v, want no-target", got)
	}
}

// The hello lists only the control caps, in display order, whatever else the
// permissions grant.
func TestGrantsHelloListsControlCapsOnly(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapsEvery)
	if caps, _ := r.hello(); !reflect.DeepEqual(caps, []string{"read", "act", "input", "capture", "admin"}) {
		t.Fatalf("caps = %v", caps)
	}
	r.grant(exeReader, domain.CapCapture|domain.CapRead|domain.CapKeyboard)
	if caps, _ := r.hello(); !reflect.DeepEqual(caps, []string{"read", "capture"}) {
		t.Fatalf("caps = %v", caps)
	}
}

// drainDenials returns what the server has reported so far. The server reports
// before it writes the reply, so after a reply nothing is still on its way.
func drainDenials(ch <-chan domain.PermissionDenial) []domain.PermissionDenial {
	var got []domain.PermissionDenial
	for {
		select {
		case d := <-ch:
			got = append(got, d)
		default:
			return got
		}
	}
}

func TestDenialReportsLowestMissingCap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		caps  domain.Caps
		line  string
		want  domain.Caps
		core  bool // core refuses, not the server
		event bool // a subscribe server
	}{
		{"inject without input", domain.CapRead, `{"id":1,"op":"inject","kind":"key","combo":"a"}`, domain.CapInput, false, false},
		{"output without admin", domain.CapAct, `{"id":1,"op":"output-add","mode":"800x600"}`, domain.CapAdmin, false, false},
		{"query without read", domain.CapAct, `{"id":1,"op":"query","what":"state"}`, domain.CapRead, false, false},
		{"do with shot without capture", domain.CapAct, `{"id":1,"op":"do","action":"none","shot":true}`, domain.CapCapture, false, false},
		{"until without read", domain.CapAct, `{"id":1,"op":"do","action":"none","until":"window-mapped app_id=foot"}`, domain.CapRead, false, false},
		{"nothing granted, lowest of read and act", 0, `{"id":1,"op":"do","action":"none","until":"window-mapped app_id=foot"}`, domain.CapRead, false, false},
		{"subscribe without read", domain.CapAct, `{"id":1,"op":"subscribe"}`, domain.CapRead, false, true},
		{"core refuses a spawn without admin", domain.CapAct, `{"id":1,"op":"do","action":"spawn foot"}`, domain.CapAdmin, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			denials := make(chan domain.PermissionDenial, 4)
			opts := Options{Denials: denials}
			if tc.event {
				opts.Events = make(chan domain.StateEvent)
			}
			r := newGrantsRigOpts(t, nil, opts)
			r.setExe(exeReader)
			r.grant(exeReader, tc.caps)
			r.setIno(1234)
			if tc.core {
				go func() {
					d := (<-r.out).(ports.ControlDo)
					d.Reply <- ports.ControlReply{Err: ports.ControlErrForbidden}
				}()
				if got := r.exchange(tc.line); string(got["error"]) != `"forbidden"` {
					t.Fatal(got)
				}
			} else {
				r.forbidden(tc.line)
			}
			got := drainDenials(denials)
			if want := []domain.PermissionDenial{{Exe: exeReader, Dev: 7, Ino: 1234, Cap: tc.want}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("denials = %+v, want %+v", got, want)
			}
		})
	}
}

func TestDenialNotReportedForAllowedOrMalformedRequests(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 4)
	r := newGrantsRigOpts(t, nil, Options{Denials: denials})
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapRead)
	r.hello()
	go func() {
		q := (<-r.out).(ports.ControlQuery)
		q.Reply <- ports.ControlReply{Done: domain.WaitCommitted}
	}()
	if got := r.exchange(`{"id":2,"op":"query","what":"state"}`); string(got["ok"]) != "true" {
		t.Fatal(got)
	}
	if got := r.exchange(`{"id":3,"op":"unknown"}`); string(got["error"]) != `"bad-request"` {
		t.Fatal(got)
	}
	if got := drainDenials(denials); len(got) != 0 {
		t.Fatalf("denials = %+v", got)
	}
}

// A full channel drops the report: the refusal is answered at once.
func TestDenialDroppedWhenChannelFull(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 1)
	first := domain.PermissionDenial{Exe: "/usr/bin/first", Cap: domain.CapAct}
	denials <- first
	r := newGrantsRigOpts(t, nil, Options{Denials: denials})
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapRead)
	r.forbidden(`{"id":1,"op":"inject","kind":"key","combo":"a"}`)
	r.forbidden(`{"id":2,"op":"shot"}`)
	if got := drainDenials(denials); !reflect.DeepEqual(got, []domain.PermissionDenial{first}) {
		t.Fatalf("denials = %+v", got)
	}
}

// Without a channel the refusal is answered as before.
func TestDenialNilChannel(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapRead)
	r.forbidden(`{"id":1,"op":"inject","kind":"key","combo":"a"}`)
}

// A peer whose executable is unknown is refused but never reported: there is
// no executable to name.
func TestDenialUnknownExeReportsNothing(t *testing.T) {
	t.Run("exe error at accept", func(t *testing.T) {
		denials := make(chan domain.PermissionDenial, 4)
		r := newGrantsRigOpts(t, nil, Options{Denials: denials})
		r.setExe(exeReader)
		r.mu.Lock()
		r.exeErr = peerexe.ErrExeDeleted
		r.mu.Unlock()
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		if got := drainDenials(denials); len(got) != 0 {
			t.Fatalf("denials = %+v", got)
		}
	})
	t.Run("exe error after accept", func(t *testing.T) {
		denials := make(chan domain.PermissionDenial, 4)
		r := newGrantsRigOpts(t, nil, Options{Denials: denials})
		r.setExe(exeReader)
		r.grant(exeReader, domain.CapAct)
		r.hello()
		r.mu.Lock()
		r.exeErr = peerexe.ErrExeDeleted
		r.mu.Unlock()
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		if got := drainDenials(denials); len(got) != 0 {
			t.Fatalf("denials = %+v", got)
		}
	})
	t.Run("another program since accept", func(t *testing.T) {
		denials := make(chan domain.PermissionDenial, 4)
		r := newGrantsRigOpts(t, nil, Options{Denials: denials})
		r.setExe(exeReader)
		r.grant(exeOther, domain.CapRead)
		r.hello()
		r.setExe(exeOther)
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		if got := drainDenials(denials); len(got) != 0 {
			t.Fatalf("denials = %+v", got)
		}
	})
	t.Run("no pidfd", func(t *testing.T) {
		denials := make(chan domain.PermissionDenial, 4)
		r := newGrantsRigOpts(t, peerexe.ErrNoPidfd, Options{Denials: denials})
		r.forbidden(`{"id":1,"op":"query","what":"state"}`)
		if got := drainDenials(denials); len(got) != 0 {
			t.Fatalf("denials = %+v", got)
		}
	})
}

func TestWaylandOnlyPeerHasNoControlCaps(t *testing.T) {
	r := newGrantsRig(t, nil)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapKeyboard)
	r.forbidden(`{"id":1,"op":"unknown"}`)
}

func TestUnknownOpWithUntilDoesNotReportDenial(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 1)
	r := newGrantsRigOpts(t, nil, Options{Denials: denials})
	r.setExe(exeReader)
	r.forbidden(`{"id":1,"op":"unknown","until":"window-mapped app_id=foot"}`)
	if got := drainDenials(denials); len(got) != 0 {
		t.Fatalf("unknown op reported denials: %+v", got)
	}
}
