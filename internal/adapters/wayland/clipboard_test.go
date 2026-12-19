package wayland

import (
	"errors"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	"github.com/bnema/go-wayland-bindings/server/extdatacontrol"
	"github.com/bnema/go-wayland-bindings/server/primaryselection"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// clipEvents records the selection offers sent to a data device.
type clipEvents struct {
	wlturbo.BaseProxy
	c      *wlturbo.Display
	offers chan uint32 // selection offer ids; 0 clears
}

func (p *clipEvents) Dispatch(e *wlturbo.Event) {
	switch e.Opcode {
	case uint16(wayland.DataDeviceEventDataOffer):
		// The new offer: register it so its offer events are accepted.
		registerOffer(p.c, e.Uint32())
	case uint16(wayland.DataDeviceEventSelection):
		p.offers <- e.Uint32()
	}
}

type sourceEvents struct {
	wlturbo.BaseProxy
	sends     chan int
	cancelled chan struct{}
}

func (p *sourceEvents) Dispatch(e *wlturbo.Event) {
	switch e.Opcode {
	case uint16(wayland.DataSourceEventSend):
		_ = e.String()
		fd := int(e.Fd())
		_, _ = unix.Write(fd, []byte("pasted"))
		_ = unix.Close(fd)
		p.sends <- fd
	case uint16(wayland.DataSourceEventCancelled):
		p.cancelled <- struct{}{}
	}
}

func registerOffer(c *wlturbo.Display, id uint32) {
	p := &protocolProxy{}
	p.SetID(id)
	registerWireProxy(c, p)
}

// clipClient is a client with a toplevel, a data device and a pointer to
// its clipboard globals.
type clipClient struct {
	c       *wlturbo.Display
	manager uint32
	device  *clipEvents
	window  domain.WindowID
}

func newClipClient(t *testing.T, s *Server, dir string, events chan ports.ClientEvent) *clipClient {
	t.Helper()
	c := protocolClient(t, s, dir)
	seat := bindProtocol(t, c, "wl_seat")
	registerProtocol(t, c, seat)
	g, _ := c.Registry().FindGlobal("wl_data_device_manager")
	manager, err := bindWireID(c, g.Name, g.Interface, 3)
	if err != nil {
		t.Fatal(err)
	}
	device := &clipEvents{c: c, offers: make(chan uint32, 8)}
	device.SetID(c.AllocateID())
	registerWireProxy(c, device)
	requestProtocol(t, c, manager, wayland.DataDeviceManagerRequestGetDataDevice, device.ID(), seat)
	w := toplevelMapper(t, c, events)()
	return &clipClient{c: c, manager: manager, device: device, window: w.ID}
}

// selection returns the next selection offer id sent to the client.
//
//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func (cc *clipClient) selection(t *testing.T) (uint32, bool) {
	t.Helper()
	if err := cc.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-cc.device.offers:
		return id, true
	case <-waylandDeadline(100 * time.Millisecond):
		return 0, false
	}
}

func (cc *clipClient) copy(t *testing.T) *sourceEvents {
	t.Helper()
	src := &sourceEvents{sends: make(chan int, 4), cancelled: make(chan struct{}, 4)}
	src.SetID(cc.c.AllocateID())
	registerWireProxy(cc.c, src)
	requestProtocol(t, cc.c, cc.manager, wayland.DataDeviceManagerRequestCreateDataSource, src.ID())
	requestProtocol(t, cc.c, src.ID(), wayland.DataSourceRequestOffer, "text/plain")
	requestProtocol(t, cc.c, cc.device.ID(), wayland.DataDeviceRequestSetSelection, src.ID(), uint32(0))
	if err := cc.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	return src
}

// focus gives cc keyboard focus and waits for the selection it gets then.
func (cc *clipClient) focus(t *testing.T, commands chan<- ports.ClientCommand) uint32 {
	t.Helper()
	commands <- ports.FocusWindow{ID: cc.window}
	dispatchUntil(t, cc.c, func() bool { return len(cc.device.offers) > 0 })
	return <-cc.device.offers
}

