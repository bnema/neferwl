// Package control serves the v1 JSON-lines control protocol on a Unix socket.
package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/statewire"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/adapters/xkb"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// Server owns a control listener. Requests on each connection are processed in
// order: the next line is read only after the preceding core reply is sent.
// Options supplies a dedicated control keymap, never the physical input map.
// Listen takes ownership of Keymap on success. The server takes ownership of
// each map it receives from Keymaps; producers own any maps left in the channel
// after shutdown. Security is sampled before every translated event.
type Options struct {
	FramesDir string
	Shooter   *Shooter
	Keymap    *xkb.Keymap
	Keymaps   <-chan *xkb.Keymap
	Security  ports.SessionSecurity
	// Permissions decides the caps of each connection, per request. Nil gives
	// every client domain.CapsAll, as a headless session does.
	Permissions ports.Permissions
	// Denials receives a report each time the server refuses a request of an
	// identified peer as forbidden. Sends never block: a report is dropped
	// when the channel is full or nil.
	Denials chan<- domain.PermissionDenial
	// Events carries the core's published states to subscribers; nil
	// refuses the subscribe op.
	Events <-chan domain.StateEvent
	// UserInput carries rate-limited non-control input to subscribers.
	UserInput <-chan domain.UserInput

	// resolver identifies peers when Permissions is set; tests replace it.
	resolver peerResolver

	// WriteTimeout bounds every write to a connection; a peer that does not
	// read is closed. Zero means 2 s.
	WriteTimeout time.Duration
}

// defaultWriteTimeout bounds a write to a connection when Options.WriteTimeout
// is 0.
const defaultWriteTimeout = 2 * time.Second

// watchInterval is how often a connection whose reader stopped is checked for
// a full close.
const watchInterval = 100 * time.Millisecond

type Server struct {
	framesDir    string
	shooter      *Shooter
	quitMu       sync.Mutex
	quitReplies  map[chan struct{}]struct{}
	injectMu     sync.Mutex
	injector     *injector
	keymaps      <-chan *xkb.Keymap
	permissions  ports.Permissions
	denials      chan<- domain.PermissionDenial
	resolver     peerResolver
	listener     *net.UnixListener
	ids          *workspaceid.IDs
	events       <-chan domain.StateEvent
	userInput    <-chan domain.UserInput
	hub          *hub
	done         chan struct{}
	conns        atomic.Uint64 // last connection id handed out
	writeTimeout time.Duration
	once         sync.Once
	err          error
}

// Listen creates a private socket using the same workspace IDs as statefile.
// An existing socket is removed only when connecting proves it has no listener.
// Listen owns opts.Shooter: it is stopped when Listen fails, else by Close.
func Listen(path string, ids *workspaceid.IDs, opts Options) (s *Server, err error) {
	if opts.Shooter != nil {
		defer func() {
			if err != nil {
				opts.Shooter.close()
			}
		}()
	}
	return listen(path, ids, opts)
}

