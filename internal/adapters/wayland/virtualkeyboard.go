package wayland

import (
	"bytes"
	"time"

	"bnema.dev/purego-libwayland/server"
	"github.com/bnema/go-wayland-bindings/server/virtualkeyboard"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// maxVirtualKeymap bounds a keymap read from a virtual keyboard client.
const maxVirtualKeymap = 1 << 20

// Waiting keyboards hold their keymap text, never a memfd, within these
// budgets: per client, and for all clients together.
const (
	maxHeldKeymapClient = maxVirtualKeymap
	maxHeldKeymaps      = 4 * maxVirtualKeymap
)

// virtualKeyboard is a zwp_virtual_keyboard_v1 (wtype, dictation tools).
// Its keys go to the focused client. The focused client's keyboards carry
// the keymap of whichever keyboard typed last: a virtual key switches them
// to the virtual keymap, the next real key or focus change switches back.
//
// The client must hold CapKeyboard (permission.go). A keyboard created
// without it waits for a grant: it ignores every request but Keymap, whose
// text it holds within a budget, and activates on the grant. One whose
// client loses CapKeyboard is revoked (its held keys released) and inert
// for the rest of its life. Neither sees a protocol error.
type virtualKeyboard struct {
	server *Server
	client server.Client
	live   virtualKeyboards // the granted keyboards; k leaves it when revoked
	inert  bool             // waiting or revoked: no request acts
	// waiting: refused at creation, kept until a grant (deferGrant); it
	// holds its keymap text (holdKeymap) so the first key after the grant
	// has one.
	waiting bool
	// lostKeymap: the keymap sent while waiting was dropped (budget or copy
	// failure). Keys are ignored, not a no_keymap error, until a new one.
	lostKeymap bool
	fd         int // sealed copy of the client keymap, -1 before one
	size       uint32
	text       string          // the keymap, compared with the active one
	mods       domain.ModState // last modifiers request, zero before one
	// pressed are keys held on focus; a focus change releases them by leave.
	pressed      map[uint32]bool
	focus        domain.WindowID
	generation   domain.LockGeneration // epoch of held keys; never release across protection
	dropReleases bool                  // after an epoch change, ignore releases without a new press
}

// virtualKeyboards is the set of live keyboards whose client held
// CapKeyboard; display goroutine only.
type virtualKeyboards map[*virtualKeyboard]struct{}

// registerVirtualKeyboard exposes the global to unsandboxed clients; only a client holding CapKeyboard may type into the
// focused window. After every policy change, a keyboard whose client no
// longer holds it is revoked.
func registerVirtualKeyboard(d *server.Display, s *Server) error {
	live := virtualKeyboards{}
	err := virtualkeyboard.NewZwpVirtualKeyboardManagerV1Global(d, 1, func(c server.Client, v, id uint32) {
		_, _ = virtualkeyboard.NewZwpVirtualKeyboardManagerV1(c, int32(v), id, virtualKeyboardManager{s, live})
	})
	if err != nil {
		return err
	}
	s.onPermissionWatch(func() {
		for k := range live {
			k.allowed()
		}
	})
	return nil
}

type virtualKeyboardManager struct {
	server *Server
	live   virtualKeyboards
}

// CreateVirtualKeyboard runs the full permission check: a refused client
// gets an inert keyboard, so it sees no protocol error.
func (m virtualKeyboardManager) CreateVirtualKeyboard(r *virtualkeyboard.ZwpVirtualKeyboardManagerV1, _ *wayland.Seat, id uint32) {
	s, c := m.server, r.Client()
	k := &virtualKeyboard{server: s, client: c, live: m.live, fd: -1, pressed: map[uint32]bool{}}
	res, err := virtualkeyboard.NewZwpVirtualKeyboardV1(c, r.Version(), id, k)
	if err != nil {
		return
	}
	activate := func() {
		text := k.text
		k.dropHeldKeymap()
		// A release whose press came while it waited is dropped.
		k.dropReleases = k.waiting
		k.inert, k.waiting = false, false
		if text != "" {
			if fd, size, err := keymapFile(text); err != nil {
				s.log.Warn().Err(err).Msg("virtual keymap copy failed")
				k.lostKeymap = true
			} else {
				k.fd, k.size, k.text = fd, size, text
			}
		}
		m.live[k] = struct{}{}
		res.OnDestroy = func() {
			if !k.inert { // a revoked keyboard was released already
				delete(m.live, k)
				k.release()
			}
		}
		s.log.Info().Int("pid", c.PID()).Msg("virtual keyboard created")
	}
	if !s.mayUse(c, domain.CapKeyboard) {
		k.inert, k.waiting = true, true
		forget := s.deferGrant(c, domain.CapKeyboard, activate)
		res.OnDestroy = func() {
			forget()
			k.dropHeldKeymap()
		}
		s.log.Debug().Int("pid", c.PID()).Msg("virtual keyboard waiting: permission denied")
		return
	}
	activate()
}

// allowed reports whether k may act on a request: it is not inert and its
// client still holds CapKeyboard (the cached verdict, no stat). A refusal
// revokes k.
func (k *virtualKeyboard) allowed() bool {
	if k.inert {
		return false
	}
	if k.server.mayUseCached(k.client, domain.CapKeyboard) {
		return true
	}
	k.revoke()
	return false
}

// revoke releases what k holds through release, as if it died, and makes it
// inert for the rest of its life.
func (k *virtualKeyboard) revoke() {
	k.release()
	k.text, k.size, k.pressed = "", 0, nil
	k.inert = true
	delete(k.live, k)
	k.server.log.Info().Int("pid", k.client.PID()).Msg("virtual keyboard revoked")
}

// Keymap copies the client keymap into a sealed memfd: other clients never
// see the client's fd. An unreadable or malformed keymap is ignored.
func (k *virtualKeyboard) Keymap(_ *virtualkeyboard.ZwpVirtualKeyboardV1, format uint32, fd int, size uint32) {
	if !k.waiting && !k.allowed() {
		logging.CloseFD(k.server.log, fd, "client keymap")
		return
	}
	if k.server.protected() {
		logging.CloseFD(k.server.log, fd, "client keymap")
		k.admitted() // discard held state and ownership without delivery
		k.dropHeldKeymap()
		if k.fd >= 0 {
			logging.CloseFD(k.server.log, k.fd, "virtual keymap")
		}
		k.fd, k.size, k.text = -1, 0, ""
		// A rejected replacement must not leave an old layout usable after
		// unlock. The client must send a fresh keymap before typing again.
		return
	}
	text, ok := readKeymap(fd, size)
	logging.CloseFD(k.server.log, fd, "client keymap")
	if format != uint32(wayland.KeyboardKeymapFormatXkbV1) || !ok {
		k.server.log.Debug().Msg("virtual keymap rejected")
		return
	}
	if wide, from := widenKeycodes(text); from != 0 {
		k.server.log.Debug().Int("maximum", from).Int("widened", minKeycodeMax).Msg("virtual keymap keycode range widened")
		text = wide
	}
	if k.waiting {
		k.holdKeymap(text)
		return
	}
	copyFD, copySize, err := keymapFile(text)
	if err != nil {
		k.server.log.Warn().Err(err).Msg("virtual keymap copy failed")
		return
	}
	if k.fd >= 0 {
		logging.CloseFD(k.server.log, k.fd, "virtual keymap")
	}
	k.fd, k.size, k.lostKeymap = copyFD, copySize, false
	old := k.server.activeKeymapText()
	k.text = text
	if s := k.server; s.seat.keymapOwner == k && text != old {
		// Clients must see the new layout before the next key.
		s.sendKeymapAll(k.fd, k.size)
	}
}

// holdKeymap keeps text as the keymap of waiting k, within the budgets. A
// keymap over them is dropped with the previous one: k then has none
// (lostKeymap) until the client sends a new one.
func (k *virtualKeyboard) holdKeymap(text string) {
	s := k.server
	k.dropHeldKeymap()
	if s.heldKeymap[k.client]+len(text) > maxHeldKeymapClient || s.heldKeymaps+len(text) > maxHeldKeymaps {
		k.lostKeymap = true
		s.log.Debug().Int("pid", k.client.PID()).Msg("virtual keymap dropped: waiting keymaps over budget")
		return
	}
	if s.heldKeymap == nil {
		s.heldKeymap = make(map[server.Client]int)
	}
	s.heldKeymap[k.client] += len(text)
	s.heldKeymaps += len(text)
	k.text, k.lostKeymap = text, false
}

// dropHeldKeymap gives back the budget of waiting k's keymap.
func (k *virtualKeyboard) dropHeldKeymap() {
	if !k.waiting || k.text == "" {
		return
	}
	s := k.server
	s.heldKeymaps -= len(k.text)
	if n := s.heldKeymap[k.client] - len(k.text); n > 0 {
		s.heldKeymap[k.client] = n
	} else {
		delete(s.heldKeymap, k.client)
	}
	k.text = ""
}

// readKeymap reads a NUL-terminated xkb keymap of size bytes from a
// regular file.
func readKeymap(fd int, size uint32) (string, bool) {
	var st unix.Stat_t
	if size == 0 || size > maxVirtualKeymap || unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < int64(size) {
		return "", false
	}
	data := make([]byte, size)
	if n, err := unix.Pread(fd, data, 0); err != nil || n != int(size) {
		return "", false
	}
	if i := bytes.IndexByte(data, 0); i >= 0 {
		data = data[:i]
	}
	if !bytes.Contains(data, []byte("xkb_keymap")) {
		return "", false
	}
	return string(data), true
}

// keyboards switches the focused client to k's keymap and returns its
// keyboards, or nil after a no_keymap error or without focus.
func (k *virtualKeyboard) keyboards(r *virtualkeyboard.ZwpVirtualKeyboardV1) []*wayland.Keyboard {
	if !k.admitted() {
		return nil
	}
	if k.fd < 0 {
		if k.lostKeymap {
			return nil // its keymap was dropped: wait for a new one
		}
		r.PostError(uint32(virtualkeyboard.ZwpVirtualKeyboardV1ErrorNoKeymap), "no keymap")
		return nil
	}
	s := k.server
	_, keyboards := s.focusTarget(s.seat.focused)
	if len(keyboards) == 0 {
		return nil
	}
	if k.focus != s.seat.focused {
		clear(k.pressed)
		k.focus = s.seat.focused
	}
	s.useKeymap(k)
	s.serial++
	return keyboards
}

func (k *virtualKeyboard) Key(r *virtualkeyboard.ZwpVirtualKeyboardV1, msec, key, state uint32) {
	if !k.allowed() || !k.admitted() || state != 1 && k.dropReleases && !k.pressed[key] {
		return
	}
	keyboards := k.keyboards(r)
	if keyboards == nil {
		return
	}
	if state == 1 {
		k.pressed[key] = true
	} else {
		delete(k.pressed, key)
	}
	// The client's millisecond time is all the timestamp there is.
	stamp := time.Duration(msec) * time.Millisecond
	for _, kb := range keyboards {
		k.server.stampKeyboard(kb, stamp)
		kb.SendKey(k.server.serial, msec, key, state)
	}
	if state == 1 {
		k.server.emit(ports.VirtualKeyInput{})
	}
}

func (k *virtualKeyboard) Modifiers(r *virtualkeyboard.ZwpVirtualKeyboardV1, depressed, latched, locked, group uint32) {
	if !k.allowed() || !k.admitted() {
		return
	}
	k.mods = domain.ModState{Depressed: depressed, Latched: latched, Locked: locked, Group: group}
	for _, kb := range k.keyboards(r) {
		kb.SendModifiers(k.server.serial, depressed, latched, locked, group)
	}
}

// admitted forgets old held state even if protection began and ended between
// this keyboard's requests. Snapshot is coherent; DISPLAY owns admission.
func (k *virtualKeyboard) admitted() bool {
	state := domain.SecurityState{}
	if k.server.security != nil {
		state = k.server.security.Snapshot()
	}
	if state.Protected || state.Generation != k.generation {
		clear(k.pressed)
		k.mods = domain.ModState{}
		k.focus = 0
		k.generation = state.Generation
		k.dropReleases = true
		if k.server.seat.keymapOwner == k {
			// Forget ownership silently; the parent resets focus and restores
			// the seat layout at the lock transition.
			k.server.seat.keymapOwner = nil
		}
	}
	return !state.Protected
}

func (*virtualKeyboard) Destroy(*virtualkeyboard.ZwpVirtualKeyboardV1) {}

// release runs when the resource dies, by request or client disconnect:
// keys still held on the focused client are released.
func (k *virtualKeyboard) release() {
	s := k.server
	generation := k.generation
	admitted := k.admitted() && generation == k.generation
	if admitted && len(k.pressed) > 0 && k.focus == s.seat.focused {
		_, keyboards := s.focusTarget(s.seat.focused)
		var ts unix.Timespec
		_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) // CLOCK_MONOTONIC cannot fail; a zero stamp is harmless
		// Input events carry CLOCK_MONOTONIC (libinput's clock).
		now := time.Duration(ts.Nano())
		for key := range k.pressed {
			s.serial++
			for _, kb := range keyboards {
				s.stampKeyboard(kb, now)
				kb.SendKey(s.serial, wireMsec(now), key, 0)
			}
		}
	}
	if s.seat.keymapOwner == k {
		if admitted {
			s.useKeymap(nil)
		} else {
			// Drop ownership without delivering keymap/modifiers into the locker.
			s.seat.keymapOwner = nil
		}
	}
	if k.fd >= 0 {
		logging.CloseFD(s.log, k.fd, "virtual keymap")
		k.fd = -1
	}
}