// The clipboard follows keyboard focus: only the focused client may set
// it, and a client gets it when it gains focus; pasting reaches the source.
//
//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestClipboardFollowsFocus(t *testing.T) {
	s, events, commands, dir := keyboardServer(t)
	a := newClipClient(t, s, dir, events)
	b := newClipClient(t, s, dir, events)
	a.focus(t, commands)

	// An unfocused client cannot set the selection: its source is cancelled.
	stolen := b.copy(t)
	select {
	case <-stolen.cancelled:
	case <-waylandDeadline(2 * time.Second):
		t.Fatal("unfocused source not cancelled")
	}

	src := a.copy(t)
	offer, ok := a.selection(t)
	if !ok || offer == 0 {
		t.Fatalf("focused client got no offer: %d %v", offer, ok)
	}
	if id, ok := b.selection(t); ok {
		t.Fatalf("unfocused client got selection %d", id)
	}

	// Focus moves to b: b gets the offer and can paste from a.
	if offer = b.focus(t, commands); offer == 0 {
		t.Fatal("no offer on focus")
	}
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fds[0]) }()
	if err := wireRequest(b.c, offer, uint16(wayland.DataOfferRequestReceive), []int{fds[1]}, "text/plain"); err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fds[1])
	if err := b.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	// a answers the send event.
	dispatchUntil(t, a.c, func() bool { return len(src.sends) > 0 })
	buf := make([]byte, 16)
	// Go runtime signals (preemption) can interrupt the raw read: retry.
	n, err := unix.Read(fds[0], buf)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Read(fds[0], buf)
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "pasted" {
		t.Fatalf("pasted %q", buf[:n])
	}
}

// A clipboard manager (ext_data_control_v1) sees the selection without
// focus, and a destroyed source clears it.
func TestDataControlSeesSelection(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)

	m := protocolClient(t, s, dir)
	seat := bindProtocol(t, m, "wl_seat")
	registerProtocol(t, m, seat)
	manager := bindProtocol(t, m, "ext_data_control_manager_v1")
	offers := make(chan uint32, 8)
	dev := &controlEvents{c: m, offers: offers}
	dev.SetID(m.AllocateID())
	registerWireProxy(m, dev)
	requestProtocol(t, m, manager, extdatacontrol.ExtDataControlManagerV1RequestGetDataDevice, dev.ID(), seat)
	next := func() uint32 {
		t.Helper()
		dispatchUntil(t, m, func() bool { return len(offers) > 0 })
		return <-offers
	}
	if id := next(); id != 0 {
		t.Fatalf("initial selection %d, want none", id)
	}
	src := a.copy(t)
	if id := next(); id == 0 {
		t.Fatal("manager did not see the copy")
	}
	requestProtocol(t, a.c, src.ID(), wayland.DataSourceRequestDestroy)
	if err := a.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	if id := next(); id != 0 {
		t.Fatalf("selection %d after its source died", id)
	}
}

type controlEvents struct {
	wlturbo.BaseProxy
	c      *wlturbo.Display
	offers chan uint32
	// finished counts finished events.
	finished   int
	dataOffers int
}

func (p *controlEvents) Dispatch(e *wlturbo.Event) {
	switch e.Opcode {
	case uint16(extdatacontrol.ExtDataControlDeviceV1EventDataOffer):
		p.dataOffers++
		registerOffer(p.c, e.Uint32())
	case uint16(extdatacontrol.ExtDataControlDeviceV1EventSelection):
		p.offers <- e.Uint32()
	case uint16(extdatacontrol.ExtDataControlDeviceV1EventFinished):
		p.finished++
	}
}

// A new copy cancels the previous source; setting the current source
// again changes nothing.
//
//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestClipboardReplaceCancelsOldSource(t *testing.T) {
	s, events, commands, dir := keyboardServer(t)
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)
	first := a.copy(t)
	if id, ok := a.selection(t); !ok || id == 0 {
		t.Fatal("no offer for the first copy")
	}
	requestProtocol(t, a.c, a.device.ID(), wayland.DataDeviceRequestSetSelection, first.ID(), uint32(0))
	if id, ok := a.selection(t); ok {
		t.Fatalf("setting the same source again sent offer %d", id)
	}
	if len(first.cancelled) != 0 {
		t.Fatal("current source cancelled when set again")
	}
	a.copy(t)
	if err := a.c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.cancelled:
	case <-waylandDeadline(2 * time.Second):
		t.Fatal("replaced source not cancelled")
	}
}