func listen(path string, ids *workspaceid.IDs, opts Options) (*Server, error) {
	if ids == nil {
		return nil, errors.New("workspace IDs are required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("control path is not a socket: %s", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			return nil, errors.Join(fmt.Errorf("control socket already listening: %s", path), conn.Close())
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	s := &Server{listener: listener, ids: ids, done: make(chan struct{})}
	s.framesDir = opts.FramesDir
	s.shooter = opts.Shooter
	s.keymaps = opts.Keymaps
	s.permissions = opts.Permissions
	s.denials = opts.Denials
	s.writeTimeout = opts.WriteTimeout
	if s.writeTimeout <= 0 {
		s.writeTimeout = defaultWriteTimeout
	}
	if opts.Events != nil {
		// Only a desktop session (Permissions set) suspends streams under a lock.
		var security ports.SessionSecurity
		if opts.Permissions != nil {
			security = opts.Security
		}
		s.events = opts.Events
		s.userInput = opts.UserInput
		s.hub = newHub(ids, security, s.writeTimeout)
	}
	if s.shooter != nil {
		s.shooter.security = opts.Security
	}
	s.resolver = opts.resolver
	if s.resolver == nil {
		s.resolver = linuxPeerResolver{}
	}
	if opts.Keymap != nil {
		s.injector = newInjector(opts.Keymap, opts.Security)
	}
	return s, nil
}

// Close stops acceptance and all active connections. It is safe to call twice.
func (s *Server) Close() error {
	s.once.Do(func() {
		close(s.done)
		if s.shooter != nil {
			s.shooter.close()
		}
		s.err = s.listener.Close()
		s.injectMu.Lock()
		defer s.injectMu.Unlock()
		if s.injector != nil {
			s.injector.km.Close()
			s.injector = nil
		}
	})
	return s.err
}

// WaitQuitReplies lets shutdown flush outstanding quit replies before cancelling
// control connections. The caller bounds the wait in case a peer stops reading.
func (s *Server) WaitQuitReplies(ctx context.Context) {
	s.quitMu.Lock()
	pending := make([]chan struct{}, 0, len(s.quitReplies))
	for done := range s.quitReplies {
		pending = append(pending, done)
	}
	s.quitMu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) trackQuit() func() {
	done := make(chan struct{})
	s.quitMu.Lock()
	if s.quitReplies == nil {
		s.quitReplies = make(map[chan struct{}]struct{})
	}
	s.quitReplies[done] = struct{}{}
	s.quitMu.Unlock()
	return func() {
		s.quitMu.Lock()
		delete(s.quitReplies, done)
		close(done)
		s.quitMu.Unlock()
	}
}

// Run accepts connections until cancellation or Close, waiting for handlers to exit.
func (s *Server) Run(ctx context.Context, out chan<- ports.ControlRequest) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	if s.hub != nil {
		workers.Go(func() { s.hub.run(ctx, s.events, s.userInput) })
	}
	log := logging.For(ctx, "control")
	log.Info().Str("path", s.listener.Addr().String()).Msg("listening")
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() {
				// The context hook below may have closed it already.
				if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					log.Warn().Err(err).Msg("close control connection")
				}
			}()
			connCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				select {
				case <-s.done:
					cancel()
				case <-connCtx.Done():
				}
			}()
			stop := context.AfterFunc(connCtx, func() { _ = conn.Close() })
			defer stop()
			cred, ok := peerCred(conn)
			if !ok || cred.Uid != uint32(os.Getuid()) {
				log.Warn().Msg("peer rejected")
				return
			}
			peer := newConnPeer(conn, s.permissions, s.resolver, int(cred.Pid))
			defer peer.close()
			s.serve(ctx, connCtx, cancel, conn, out, peer)
		}()
	}
}

type request struct {
	EveryFrame bool            `json:"every_frame"`
	Stop       bool            `json:"stop"`
	Name       string          `json:"name"`
	Mode       string          `json:"mode"`
	EDIDID     *string         `json:"edid_id"`
	Outputs    []string        `json:"outputs"`
	Inline     bool            `json:"inline"`
	Raw        bool            `json:"raw"`
	Shot       json.RawMessage `json:"shot"`
	ID         json.RawMessage `json:"id"`
	// conn is the connection id, set by serve; never on the wire.
	conn    uint64
	Op      string   `json:"op"`
	Action  string   `json:"action"`
	What    string   `json:"what"`
	Wait    *string  `json:"wait"`
	Until   *string  `json:"until"`
	Target  *string  `json:"target"`
	Timeout *string  `json:"timeout"`
	Kind    string   `json:"kind"`
	Combo   string   `json:"combo"`
	Text    string   `json:"text"`
	Cmd     string   `json:"cmd"`
	Args    []string `json:"args"`
	Fingers int      `json:"fingers"`
	Dir     string   `json:"dir"`
}

type reply struct {
	Dir    string            `json:"dir,omitempty"`
	Shots  []Shot            `json:"shots,omitempty"`
	Detail string            `json:"detail,omitempty"`
	ID     json.RawMessage   `json:"id"`
	OK     bool              `json:"ok"`
	Done   string            `json:"done"`
	Rev    uint64            `json:"rev,omitempty"`
	Diff   diff              `json:"diff"`
	State  statewire.State   `json:"state"`
	Late   []domain.WindowID `json:"late"`
	Error  string            `json:"error,omitempty"`

	// noState drops state, diff and late from the wire: the peer holds no
	// CapRead, and these fields are a read of the window list.
	noState bool
}

