package control

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

// join subscribes a new pipe, with caps from the mock source.
func join(t *testing.T, ctx context.Context, h *hub, caps *mockcapsSource) (*subClient, error) {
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
		if _, err := join(t, ctx, h, readCaps(t)); err != errSubscribersBusy {
			t.Fatalf("ninth: %v", err)
		}
	})
}

// run moves core's events to the subscribers.
func TestHubRunFeedsSubscribers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := hubRig(t, nil)
		events := make(chan domain.StateEvent, 1)
		go h.run(ctx, events)
		c, err := join(t, ctx, h, readCaps(t))
		if err != nil {
			t.Fatal(err)
		}
		events <- rev(1, 7)
		if m := c.decode(t); string(m["rev"]) != "1" || string(m["reset"]) != "true" {
			t.Fatalf("%v", m)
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
	r := newGrantsRigEvents(t, nil, events)
	r.setExe(exeReader)
	r.grant(exeReader, domain.CapAct)
	r.forbidden(`{"id":1,"op":"subscribe"}`)
	// Still in request mode.
	if got := r.exchange(`{"id":2,"op":"hello"}`); string(got["ok"]) != "true" {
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
	g := newGrantsRigEvents(t, nil, nil)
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