// A data-control source can be set once.
func TestDataControlUsedSource(t *testing.T) {
	s, _, _, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	m := protocolClient(t, s, dir)
	seat := bindProtocol(t, m, "wl_seat")
	registerProtocol(t, m, seat)
	manager := bindProtocol(t, m, "ext_data_control_manager_v1")
	dev := &controlEvents{c: m, offers: make(chan uint32, 8)}
	dev.SetID(m.AllocateID())
	registerWireProxy(m, dev)
	requestProtocol(t, m, manager, extdatacontrol.ExtDataControlManagerV1RequestGetDataDevice, dev.ID(), seat)
	src := m.AllocateID()
	registerProtocol(t, m, src)
	requestProtocol(t, m, manager, extdatacontrol.ExtDataControlManagerV1RequestCreateDataSource, src)
	requestProtocol(t, m, src, extdatacontrol.ExtDataControlSourceV1RequestOffer, "text/plain")
	requestProtocol(t, m, dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, src)
	requestProtocol(t, m, dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetPrimarySelection, src)
	expectProtocolError(t, m, dev.ID(), uint32(extdatacontrol.ExtDataControlDeviceV1ErrorUsedSource))
}

type primaryEvents struct {
	wlturbo.BaseProxy
	c      *wlturbo.Display
	offers chan uint32
}

func (p *primaryEvents) Dispatch(e *wlturbo.Event) {
	switch e.Opcode {
	case uint16(primaryselection.ZwpPrimarySelectionDeviceV1EventDataOffer):
		registerOffer(p.c, e.Uint32())
	case uint16(primaryselection.ZwpPrimarySelectionDeviceV1EventSelection):
		p.offers <- e.Uint32()
	}
}

// A clipboard manager setting the primary selection reaches the focused
// client's primary selection device.
func TestPrimarySelectionFromManager(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	a := newClipClient(t, s, dir, events)
	pm := bindProtocol(t, a.c, "zwp_primary_selection_device_manager_v1")
	seat := bindProtocol(t, a.c, "wl_seat")
	registerProtocol(t, a.c, seat)
	pdev := &primaryEvents{c: a.c, offers: make(chan uint32, 8)}
	pdev.SetID(a.c.AllocateID())
	registerWireProxy(a.c, pdev)
	requestProtocol(t, a.c, pm, primaryselection.ZwpPrimarySelectionDeviceManagerV1RequestGetDevice, pdev.ID(), seat)
	a.focus(t, commands)

	m := protocolClient(t, s, dir)
	mseat := bindProtocol(t, m, "wl_seat")
	registerProtocol(t, m, mseat)
	manager := bindProtocol(t, m, "ext_data_control_manager_v1")
	dev := &controlEvents{c: m, offers: make(chan uint32, 8)}
	dev.SetID(m.AllocateID())
	registerWireProxy(m, dev)
	requestProtocol(t, m, manager, extdatacontrol.ExtDataControlManagerV1RequestGetDataDevice, dev.ID(), mseat)
	src := m.AllocateID()
	registerProtocol(t, m, src)
	requestProtocol(t, m, manager, extdatacontrol.ExtDataControlManagerV1RequestCreateDataSource, src)
	requestProtocol(t, m, src, extdatacontrol.ExtDataControlSourceV1RequestOffer, "text/plain")
	requestProtocol(t, m, dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetPrimarySelection, src)
	if err := m.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	dispatchUntil(t, a.c, func() bool {
		select {
		case id := <-pdev.offers:
			return id != 0
		default:
			return false
		}
	})
}

// controlClient is a clipboard manager: an ext_data_control_v1 device.
type controlClient struct {
	c       *wlturbo.Display
	seat    uint32
	manager uint32
	dev     *controlEvents
}

