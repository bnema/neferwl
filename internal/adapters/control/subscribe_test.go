package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/adapters/statewire"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

// subClient is the reading end of one subscription over net.Pipe.
type subClient struct {
	r      *bufio.Reader
	server net.Conn
	client net.Conn
	closed chan struct{}
}

func (c *subClient) line(t *testing.T) string {
	t.Helper()
	data, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v (%q)", err, data)
	}
	return data
}

func (c *subClient) decode(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(c.line(t)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// join subscribes a new pipe, with caps from caps.
func join(t *testing.T, ctx context.Context, h *hub, caps capsSource) (*subClient, error) {
	t.Helper()
	server, client := net.Pipe()
	c := &subClient{r: bufio.NewReader(client), server: server, client: client, closed: make(chan struct{})}
	err := h.subscribe(ctx, server, caps, nil, func() { _ = server.Close(); close(c.closed) })
	if err != nil {
		_ = server.Close()
		_ = client.Close()
		return nil, err
	}
	t.Cleanup(func() { _ = client.Close() })
	return c, nil
}

func readCaps(t *testing.T) *mockcapsSource {
	m := newMockcapsSource(t)
	m.EXPECT().caps().Return(domain.CapsAll).Maybe()
	return m
}

func rev(r uint64, windows ...domain.WindowID) domain.StateEvent {
	st := domain.State{Output: "A", Outputs: []domain.OutputState{{Name: "A"}}}
	for _, id := range windows {
		st.Windows = append(st.Windows, domain.WindowState{ID: id})
	}
	return domain.StateEvent{Rev: r, State: st}
}

// hubRig runs a hub in a bubble; call from inside synctest.Test.
func hubRig(t *testing.T, security ports.SessionSecurity) (*hub, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		synctest.Wait()
	})
	return newHub(workspaceid.WithPrefix("test"), security, 2*time.Second), ctx
}

func TestHubLateJoinerGetsReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		h.publish(rev(1))
		h.publish(rev(2, 7))
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		m := c.decode(t)
		if string(m["event"]) != `"state"` || string(m["rev"]) != "2" || string(m["reset"]) != "true" {
			t.Fatalf("%v", m)
		}
		if _, ok := m["prev"]; ok {
			t.Fatal("reset has prev")
		}
		if _, ok := m["changed"]; ok {
			t.Fatal("reset has changed")
		}
	})
}

func TestHubSkippedRevs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		h.publish(rev(1))
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		// The writer is parked writing rev 1: later revs replace each other.
		synctest.Wait()
		for i := uint64(2); i <= 5; i++ {
			h.publish(rev(i, 7))
		}
		first := c.decode(t)
		if string(first["rev"]) != "1" || string(first["reset"]) != "true" {
			t.Fatalf("%v", first)
		}
		m := c.decode(t)
		if string(m["rev"]) != "5" || string(m["prev"]) != "1" || string(m["changed"]) != `["window"]` {
			t.Fatalf("%v", m)
		}
	})
}

func TestHubSlowSubscriberClosedOthersContinue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		slow, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		fast, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		synctest.Wait()
		for i := uint64(2); i <= 100; i++ {
			h.publish(rev(i)) // never blocks
		}
		// fast reads its parked line, then the latest.
		fast.line(t)
		if m := fast.decode(t); string(m["rev"]) != "100" {
			t.Fatalf("%v", m)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case <-slow.closed:
		default:
			t.Fatal("slow subscriber not closed after its write timeout")
		}
		select {
		case <-fast.closed:
			t.Fatal("fast subscriber closed")
		default:
		}
	})
}

func TestHubLockedLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1, 7))
		c.line(t)
		h.publish(domain.StateEvent{Locked: true})
		if got := c.line(t); got != `{"event":"locked"}`+"\n" || strings.Contains(got, "state") {
			t.Fatalf("%q", got)
		}
		// A joiner while locked gets locked first, no state.
		late, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		if got := late.line(t); got != `{"event":"locked"}`+"\n" {
			t.Fatalf("%q", got)
		}
		h.publish(domain.StateEvent{Rev: 2, State: rev(2, 7, 8).State, Reset: true})
		for _, cl := range []*subClient{c, late} {
			m := cl.decode(t)
			if string(m["rev"]) != "2" || string(m["reset"]) != "true" {
				t.Fatalf("%v", m)
			}
		}
	})
}

func TestHubDesktopGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sec := portsmocks.NewMockSessionSecurity(t)
		sec.EXPECT().Snapshot().Return(domain.SecurityState{Generation: 1, Protected: true})
		desktop, ctx := hubRig(t, sec)
		c, err := join(t, ctx, desktop, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		// Core has not reported the lock yet: the state must not leave.
		desktop.publish(rev(1, 7))
		if got := c.line(t); got != `{"event":"locked"}`+"\n" {
			t.Fatalf("%q", got)
		}
		desktop.publish(rev(2, 7))
		synctest.Wait()
		// Consecutive locked lines are deduplicated: nothing else is pending.
		_ = c.client.SetReadDeadline(time.Now().Add(time.Second))
		if data, err := c.r.ReadString('\n'); err == nil {
			t.Fatalf("extra line %q", data)
		}
	})
	// A headless hub has no security and ignores the lock.
	synctest.Test(t, func(t *testing.T) {
		headless, ctx := hubRig(t, nil)
		c, err := join(t, ctx, headless, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		headless.publish(rev(1, 7))
		if m := c.decode(t); string(m["event"]) != `"state"` {
			t.Fatalf("%v", m)
		}
	})
}

func TestHubCoalescedUnlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		c.line(t)
		h.publish(domain.StateEvent{Locked: true})
		synctest.Wait() // the writer is parked writing locked
		unlock := rev(2)
		unlock.Reset = true
		h.publish(unlock)
		h.publish(rev(3, 7))
		if got := c.line(t); got != `{"event":"locked"}`+"\n" {
			t.Fatalf("%q", got)
		}
		m := c.decode(t)
		if string(m["rev"]) != "3" || string(m["reset"]) != "true" {
			t.Fatalf("%v", m)
		}
		if _, ok := m["prev"]; ok {
			t.Fatal("prev after a lock")
		}
	})
}

func TestHubLostReadEndsStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		caps := newMockcapsSource(t)
		caps.EXPECT().caps().Return(domain.CapsAll).Once()
		caps.EXPECT().caps().Return(domain.CapAct)
		c, err := join(t, ctx, h, caps)
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		c.line(t)
		h.publish(rev(2))
		m := c.decode(t)
		if string(m["event"]) != `"end"` || string(m["error"]) != `"forbidden"` {
			t.Fatalf("%v", m)
		}
		if _, err := c.r.ReadString('\n'); err != io.EOF {
			t.Fatalf("want EOF, got %v", err)
		}
	})
}

func TestHubSubscriberLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		for range maxSubscribers {
			if _, err := join(t, ctx, h, readCaps(t)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := join(t, ctx, h, readCaps(t)); !errors.Is(err, errSubscribersBusy) {
			t.Fatalf("ninth: %v", err)
		}
	})
}

// run moves core's events to the subscribers.
func TestHubRunFeedsSubscribers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		events := make(chan domain.StateEvent, 1)
		input := ports.NewUserInputMailbox()
		go h.run(ctx, events, input)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		events <- rev(1, 7)
		if m := c.decode(t); string(m["rev"]) != "1" || string(m["reset"]) != "true" {
			t.Fatalf("%v", m)
		}
		input.Offer(domain.VirtualInput)
		if got := c.line(t); got != `{"event":"input","virtual":true}`+"\n" {
			t.Fatalf("input line = %q", got)
		}
	})
}

// A stalled hub cannot lose physical input behind a backlog of virtual input.
func TestHubInputMailboxKeepsBothSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		h.publish(rev(1))
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		c.line(t) // Initial reset.
		synctest.Wait()

		input := ports.NewUserInputMailbox()
		for range 100 {
			input.Offer(domain.VirtualInput)
		}
		input.Offer(domain.PhysicalInput)
		go h.run(ctx, nil, input)
		for _, want := range []string{`{"event":"input"}`, `{"event":"input","virtual":true}`} {
			if got := c.line(t); got != want+"\n" {
				t.Fatalf("got %q, want %s", got, want)
			}
		}
		h.publish(rev(2))
		if got := c.decode(t); string(got["rev"]) != "2" {
			t.Fatalf("expected state after one line per source: %v", got)
		}
	})
}

