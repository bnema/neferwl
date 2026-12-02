package wayland

import (
	"slices"
	"strconv"
	"strings"

	"bnema.dev/purego-libwayland/server"
	"golang.org/x/sys/unix"
)

// wireTraceSize is how many recent messages each client keeps.
const wireTraceSize = 32

// wireEntry is one logged message. iface and name point into the
// process-lifetime interface tables, so recording one does not allocate.
type wireEntry struct {
	iface, name string
	id          uint32
	event       bool
}

// wireTrace keeps a client's last messages so a disconnect the client did
// not ask for can be explained after the fact: libwayland only logs "error
// in client communication (pid N)" and keeps no record of the cause.
type wireTrace struct {
	ring  [wireTraceSize]wireEntry
	next  int
	total uint64
	// xwayland marks the Xwayland connection: its socketpair was created
	// by the compositor, so its peer pid is the compositor's.
	xwayland bool
	// The wl_display.error sent to the client, if any.
	errSet     bool
	errObject  string
	errCode    uint32
	errMessage string
}

func (t *wireTrace) add(iface, name string, id uint32, event bool) {
	t.ring[t.next] = wireEntry{iface: iface, name: name, id: id, event: event}
	t.next = (t.next + 1) % wireTraceSize
	t.total++
}

// recent renders the kept messages, oldest first: "-> wl_surface#3.commit"
// for a request, "<- wl_display#1.error" for an event.
func (t *wireTrace) recent() []string {
	n := min(t.total, wireTraceSize)
	out := make([]string, 0, n)
	for i := range int(n) {
		e := t.ring[(t.next-int(n)+i+wireTraceSize)%wireTraceSize]
		dir := "-> "
		if e.event {
			dir = "<- "
		}
		out = append(out, dir+e.iface+"#"+strconv.FormatUint(uint64(e.id), 10)+"."+e.name)
	}
	return out
}

// traceWire is the display's protocol logger. It runs for every request and
// event on the display goroutine.
func (s *Server) traceWire(m server.ProtocolMessage) {
	t := s.wireTraceFor(m.Client())
	if t == nil {
		return
	}
	event := m.Direction == server.ProtocolEvent
	iface, name := m.Interface(), m.Name()
	t.add(iface, name, m.ObjectID(), event)
	if event && !t.errSet && iface == "wl_display" && name == "error" {
		t.errSet = true
		t.errObject = m.ArgObjectInterface(0) + "#" + strconv.FormatUint(uint64(m.ArgObjectID(0)), 10)
		t.errCode, t.errMessage = m.Arg(1).Uint(), m.Arg(2).String()
	}
}

// wireTraceFor returns c's trace, starting one on its first message. In the
// steady state this is one map lookup; a new client costs the ring and its
// destroy listener. It returns nil for a client being destroyed: libwayland
// still sends it delete_id events after its destroy listeners ran.
func (s *Server) wireTraceFor(c server.Client) *wireTrace {
	if !s.wireTracing {
		return nil
	}
	if t := s.wireTraces[c]; t != nil {
		return t
	}
	if _, dying := s.wireDying[c]; dying {
		return nil
	}
	t := &wireTrace{}
	s.wireTraces[c] = t
	c.OnDestroy(func() { s.wireClientGone(c, t) })
	return t
}

// Disconnect reasons. They describe what the compositor saw, not a cause
// libwayland reports: it destroys a client after a protocol error, a failed
// read, send or flush, and logs no detail.
const (
	// The compositor posted wl_display.error. It wins over a later hangup:
	// the client may have quit after the error was queued.
	reasonProtocolError = "protocol_error"
	// The client was destroyed while it still had the socket open: most
	// often a failed send or flush (a full buffer), or a read error.
	reasonDropped = "dropped"
	// The socket reported an error instead of a hangup, or its state could
	// not be read.
	reasonSocketError = "socket_error"
)

// wireClientGone runs when libwayland destroys a client, before its
// resources and socket go. It logs the client's last messages unless the
// client hung up itself or the whole display is going away.
func (s *Server) wireClientGone(c server.Client, t *wireTrace) {
	// Ignore the client until its destruction is over; the handle may then
	// be reused by a new client.
	delete(s.wireTraces, c)
	s.wireDying[c] = struct{}{}
	s.display.Post(func() { delete(s.wireDying, c) })
	if s.display.Closing() || (s.ctx != nil && s.ctx.Err() != nil) {
		return // shutting down: every client goes
	}
	state := socketClosed
	if fd, err := c.FD(); err == nil {
		state = peerState(fd)
	}
	var reason string
	switch {
	case t.errSet:
		reason = reasonProtocolError
	case state == socketHangup:
		return // the client quit or died: nothing to explain
	case state == socketError || state == socketClosed:
		reason = reasonSocketError
	default:
		reason = reasonDropped
	}
	ev := s.log.Warn().Str("reason", reason)
	if t.xwayland {
		ev = ev.Str("client", "xwayland")
	} else {
		ev = ev.Int("pid", c.PID())
	}
	ev = ev.Strs("app_ids", s.clientAppIDs(c)).Uint64("messages", t.total).Strs("recent", t.recent())
	if t.errSet {
		ev = ev.Str("error_object", t.errObject).Uint32("error_code", t.errCode).Str("error_message", t.errMessage).Bool("peer_closed", state == socketHangup)
	}
	ev.Msg("client disconnected by the compositor")
}

type socketState int

const (
	socketOpen   socketState = iota
	socketHangup             // the peer closed or shut down its end
	socketError              // POLLERR or POLLNVAL without a hangup
	socketClosed             // no descriptor, or poll failed: state unknown
)

// peerState polls a client socket without waiting.
func peerState(fd int) socketState {
	fds := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}}
	for {
		n, err := unix.Poll(fds[:], 0)
		if err == unix.EINTR {
			continue
		}
		switch r := fds[0].Revents; {
		case err != nil:
			return socketClosed
		case n == 0:
			return socketOpen
		case r&(unix.POLLRDHUP|unix.POLLHUP) != 0:
			return socketHangup
		case r&(unix.POLLERR|unix.POLLNVAL) != 0:
			return socketError
		}
		return socketOpen
	}
}

// Bounds on the app IDs a disconnect entry lists: they are client strings.
const (
	maxLoggedAppIDs = 8
	maxAppIDLen     = 128
)

// clientAppIDs lists the distinct app_ids of a client's toplevels, bounded.
func (s *Server) clientAppIDs(c server.Client) []string {
	var ids []string
	for _, w := range s.windows {
		if w.appID == "" || w.client() != c {
			continue
		}
		id := w.appID
		if len(id) > maxAppIDLen {
			id = strings.ToValidUTF8(id[:maxAppIDLen], "")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
			if len(ids) == maxLoggedAppIDs {
				break
			}
		}
	}
	return ids
}