func newControlClient(t *testing.T, s *Server, dir string) *controlClient {
	t.Helper()
	m := protocolClient(t, s, dir)
	seat := bindProtocol(t, m, "wl_seat")
	registerProtocol(t, m, seat)
	cc := &controlClient{c: m, seat: seat, manager: bindProtocol(t, m, "ext_data_control_manager_v1")}
	cc.dev = cc.device(t)
	return cc
}

// device asks for another data-control device on the same connection.
func (cc *controlClient) device(t *testing.T) *controlEvents {
	t.Helper()
	dev := &controlEvents{c: cc.c, offers: make(chan uint32, 8)}
	dev.SetID(cc.c.AllocateID())
	registerWireProxy(cc.c, dev)
	requestProtocol(t, cc.c, cc.manager, extdatacontrol.ExtDataControlManagerV1RequestGetDataDevice, dev.ID(), cc.seat)
	roundtrip(t, cc.c)
	return dev
}

// controlSourceEvents records the cancelled events of a data-control source.
type controlSourceEvents struct {
	wlturbo.BaseProxy
	cancelled int
	sends     int
}

func (p *controlSourceEvents) Dispatch(e *wlturbo.Event) {
	switch e.Opcode {
	case uint16(extdatacontrol.ExtDataControlSourceV1EventSend):
		p.sends++
		_ = e.String()
		_ = unix.Close(int(e.Fd()))
	case uint16(extdatacontrol.ExtDataControlSourceV1EventCancelled):
		p.cancelled++
	}
}

// source creates a data-control source offering text.
func (cc *controlClient) source(t *testing.T) *controlSourceEvents {
	t.Helper()
	src := &controlSourceEvents{}
	src.SetID(cc.c.AllocateID())
	registerWireProxy(cc.c, src)
	requestProtocol(t, cc.c, cc.manager, extdatacontrol.ExtDataControlManagerV1RequestCreateDataSource, src.ID())
	requestProtocol(t, cc.c, src.ID(), extdatacontrol.ExtDataControlSourceV1RequestOffer, "text/plain")
	return src
}

// A device of a client without CapClipboard stays silent and untracked; a
// later grant activates it and gives it the selection, without a new device.
func TestDataControlDeniedDevice(t *testing.T) {
	denials := make(chan domain.PermissionDenial, 4)
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapInputMethod), func(s *Server) { s.denials = denials })
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)
	m := newControlClient(t, s, dir)
	if m.dev.finished != 0 {
		t.Fatalf("waiting device finished %d times", m.dev.finished)
	}
	if d := drainDenials(denials); len(d) != 1 || d[0] != selfDenial(t, domain.CapClipboard) {
		t.Fatalf("denials = %+v", d)
	}
	onDisplay(t, s, func() {
		for _, d := range s.clipDevices {
			if d.control {
				t.Error("waiting device tracked")
			}
		}
	})
	a.copy(t)
	if _, ok := a.selection(t); !ok {
		t.Fatal("focused client got no offer")
	}
	roundtrip(t, m.c)
	if len(m.dev.offers) != 0 {
		t.Fatalf("waiting device got %d selections", len(m.dev.offers))
	}
	// A policy change that still refuses keeps it waiting, without a new
	// denial report.
	setPermissions(t, s, allowAllForTest(t, domain.CapInputMethod|domain.CapCapture), true)
	roundtrip(t, m.c)
	if len(m.dev.offers) != 0 || len(drainDenials(denials)) != 0 {
		t.Fatal("a refusing change activated or reported the waiting device")
	}

	setPermissions(t, s, allowAllForTest(t, domain.CapClipboard), true)
	dispatchUntil(t, m.c, func() bool { return len(m.dev.offers) > 0 })
	if id := <-m.dev.offers; id == 0 || m.dev.finished != 0 {
		t.Fatal("granted device did not get the selection")
	}
}