// MarshalJSON leaves state, diff and late out of a reply to a peer without
// CapRead; every other reply keeps its exact shape.
func (r reply) MarshalJSON() ([]byte, error) {
	if !r.noState {
		type plain reply
		return json.Marshal(plain(r))
	}
	return json.Marshal(struct {
		Dir    string          `json:"dir,omitempty"`
		Shots  []Shot          `json:"shots,omitempty"`
		Detail string          `json:"detail,omitempty"`
		ID     json.RawMessage `json:"id"`
		OK     bool            `json:"ok"`
		Done   string          `json:"done"`
		Error  string          `json:"error,omitempty"`
	}{r.Dir, r.Shots, r.Detail, r.ID, r.OK, r.Done, r.Error})
}

type command struct {
	Name    string   `json:"name"`
	Arg     string   `json:"arg"`
	Kind    string   `json:"kind"`
	Caps    []string `json:"caps"`
	Summary string   `json:"summary"`
}

// capNames lists the control caps of c in display order; never nil, so the
// wire carries [] rather than null.
func capNames(c domain.Caps) []string {
	names := (c & domain.CapsAll).Names()
	if names == nil {
		names = []string{}
	}
	return names
}

var nullID = json.RawMessage("null")

// maxRequestTimeout caps the client-supplied timeout: core and the shooter
// hold a request at most this long.
const maxRequestTimeout = domain.MaxControlTimeout

// serve runs one connection. A reader goroutine feeds request lines, so the
// connection can notice a full close while a request waits in core: serve
// stops on the connection's cancellation, and tells core (ControlClosed)
// when it ends. runCtx is the server's, connCtx the connection's.
func (s *Server) serve(runCtx, connCtx context.Context, cancel context.CancelFunc, conn *net.UnixConn, out chan<- ports.ControlRequest, peer *connPeer) {
	id := s.conns.Add(1)
	ctx := connCtx
	// The peer sees the close before core hears of it: core may be busy, and
	// the report waits for it.
	defer func() {
		_ = conn.Close()
		s.closed(runCtx, out, id)
	}()
	lines := make(chan []byte)
	go func() {
		scanner := bufio.NewScanner(conn)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			select {
			case lines <- append([]byte(nil), scanner.Bytes()...):
			case <-ctx.Done():
				close(lines)
				return
			}
		}
		close(lines)
		// EOF may be only the peer's write side (printf | socat): its reply is
		// still wanted. A full close cancels the request in flight.
		watchClose(ctx, conn, cancel)
	}()
	encoder := json.NewEncoder(conn)
	write := func(v any) error {
		if err := conn.SetWriteDeadline(time.Now().Add(s.writeTimeout)); err != nil {
			return err
		}
		return encoder.Encode(v)
	}
	announced := false
	for {
		var line []byte
		var ok bool
		select {
		case line, ok = <-lines:
		case <-ctx.Done():
			return
		}
		if !ok {
			return
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			if write(reply{ID: nullID, Error: ports.ControlErrBadRequest}) != nil {
				return
			}
			continue
		}
		req.conn = id
		// The id is optional: a request without one gets "id": null back.
		if len(req.ID) == 0 {
			req.ID = nullID
		}
		caps, who := peer.access()
		if req.Op == "hello" {
			commands := []command{}
			for _, spec := range domain.Commands() {
				if spec.Caps&^caps != 0 {
					continue
				}
				commands = append(commands, command{spec.Name, spec.Arg, spec.Kind.String(), capNames(spec.Caps), spec.Summary})
			}
			// Stream kinds describe the server, not this peer's grants.
			events := streamEventKinds[:0]
			if s.hub != nil {
				events = streamEventKinds[:3]
				if s.userInput != nil {
					events = streamEventKinds[:]
				}
			}
			if write(struct {
				ID       json.RawMessage `json:"id"`
				OK       bool            `json:"ok"`
				V        int             `json:"v"`
				Caps     []string        `json:"caps"`
				Commands []command       `json:"commands"`
				Events   []string        `json:"events"`
			}{req.ID, true, 1, capNames(caps), commands, events}) != nil {
				return
			}
			continue
		}
		if req.Op == "subscribe" {
			stopped := make(chan struct{})
			if s.subscribe(ctx, func() { cancel(); close(stopped) }, conn, write, req, caps, who, peer) {
				// The writer owns the connection now: lines are drained and
				// ignored until it closes. serve ends only once the writer has
				// freed its slot, so ControlClosed follows the release.
				for {
					select {
					case _, ok := <-lines:
						if !ok {
							lines = nil // EOF: wait for a full close
						}
					case <-ctx.Done():
						<-stopped
						return
					}
				}
			}
			continue
		}
		finish := func() {}
		if req.Op == "do" || req.Op == "inject" {
			finish = s.trackQuit()
		}
		response := s.dispatch(ctx, req, caps, out, &announced)
		response.noState = caps&domain.CapRead == 0
		if response.Error == ports.ControlErrForbidden {
			s.reportDenial(who, requestCaps(req), caps)
		}
		if ctx.Err() != nil {
			finish()
			return
		}
		err := write(response)
		finish()
		if err != nil {
			return
		}
	}
}