// subRig is a real-socket server with an events source.
func subRig(t *testing.T) (*Server, chan ports.ControlRequest, chan domain.StateEvent) {
	t.Helper()
	events := make(chan domain.StateEvent, 1)
	s, out := startConnRig(t, Options{Events: events})
	return s, out, events
}

func dialRead(t *testing.T, s *Server) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("unix", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

func readObj(t *testing.T, r *bufio.Reader) map[string]json.RawMessage {
	t.Helper()
	data, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSubscribeWire(t *testing.T) {
	s, _, events := subRig(t)
	conn, r := dialRead(t, s)
	write := func(line string) {
		t.Helper()
		if _, err := conn.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"id":1,"op":"hello"}`)
	var commands []command
	hello := readObj(t, r)
	if err := json.Unmarshal(hello["commands"], &commands); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, c := range commands {
		if c.Name == "subscribe" {
			found = true
			if len(c.Caps) != 1 || c.Caps[0] != "read" {
				t.Fatalf("caps %v", c.Caps)
			}
		}
	}
	if !found {
		t.Fatal("hello does not list subscribe")
	}
	write(`{"id":2,"op":"subscribe"}`)
	if ack := readObj(t, r); string(ack["id"]) != "2" || string(ack["ok"]) != "true" {
		t.Fatalf("ack %v", ack)
	}
	events <- rev(1, 7)
	if m := readObj(t, r); string(m["event"]) != `"state"` || string(m["rev"]) != "1" || string(m["reset"]) != "true" {
		t.Fatalf("first line %v", m)
	}
	// Lines after the ack are ignored.
	write(`{"id":3,"op":"query","what":"state"}`)
	events <- rev(2, 7, 8)
	m := readObj(t, r)
	if string(m["event"]) != `"state"` || string(m["rev"]) != "2" || string(m["prev"]) != "1" || string(m["changed"]) != `["window"]` {
		t.Fatalf("event line %v", m)
	}
}

func TestSubscribeSlotsFreedOnClose(t *testing.T) {
	s, out, _ := subRig(t)
	var conns []net.Conn
	for range maxSubscribers {
		conn, r := dialRead(t, s)
		if _, err := conn.Write([]byte(`{"id":1,"op":"subscribe"}` + "\n")); err != nil {
			t.Fatal(err)
		}
		if ack := readObj(t, r); string(ack["ok"]) != "true" {
			t.Fatalf("ack %v", ack)
		}
		conns = append(conns, conn)
	}
	conn, r := dialRead(t, s)
	if _, err := conn.Write([]byte(`{"id":9,"op":"subscribe"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if got := readObj(t, r); string(got["error"]) != `"busy"` {
		t.Fatalf("ninth: %v", got)
	}
	// A refused connection stays in request mode.
	if _, err := conn.Write([]byte(`{"id":10,"op":"hello"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if got := readObj(t, r); string(got["ok"]) != "true" {
		t.Fatalf("hello after busy: %v", got)
	}
	if err := conns[0].Close(); err != nil {
		t.Fatal(err)
	}
	// The server frees the slot before it reports the connection closed.
	if closed, ok := nextRequest(t, out).(ports.ControlClosed); !ok || closed.Conn == 0 {
		t.Fatalf("closed %+v", closed)
	}
	if _, err := conn.Write([]byte(`{"id":11,"op":"subscribe"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if got := readObj(t, r); string(got["ok"]) != "true" {
		t.Fatalf("slot not freed: %v", got)
	}
}

func TestSubscribeForbiddenWithoutRead(t *testing.T) {
	events := make(chan domain.StateEvent, 1)
	r := newGrantsRigEvents(t, nil, events, ports.NewUserInputMailbox())
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapAct)
	r.forbidden(`{"id":1,"op":"subscribe"}`)
	// Still in request mode.
	if got := r.exchange(`{"id":2,"op":"hello"}`); string(got["ok"]) != "true" || string(got["events"]) != `["state","locked","end","input","input-virtual"]` {
		t.Fatal(got)
	}
}

func TestReplyRevOnWire(t *testing.T) {
	s, out, _ := subRig(t)
	conn, r := dialRead(t, s)
	if _, err := conn.Write([]byte(`{"id":1,"op":"query","what":"state"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	q := nextRequest(t, out).(ports.ControlQuery)
	q.Reply <- ports.ControlReply{Done: domain.WaitCommitted, Rev: 42}
	if got := readObj(t, r); string(got["rev"]) != "42" {
		t.Fatalf("rev %v", got)
	}
	// Without read: the reply has no rev key.
	g := newGrantsRigEvents(t, nil, nil, nil)
	g.setExe(exeReader)
	g.grant(exeReader, domain.CapAct)
	g.connect()
	if _, err := g.conn.Write([]byte(`{"id":1,"op":"do","action":"none"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	do := (<-g.out).(ports.ControlDo)
	do.Reply <- ports.ControlReply{Done: domain.WaitCommitted, Rev: 42}
	data, err := g.reader.ReadBytes('\n')
	if err != nil || strings.Contains(string(data), `"rev"`) {
		t.Fatalf("%q %v", data, err)
	}
}

// realisticState is 4 outputs and 30 windows; variant moves one window so
// consecutive states differ.
func realisticState(variant int) domain.State {
	st := domain.State{Output: "OUT-1", Mode: "", StashScope: domain.StashScopeWorkspace}
	for i := range 4 {
		st.Outputs = append(st.Outputs, domain.OutputState{Name: "OUT-" + string(rune('1'+i)), Active: 1, Count: 2, WorkspaceID: uint64(i + 1), Width: 1920, Height: 1080, Scale: 1})
		st.Workspaces = append(st.Workspaces, domain.WorkspaceState{ID: uint64(i + 1), Number: 1, Output: st.Outputs[i].Name, Visible: true, Overflow: "scroll"})
	}
	for i := range 30 {
		w := domain.WindowState{ID: domain.WindowID(i + 1), AppID: "org.example.App", PID: 100 + i, Output: st.Outputs[i%4].Name, Workspace: 1, WorkspaceID: uint64(i%4 + 1), Visible: true, Column: i/4 + 1, Row: 1}
		if i == 0 && variant%2 == 1 {
			w.Marks = "agent"
		}
		st.Windows = append(st.Windows, w)
		ws := &st.Workspaces[i%4]
		ws.Columns = append(ws.Columns, domain.ColumnState{Rect: domain.Rect{X: i * 10, W: 400, H: 800}, Windows: []domain.TileState{{ID: w.ID, Rect: domain.Rect{X: i * 10, W: 400, H: 800}}}})
	}
	st.Window = &st.Windows[0]
	return st
}

// referenceLines encode the way each writer once did: one json.Encoder pass
// of the whole line. The shared encoding must match them byte for byte.
func referenceReset(ev domain.StateEvent, ids *workspaceid.IDs) string {
	var b strings.Builder
	_ = json.NewEncoder(&b).Encode(struct {
		Event string          `json:"event"`
		Rev   uint64          `json:"rev"`
		Reset bool            `json:"reset"`
		State statewire.State `json:"state"`
	}{"state", ev.Rev, true, statewire.FromDomain(ev.State, ids)})
	return b.String()
}

func referenceState(prev uint64, before domain.State, ev domain.StateEvent, ids *workspaceid.IDs) string {
	var b strings.Builder
	_ = json.NewEncoder(&b).Encode(struct {
		Event   string          `json:"event"`
		Rev     uint64          `json:"rev"`
		Prev    uint64          `json:"prev"`
		Changed []string        `json:"changed"`
		State   statewire.State `json:"state"`
	}{"state", ev.Rev, prev, domain.StateChanges(before, ev.State).Names(), statewire.FromDomain(ev.State, ids)})
	return b.String()
}

func TestHubLinesMatchReferenceEncoding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		ids := workspaceid.WithPrefix("test")
		a := domain.StateEvent{Rev: 1, State: realisticState(0)}
		b := domain.StateEvent{Rev: 2, State: realisticState(1)}
		same := domain.StateEvent{Rev: 3, State: realisticState(1)}
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(a)
		if got, want := c.line(t), referenceReset(a, ids); got != want {
			t.Fatalf("reset line differs:\n%s\n%s", got, want)
		}
		h.publish(b)
		if got, want := c.line(t), referenceState(1, a.State, b, ids); got != want {
			t.Fatalf("state line differs:\n%s\n%s", got, want)
		}
		// Nothing differs: changed renders as [].
		h.publish(same)
		got := c.line(t)
		if want := referenceState(2, b.State, same, ids); got != want || !strings.Contains(got, `"changed":[]`) {
			t.Fatalf("empty changed line differs:\n%s\n%s", got, want)
		}
	})
}

// A publish with nobody subscribed encodes nothing.
func TestHubPublishWithoutSubscribersAllocations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := hubRig(t, nil)
		ev := domain.StateEvent{Rev: 1, State: realisticState(0)}
		n := testing.AllocsPerRun(100, func() { h.publish(ev) })
		t.Logf("publish without subscribers allocs = %v", n)
		if n != 0 {
			t.Errorf("publish without subscribers allocs = %v, want 0", n)
		}
	})
}

// Allocation budgets of one published state (4 outputs, 30 windows) going to
// one and to maxSubscribers subscribers. The state is converted and encoded
// once for all of them (about 110 allocations); the rest is each writer's
// deadline timer and the pipe it writes to. Measured: 184 and 198 (at most
// 194 and 207 under -race); each writer encoded the state itself before
// (1658 for eight).
var hubFanOutAllocBudget = map[int]float64{1: 220, maxSubscribers: 240}

// TestHubFanOutAllocations pins what one published state costs with one
// and with every subscriber slot taken.
func TestHubFanOutAllocations(t *testing.T) {
	for _, subs := range []int{1, maxSubscribers} {
		t.Run(strconv.Itoa(subs), func(t *testing.T) { fanOut(t, subs) })
	}
}

func fanOut(t *testing.T, subs int) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		for range subs {
			// A peer without grants, as on a socket with no policy: the
			// production caps source holds every cap and records nothing.
			// A generated mock would add testify's per-call bookkeeping,
			// whose cost depends on the caller's line numbers.
			c, err := join(t, ctx, h, (*connPeer)(nil))
			if err != nil {
				t.Fatal(err)
			}
			go func() { _, _ = io.Copy(io.Discard, c.client) }()
		}
		states := [2]domain.State{realisticState(0), realisticState(1)}
		rev := uint64(0)
		step := func() {
			rev++
			h.publish(domain.StateEvent{Rev: rev, State: states[rev%2]})
			synctest.Wait()
		}
		for range 3 {
			step()
		}
		n := testing.AllocsPerRun(20, step)
		t.Logf("fan-out allocs per published state with %d subscribers = %v", subs, n)
		if n > hubFanOutAllocBudget[subs] {
			t.Errorf("fan-out allocs per published state with %d subscribers = %v, budget %v", subs, n, hubFanOutAllocBudget[subs])
		}
	})
}