// A source created by a client without CapClipboard never becomes the
// selection: setting it cancels it, even once the client holds the cap.
func TestDataControlDeniedSource(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)
	m := newControlClient(t, s, dir)
	dispatchUntil(t, m.c, func() bool { return len(m.dev.offers) > 0 })
	<-m.dev.offers
	// The source is created while the client lacks the cap (no revalidation
	// ran, so the device lives on), and set after it got it back: still
	// refused, a grant applies to the next source only.
	setPermissions(t, s, allowAllForTest(t, domain.CapInputMethod), false)
	src := m.source(t)
	roundtrip(t, m.c)
	if !s.display.Do(func() {
		for _, source := range s.controlSources {
			if !source.denied || len(source.mimes) != 0 {
				t.Errorf("denied source recorded MIME types: %v", source.mimes)
			}
		}
	}) {
		t.Fatal("display stopped")
	}
	setPermissions(t, s, allowAllForTest(t, domain.CapClipboard), false)
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, src.ID())
	roundtrip(t, m.c)
	dispatchUntil(t, m.c, func() bool { return src.cancelled > 0 })
	requestProtocol(t, m.c, src.ID(), extdatacontrol.ExtDataControlSourceV1RequestOffer, "text/plain")
	roundtrip(t, m.c)
	if id, ok := a.selection(t); ok {
		t.Fatalf("denied source announced as %d", id)
	}
	onDisplay(t, s, func() {
		if s.selections[selClipboard] != nil {
			t.Error("denied source became the selection")
		}
	})
	if len(m.dev.offers) != 0 {
		t.Fatal("manager saw the denied source")
	}
	// A source created with the cap works.
	ok := m.source(t)
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, ok.ID())
	roundtrip(t, m.c)
	if id, ok := a.selection(t); !ok || id == 0 {
		t.Fatal("allowed source not announced")
	}
}

// Revoking CapClipboard finishes the client's devices, which get no more
// selections, and its existing sources can no longer be set.
func TestDataControlRevocationFinishes(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)
	m := newControlClient(t, s, dir)
	dispatchUntil(t, m.c, func() bool { return len(m.dev.offers) > 0 })
	<-m.dev.offers
	src := m.source(t)
	roundtrip(t, m.c)
	var retained *clipSource
	onDisplay(t, s, func() {
		for _, source := range s.controlSources {
			retained = source
		}
		if len(s.controlSources) != 1 || retained.denied || len(retained.mimes) != 1 || retained.mimes[0] != "text/plain" {
			t.Fatal("expected one authorized source retaining text/plain before revocation")
		}
	})

	setPermissions(t, s, allowAllForTest(t, domain.CapInputMethod), true)
	dispatchUntil(t, m.c, func() bool { return m.dev.finished > 0 })
	onDisplay(t, s, func() {
		if !retained.denied || retained.mimes != nil {
			t.Errorf("revoked source: denied=%v, retained MIME types=%v", retained.denied, retained.mimes)
		}
		for _, d := range s.clipDevices {
			if d.control {
				t.Error("revoked device still tracked")
			}
		}
	})
	// Another source does not reach the finished device.
	a.copy(t)
	if _, ok := a.selection(t); !ok {
		t.Fatal("focused client got no offer")
	}
	roundtrip(t, m.c)
	if len(m.dev.offers) != 0 {
		t.Fatal("finished device got a selection")
	}
	// The revoked client's source cannot be set, even once the grant is back
	// and from a new device.
	setPermissions(t, s, allowAllForTest(t, domain.CapClipboard), true)
	if m.dev.finished != 1 {
		t.Fatalf("finished %d times", m.dev.finished)
	}
	next := m.device(t)
	dispatchUntil(t, m.c, func() bool { return len(next.offers) > 0 })
	held := <-next.offers
	requestProtocol(t, m.c, next.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, src.ID())
	roundtrip(t, m.c)
	dispatchUntil(t, m.c, func() bool { return src.cancelled > 0 })
	if id, ok := a.selection(t); ok {
		t.Fatalf("revoked source announced as %d", id)
	}
	if held == 0 || len(next.offers) != 0 {
		t.Fatal("revoked source replaced the selection")
	}
}