// closed tells core the connection is gone. It gives up when the server stops,
// so a core that has exited never holds the connection goroutine.
func (s *Server) closed(ctx context.Context, out chan<- ports.ControlRequest, id uint64) {
	select {
	case out <- ports.ControlClosed{Conn: id}:
	case <-s.done:
	case <-ctx.Done():
	}
}

// watchClose waits until the peer has fully closed conn (POLLHUP) and then
// cancels it. A half-close shows only POLLRDHUP and is left alone. A
// net.Conn has no blocking HUP signal, so the descriptor is polled with a zero
// timeout on a ticker until ctx ends.
func watchClose(ctx context.Context, conn *net.UnixConn, cancel context.CancelFunc) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		hup := false
		if err := raw.Control(func(fd uintptr) {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}}
			n, err := unix.Poll(fds, 0)
			hup = err == nil && n > 0 && fds[0].Revents&unix.POLLHUP != 0
		}); err != nil || hup {
			cancel()
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// subscribe starts the stream of req's connection and reports whether it
// did; otherwise it has answered with the refusal.
func (s *Server) subscribe(ctx context.Context, done func(), conn *net.UnixConn, write func(any) error, req request, caps domain.Caps, who ports.Peer, peer *connPeer) bool {
	refuse := func(code string) {
		_ = write(reply{ID: req.ID, Error: code, noState: caps&domain.CapRead == 0})
	}
	switch {
	case caps&opCaps(req) != opCaps(req):
		s.reportDenial(who, opCaps(req), caps)
		refuse(ports.ControlErrForbidden)
	case s.hub == nil:
		refuse(ports.ControlErrBadRequest)
	default:
		ack := struct {
			ID json.RawMessage `json:"id"`
			OK bool            `json:"ok"`
		}{req.ID, true}
		if s.hub.subscribe(ctx, conn, peer, ack, done) == nil {
			return true
		}
		refuse(ports.ControlErrBusy)
	}
	return false
}

// reportDenial tells Options.Denials that who was refused the lowest cap of
// need it lacks. A peer whose executable is unknown, or a refusal that misses
// no cap (an unknown op from a peer holding none), reports nothing. The send
// never blocks: a full or nil channel drops the report.
func (s *Server) reportDenial(who ports.Peer, need, caps domain.Caps) {
	missing := need &^ caps
	if missing == 0 || who.Exe == "" || who.ExeErr != nil {
		return
	}
	select {
	case s.denials <- domain.PermissionDenial{Exe: who.Exe, Dev: who.Dev, Ino: who.Ino, Cap: missing & -missing}:
	default:
	}
}

// requestCaps is every cap req needs, whether the server or core checks it:
// the op's, read for an until predicate, capture for shots and, for a do,
// the caps of each action of its chain.
func requestCaps(req request) domain.Caps {
	need := opCaps(req)
	if need == 0 {
		return 0
	}
	if req.Until != nil {
		need |= domain.CapRead
	}
	switch req.Op {
	case "do", "inject", "shot":
		if shots, err := requestShots(req); err == nil && len(shots) > 0 {
			need |= domain.CapCapture
		}
	}
	if req.Op == "do" {
		for _, seg := range domain.SplitActions(req.Action) {
			need |= domain.ActionCaps(seg)
		}
	}
	return need
}

// opCaps is what an op needs before it reaches core; core still checks each
// action and query on its own. An unknown op needs nothing here: it is a bad
// request, unless the peer holds no cap at all.
func opCaps(req request) domain.Caps {
	switch req.Op {
	case "output-add", "output-rm":
		return domain.CapAdmin
	case "do":
		return domain.CapAct
	case "inject":
		return domain.CapInput
	case "shot":
		return domain.CapCapture
	case "query", "subscribe":
		return domain.CapRead
	}
	return 0
}

func parseWindowTarget(value string) (mark string, id domain.WindowID, ok bool) {
	kind, arg, found := strings.Cut(value, ":")
	if !found {
		return "", 0, false
	}
	switch kind {
	case "mark":
		return arg, 0, domain.ValidMarkName(arg)
	case "id":
		n, err := strconv.ParseUint(arg, 10, 64)
		return "", domain.WindowID(n), err == nil && n != 0
	default:
		return "", 0, false
	}
}

func (s *Server) dispatch(ctx context.Context, req request, caps domain.Caps, out chan<- ports.ControlRequest, announced *bool) reply {
	// The request deadline covers the core wait and the capture together.
	start := time.Now()
	response := reply{ID: req.ID, Error: ports.ControlErrBadRequest}
	// A peer without every cap its op needs is refused before anything reaches core.
	if caps == 0 || caps&opCaps(req) != opCaps(req) {
		response.Error = ports.ControlErrForbidden
		return response
	}
	// An until predicate reads window state: it needs the read cap too.
	if req.Until != nil && caps&domain.CapRead == 0 {
		response.Error = ports.ControlErrForbidden
		return response
	}
	if req.Op == "shot" && (req.EveryFrame || req.Stop) {
		return s.continuousCapture(ctx, req, caps, out)
	}
	ch := make(chan ports.ControlReply, 1)
	var message ports.ControlRequest
	var admission chan ports.ControlAdmission
	var transaction *xkb.Transaction
	locked := false
	finishTranslation := func(commit bool) {
		if !locked {
			return
		}
		if transaction != nil {
			if commit {
				transaction.Commit()
			} else {
				transaction.Rollback()
			}
		}
		locked = false
		s.injectMu.Unlock()
	}
	defer func() { finishTranslation(false) }()
	timeout := domain.DefaultControlTimeout
	switch req.Op {
	case "output-add", "output-rm":
		mode := domain.OutputMode{}
		edidID := ""
		if req.Op == "output-add" {
			var err error
			mode, err = domain.ParseOutputMode(req.Mode)
			if err != nil {
				return response
			}
			if req.EDIDID != nil {
				// Supplied means set: an empty or malformed identity is refused.
				if !domain.ValidEDIDID(*req.EDIDID) {
					response.Detail = "edid_id must be 1-64 characters of [0-9a-zA-Z._-]"
					return response
				}
				edidID = *req.EDIDID
			}
		} else if req.Name == "" {
			return response
		} else if req.EDIDID != nil {
			response.Detail = "edid_id applies to output-add only"
			return response
		}
		message = ports.ControlOutput{Name: req.Name, Mode: mode, EDIDID: edidID, Remove: req.Op == "output-rm", Caps: caps, Conn: req.conn, Reply: ch}

	case "do", "inject", "shot":
		shots, err := requestShots(req)
		if err != nil {
			response.Detail = err.Error()
			return response
		}
		if len(shots) > 0 && caps&domain.CapCapture == 0 {
			response.Error = ports.ControlErrForbidden
			return response
		}
		if len(shots) > 0 && s.shooter == nil {
			response.Detail = "capture unavailable"
			return response
		}
		wait := domain.DefaultWait
		if req.Wait != nil {
			var err error
			wait, err = domain.ParseWaitLevel(*req.Wait)
			if err != nil {
				return response
			}
		}
		var until *domain.Until
		if req.Until != nil {
			parsed, err := domain.ParseUntil(*req.Until)
			if err != nil {
				return response
			}
			until = &parsed
		}
		if req.Timeout != nil {
			var err error
			timeout, err = time.ParseDuration(*req.Timeout)
			if err != nil || timeout <= 0 {
				return response
			}
			if timeout > maxRequestTimeout {
				response.Detail = "timeout exceeds 5m"
				return response
			}
		}
		if len(shots) > 0 {
			wait = domain.WaitPresented
		}
		if req.Op == "inject" {
			s.injectMu.Lock()
			locked = true
			events, tx, err := s.translate(req, !*announced)
			transaction = tx
			if err != nil {
				response.Detail = err.Error()
				return response
			}
			admission = make(chan ports.ControlAdmission, 1)
			message = ports.ControlInject{Admission: admission, Shots: shots, Events: events, Wait: wait, Until: until, Timeout: timeout, Caps: caps, Conn: req.conn, Reply: ch}
		} else {
			if req.Op == "shot" {
				req.Action = "none"
			}
			if req.Action == "" {
				return response
			}
			var target string
			var targetID domain.WindowID
			if req.Target != nil {
				var ok bool
				target, targetID, ok = parseWindowTarget(*req.Target)
				if !ok {
					response.Detail = "target must be mark:NAME or id:N (positive decimal window ID)"
					return response
				}
			}
			message = ports.ControlDo{Target: target, TargetID: targetID, Shots: shots, Action: req.Action, Wait: wait, Until: until, Timeout: timeout, Caps: caps, Conn: req.conn, Reply: ch}
		}
	case "query":
		if req.What == "" {
			return response
		}
		message = ports.ControlQuery{What: req.What, Caps: caps, Reply: ch}
	default:
		return response
	}
	select {
	case out <- message:
	case <-ctx.Done():
		return response
	}
	if admission != nil {
		select {
		case admitted := <-admission:
			finishTranslation(admitted.Err == "")
			if admitted.Err == "" {
				*announced = true
			}
		case <-ctx.Done():
			return response
		}
	}
	var result ports.ControlReply
	select {
	case result = <-ch:
	case <-ctx.Done():
		return response
	}
	code := result.Err
	response = reply{ID: req.ID, OK: code == "", Done: result.Done.String(), Rev: result.Rev, Diff: wireDiff(result.Diff), State: statewire.FromDomain(result.State, s.ids), Late: result.Late, Error: code}
	if len(result.Shots) > 0 {
		if s.shooter == nil {
			response.OK = false
			response.Error = ports.ControlErrBadRequest
			response.Detail = "capture unavailable"
			return response
		}
		// The capture gets what the core wait left of the request deadline.
		shotCtx, cancel := context.WithDeadline(ctx, start.Add(timeout))
		shots, err := s.shooter.Shoot(shotCtx, result.Shots, req.Inline)
		cancel()
		response.Shots = shots
		if errors.Is(err, errShotLocked) {
			response.OK, response.Shots, response.Error, response.Detail = false, nil, ports.ControlErrLocked, ""
		} else if err != nil {
			response.OK = false
			if code == ports.ControlErrTimeout || errors.Is(err, context.DeadlineExceeded) ||
				(errors.Is(err, context.Canceled) && ctx.Err() != nil) {
				response.Error = ports.ControlErrTimeout
			} else {
				response.Error = ports.ControlErrCaptureFailed
			}
			response.Detail = err.Error()
		}
	}
	return response
}

func requestShots(req request) ([]domain.ShotRequest, error) {
	var outputs []string
	if req.Op == "shot" {
		if req.Raw {
			return nil, errors.New("raw shots need --every-frame")
		}
		outputs = req.Outputs
		if len(outputs) == 0 {
			outputs = []string{""}
		}
	} else if len(req.Shot) > 0 {
		var enabled bool
		if err := json.Unmarshal(req.Shot, &enabled); err == nil {
			if !enabled {
				return nil, nil
			}
			outputs = []string{""}
		} else {
			if err := json.Unmarshal(req.Shot, &outputs); err != nil || outputs == nil {
				return nil, errors.New("shot must be true, false or an output list")
			}
		}
	}
	shots := make([]domain.ShotRequest, 0, len(outputs))
	for _, output := range outputs {
		shots = append(shots, domain.ShotRequest{Output: output})
	}
	return shots, nil
}

// continuousCapture forwards an every-frame start or stop to core, which
// decides it; a start defaults to the session's frames directory.
func (s *Server) continuousCapture(ctx context.Context, req request, caps domain.Caps, out chan<- ports.ControlRequest) reply {
	response := reply{ID: req.ID, Error: ports.ControlErrBadRequest}
	if (req.EveryFrame && req.Stop) || req.Inline {
		return response
	}
	dir := req.Dir
	switch {
	case req.Stop:
		dir = "" // the outputs know where they were recording
	case dir == "":
		dir = s.framesDir
	}
	ack := make(chan ports.ContinuousCaptureResult, 1)
	select {
	case out <- ports.ControlCapture{Outputs: req.Outputs, Dir: dir, Raw: req.Raw, Stop: req.Stop, Caps: caps, Reply: ack}:
	case <-ctx.Done():
		return response
	}
	select {
	case result := <-ack:
		response.OK = result.Err == ""
		response.Error = result.Err
		response.Dir = result.Dir
	case <-ctx.Done():
	}
	return response
}