// Every category has an entry in the table of changed arrays.
func TestChangedJSONCoversEveryCategory(t *testing.T) {
	all := domain.ChangeFocus | domain.ChangeWindow | domain.ChangeWorkspace | domain.ChangeGeometry | domain.ChangeOther
	if int(all) >= len(changedJSON) {
		t.Fatalf("changedJSON has %d entries, categories reach %d", len(changedJSON), all)
	}
	for c := range changedJSON {
		if want, _ := json.Marshal(domain.StateChange(c).Names()); string(changedJSON[c]) != string(want) {
			t.Fatalf("entry %d = %s, want %s", c, changedJSON[c], want)
		}
	}
}

func TestHubInputCoalescesBeforeState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		synctest.Wait() // Writer is blocked sending the initial reset.
		for range 3 {
			h.input(domain.VirtualInput)
			h.input(domain.PhysicalInput)
		}
		h.publish(rev(2))
		if m := c.decode(t); string(m["reset"]) != "true" {
			t.Fatalf("expected reset first: %v", m)
		}
		if got := c.line(t); got != "{\"event\":\"input\"}\n" {
			t.Fatalf("expected input before state, got %q", got)
		}
		if got := c.line(t); got != `{"event":"input","virtual":true}`+"\n" {
			t.Fatalf("expected virtual input before state, got %q", got)
		}
		if m := c.decode(t); string(m["rev"]) != "2" {
			t.Fatalf("expected state after one line per source: %v", m)
		}
	})
}

func TestHubInputSuppressedByLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		c.line(t)
		h.publish(rev(2))
		synctest.Wait() // Writer is blocked sending state, so input stays pending.
		h.input(domain.VirtualInput)
		h.input(domain.PhysicalInput)
		h.publish(domain.StateEvent{Locked: true})
		h.input(domain.VirtualInput)
		h.input(domain.PhysicalInput)
		if m := c.decode(t); string(m["rev"]) != "2" {
			t.Fatalf("expected in-flight state: %v", m)
		}
		if m := c.decode(t); string(m["event"]) != `"locked"` {
			t.Fatalf("expected lock, not input: %v", m)
		}
		h.input(domain.VirtualInput)
		h.input(domain.PhysicalInput)
		synctest.Wait()
		h.publish(rev(3))
		if m := c.decode(t); string(m["rev"]) != "3" || string(m["reset"]) != "true" {
			t.Fatalf("expected reset, not input: %v", m)
		}
	})
}

// Input pending when the unlock reset is written belongs to before that
// reset's snapshot: the needReset gate drops it rather than sending it first.
func TestHubInputPendingAtUnlockResetDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		c.line(t)
		h.publish(domain.StateEvent{Locked: true})
		synctest.Wait() // The writer is parked writing locked.
		unlock := rev(2)
		unlock.Reset = true
		h.publish(unlock)
		h.input(domain.VirtualInput)
		h.input(domain.PhysicalInput) // Pending together with the unlock reset.
		if got := c.line(t); got != `{"event":"locked"}`+"\n" {
			t.Fatalf("%q", got)
		}
		if m := c.decode(t); string(m["rev"]) != "2" || string(m["reset"]) != "true" {
			t.Fatalf("expected the unlock reset, not input: %v", m)
		}
		synctest.Wait()
		_ = c.client.SetReadDeadline(time.Now().Add(time.Second))
		if data, err := c.r.ReadString('\n'); err == nil {
			t.Fatalf("pending input survived the reset: %q", data)
		}
	})
}

func TestHubInputRequiresRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		caps := newMockcapsSource(t)
		caps.EXPECT().caps().Return(domain.CapRead).Once()
		caps.EXPECT().caps().Return(domain.CapAct)
		c, err := join(t, ctx, h, caps)
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		c.line(t)
		h.input(domain.VirtualInput)
		h.input(domain.PhysicalInput)
		if m := c.decode(t); string(m["event"]) != `"end"` || string(m["error"]) != `"forbidden"` {
			t.Fatalf("expected forbidden end, not input: %v", m)
		}
	})
}

func TestHubInputWithoutSubscribersAllocations(t *testing.T) {
	// The empty-hub path must not even consult security.
	h := newHub(nil, portsmocks.NewMockSessionSecurity(t), 0)
	if got := testing.AllocsPerRun(100, func() { h.input(domain.PhysicalInput) }); got != 0 {
		t.Fatalf("input without subscribers: %g allocations, want 0", got)
	}
}

func TestHubInputRechecksLiveGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var protected bool
		sec := portsmocks.NewMockSessionSecurity(t)
		sec.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState {
			return domain.SecurityState{Protected: protected}
		})
		h, ctx := hubRig(t, sec)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		h.publish(rev(1))
		synctest.Wait() // Keep the writer busy so input is checked after protection starts.
		h.input(domain.VirtualInput)
		h.input(domain.PhysicalInput)
		protected = true
		if m := c.decode(t); string(m["reset"]) != "true" {
			t.Fatalf("expected in-flight reset: %v", m)
		}
		synctest.Wait()
		protected = false
		h.publish(rev(2))
		if m := c.decode(t); string(m["rev"]) != "2" {
			t.Fatalf("expected state, not input: %v", m)
		}
	})
}

func TestHelloStreamEventKinds(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		want string
	}{
		{"state and input", Options{Events: make(chan domain.StateEvent, 1), UserInput: ports.NewUserInputMailbox()}, `["state","locked","end","input","input-virtual"]`},
		{"state only", Options{Events: make(chan domain.StateEvent, 1)}, `["state","locked","end"]`},
		{"input without subscriptions", Options{UserInput: ports.NewUserInputMailbox()}, `[]`},
		{"neither", Options{}, `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := startConnRig(t, tc.opts)
			conn, r := dialRead(t, s)
			if _, err := io.WriteString(conn, "{\"op\":\"hello\"}\n"); err != nil {
				t.Fatal(err)
			}
			if got := string(readObj(t, r)["events"]); got != tc.want {
				t.Fatalf("hello events = %s, want %s", got, tc.want)
			}
		})
	}
}