func TestDataControlRetainedOfferCannotReceive(t *testing.T) {
	for _, reason := range []string{"device destroyed", "policy swapped", "device finished"} {
		t.Run(reason, func(t *testing.T) {
			s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
			a := newClipClient(t, s, dir, events)
			a.focus(t, commands)
			m := newControlClient(t, s, dir)
			<-m.dev.offers // Initial empty selection, delivered by device's roundtrip.
			src := a.copy(t)
			dispatchUntil(t, m.c, func() bool { return len(m.dev.offers) > 0 })
			offer := <-m.dev.offers
			if offer == 0 {
				t.Fatal("no clipboard offer")
			}
			if reason == "device destroyed" {
				requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestDestroy)
				roundtrip(t, m.c)
			} else {
				setPermissions(t, s, permStore(t, ""), reason == "device finished")
			}
			var fds [2]int
			if err := unix.Pipe2(fds[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fds[0]) }()
			err := wireRequest(m.c, offer, uint16(extdatacontrol.ExtDataControlOfferV1RequestReceive), []int{fds[1]}, "text/plain")
			_ = unix.Close(fds[1])
			if err != nil {
				t.Fatal(err)
			}
			roundtrip(t, m.c, a.c)
			if len(src.sends) != 0 {
				t.Fatal("retained offer requested data from the source")
			}
			var buf [1]byte
			if n, err := unix.Read(fds[0], buf[:]); n != 0 || err != nil {
				t.Fatalf("refused receive must close its fd: read = %d, %v", n, err)
			}
		})
	}
}

func TestDataControlRevocationWithdrawsSelectedSources(t *testing.T) {
	s, events, commands, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)
	m := newControlClient(t, s, dir)
	clip, primary := m.source(t), m.source(t)
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, clip.ID())
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetPrimarySelection, primary.ID())
	roundtrip(t, m.c, a.c)
	if id, ok := a.selection(t); !ok || id == 0 {
		t.Fatal("focused client did not receive the selected clipboard source")
	}
	if !s.display.Do(func() {
		for kind, src := range s.selections {
			if src == nil {
				t.Errorf("selection %d was not installed", kind)
			}
		}
	}) {
		t.Fatal("display stopped")
	}

	deny := permStore(t, "")
	setPermissions(t, s, deny, true)
	setPermissions(t, s, deny, true)
	roundtrip(t, m.c, a.c)
	if clip.cancelled != 1 || primary.cancelled != 1 {
		t.Fatalf("cancellations: clipboard=%d primary=%d; want one each", clip.cancelled, primary.cancelled)
	}
	if id, ok := a.selection(t); !ok || id != 0 {
		t.Fatalf("focused client retained selection %d", id)
	}
	if !s.display.Do(func() {
		for kind, src := range s.selections {
			if src != nil {
				t.Errorf("selection %d retained its revoked source", kind)
				continue
			}
			if fd := s.xSelectionRead(kind, "text/plain"); fd >= 0 {
				_ = unix.Close(fd)
				t.Errorf("selection %d remained readable by X11", kind)
			}
		}
	}) {
		t.Fatal("display stopped")
	}
}

func TestDataControlSetChecksCurrentPermission(t *testing.T) {
	s, _, _, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	m := newControlClient(t, s, dir)
	src := m.source(t)
	roundtrip(t, m.c)
	setPermissions(t, s, permStore(t, ""), false)
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, src.ID())
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetPrimarySelection, src.ID())
	roundtrip(t, m.c)
	if !s.display.Do(func() {
		if s.selections[selClipboard] != nil || s.selections[selPrimary] != nil {
			t.Error("unauthorized data-control source installed")
		}
	}) {
		t.Fatal("display stopped")
	}
}

func TestDataControlRevalidationDropsDestroyedDevice(t *testing.T) {
	s, _, _, dir := keyboardServer(t, withCaps(t, domain.CapClipboard))
	m := newControlClient(t, s, dir)
	requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestDestroy)
	roundtrip(t, m.c)
	if !s.display.Do(func() {
		before := s.clipDevices
		s.onPermissionsChanged()
		if len(s.clipDevices) != 0 {
			t.Error("dead device retained after revalidation")
		}
		for _, d := range before {
			if d != nil {
				t.Error("discarded device retained in the backing array")
			}
		}
	}) {
		t.Fatal("display stopped")
	}
}