// useKeymap makes every keyboard carry the keymap of k, or the seat keymap
// when k is nil. Switching back restores the seat modifiers too.
func (s *Server) useKeymap(k *virtualKeyboard) {
	if s.seat.keymapOwner == k {
		return
	}
	old := s.activeKeymapText()
	s.seat.keymapOwner = k
	// Like wlroots and smithay, a keymap equal to the active one is not
	// sent again: tools such as dictation apps create a virtual keyboard
	// with the seat layout per use, and each resend makes every client
	// (Xwayland included) recompile its keymap.
	if s.activeKeymapText() != old {
		s.sendKeymapAll(s.currentKeymap())
	}
	// Modifiers follow the keyboard that types: a skipped keymap no longer
	// resets them, so a virtual keyboard never types through seat Shift or
	// Caps Lock, and the seat gets its own back.
	m := s.seat.modState
	if k != nil {
		m = k.mods
	}
	s.serial++
	for _, kb := range s.clientKeyboards(s.focusClient()) {
		kb.SendModifiers(s.serial, m.Depressed, m.Latched, m.Locked, m.Group)
	}
	s.log.Debug().Bool("virtual", k != nil).Msg("keymap switched")
}

func (s *Server) sendKeymapAll(fd int, size uint32) {
	for _, list := range s.seat.keyboards {
		for _, kb := range list {
			if kb.Alive() {
				kb.SendKeymap(uint32(wayland.KeyboardKeymapFormatXkbV1), fd, size)
			}
		}
	}
}

// activeKeymapText is the text of the keymap keyboards carry.
func (s *Server) activeKeymapText() string {
	if k := s.seat.keymapOwner; k != nil {
		return k.text
	}
	return s.seat.keymapText
}

// currentKeymap is the keymap a new keyboard must start with.
func (s *Server) currentKeymap() (int, uint32) {
	if k := s.seat.keymapOwner; k != nil {
		return k.fd, k.size
	}
	return s.seat.keymapFD, s.seat.keymapSize
}