func TestDataControlSendsCheckCurrentPermission(t *testing.T) {
	for _, shape := range []string{"policy swap", "grant expiry"} {
		t.Run(shape, func(t *testing.T) {
			for _, path := range []string{"announce", "source transfer", "X11 source transfer"} {
				t.Run(path, func(t *testing.T) {
					testDataControlSendRevocation(t, shape == "grant expiry", path)
				})
			}
		})
	}
}

func testDataControlSendRevocation(t *testing.T, expire bool, path string) {
	t.Helper()
	s, events, commands, dir := keyboardServer(t)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	grant := permStore(t, selfExe(t)+" clipboard until="+until.Format(time.RFC3339)+"\n")
	setPermissions(t, s, grant, false)
	policy := grant.Policy()
	clk := portsmocks.NewMockClock(t)
	now := until.Add(-time.Minute)
	clk.EXPECT().Now().RunAndReturn(func() time.Time { return now }).Maybe()
	var generation uint64
	onDisplay(t, s, func() {
		s.clock = clk
		generation = s.permissionGeneration
	})
	a := newClipClient(t, s, dir, events)
	a.focus(t, commands)
	m := newControlClient(t, s, dir)
	if len(m.dev.offers) != 1 || <-m.dev.offers != 0 || m.dev.finished != 0 {
		t.Fatal("control device did not receive initial empty selection")
	}
	revoke := func() {
		if expire {
			onDisplay(t, s, func() { now = until.Add(time.Minute) })
		} else {
			setPermissions(t, s, permStore(t, ""), false)
		}
	}

	if path == "announce" {
		revoke()
		a.copy(t)
		roundtrip(t, m.c)
		if m.dev.finished != 1 || m.dev.dataOffers != 0 || len(m.dev.offers) != 0 {
			t.Errorf("revoked device: finished=%d, data offers=%d, selections=%d", m.dev.finished, m.dev.dataOffers, len(m.dev.offers))
		}
	} else {
		src := m.source(t)
		requestProtocol(t, m.c, m.dev.ID(), extdatacontrol.ExtDataControlDeviceV1RequestSetSelection, src.ID())
		roundtrip(t, m.c, a.c)
		if len(a.device.offers) != 1 {
			t.Fatal("no focused selection before revocation")
		}
		offer := <-a.device.offers
		if offer == 0 {
			t.Fatal("selection was empty before revocation")
		}
		revoke()
		if path == "X11 source transfer" {
			onDisplay(t, s, func() {
				if fd := s.xSelectionRead(selClipboard, "text/plain"); fd >= 0 {
					_ = unix.Close(fd)
					t.Error("X11 read opened a revoked transfer")
				}
			})
		} else {
			var fds [2]int
			if err := unix.Pipe2(fds[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fds[0]) }()
			err := wireRequest(a.c, offer, uint16(wayland.DataOfferRequestReceive), []int{fds[1]}, "text/plain")
			_ = unix.Close(fds[1])
			if err != nil {
				t.Fatal(err)
			}
			roundtrip(t, a.c)
			var b [1]byte
			if n, err := unix.Read(fds[0], b[:]); n != 0 || err != nil {
				t.Errorf("refused transfer pipe: read = %d, %v; want EOF", n, err)
			}
		}
		roundtrip(t, m.c, a.c)
		if src.sends != 0 || src.cancelled != 1 {
			t.Errorf("revoked source: sends=%d, cancelled=%d", src.sends, src.cancelled)
		}
		if len(a.device.offers) != 1 || <-a.device.offers != 0 {
			t.Error("focused selection was not withdrawn")
		}
	}
	onDisplay(t, s, func() {
		for _, d := range s.clipDevices {
			if d.control {
				t.Error("revoked control device still tracked")
			}
		}
		for _, src := range s.controlSources {
			if !src.denied || len(src.mimes) != 0 || s.selections[selClipboard] == src {
				t.Error("revoked source was not made inert")
			}
		}
		if s.permissionGeneration != generation || (expire && s.permissions.Policy() != policy) {
			t.Error("test did not exercise revocation before the watcher")
		}
	})
}
