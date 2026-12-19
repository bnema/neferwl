package wayland

import (
	"bnema.dev/purego-libwayland/server"
	"github.com/bnema/go-wayland-bindings/server/extdatacontrol"
	"github.com/bnema/go-wayland-bindings/server/primaryselection"
	"github.com/bnema/go-wayland-bindings/server/wayland"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
)

// The clipboard (wl_data_device) and the primary selection
// (zwp_primary_selection_v1) each hold one source. Only the client with
// keyboard focus may set them and sees them; clipboard managers such as
// cliphist and wl-clipboard use ext_data_control_v1, which sees and sets
// both without focus. Any client may bind it, but only one holding
// CapClipboard gets a working device or source (controlManager), and one
// that loses it is cut off (revalidateClipboard). Pasting hands the reader's
// pipe to the source client: the data never goes through neferwl. Drag and drop (wl_data_device
// start_drag, dnd.go) is a drag core runs and wayland speaks to the source
// and the target; the primary selection and ext_data_control have none.

// protected is a defensive DISPLAY admission check, not lock ownership.
func (s *Server) protected() bool {
	return s.security != nil && s.security.Snapshot().Protected
}

const (
	selClipboard = iota
	selPrimary
)

// clipSource is a client's offer: its MIME types and how to ask for data.
type clipSource struct {
	client server.Client
	mimes  []string
	send   func(mime string, fd int)
	cancel func()
	alive  func() bool
	// used: the source was set, rejected or dragged; it cannot be set
	// again and takes no more MIME types.
	used bool
	// x11: the offer is an X client's selection (xSource), not a Wayland one.
	x11 bool
	// control sources require CapClipboard for every new transfer.
	control bool
	// denied: a data-control source whose client does not hold
	// CapClipboard, or lost it; it never becomes a selection.
	denied bool
	// res is the wl_data_source (nil for the other protocols); actions are
	// its set_actions, for drag and drop only (dnd.go).
	res        *wayland.DataSource
	actions    uint32
	actionsSet bool
}

// addMime records a MIME type offered before the source is used.
func (src *clipSource) addMime(mime string) bool {
	if src.used {
		return false
	}
	src.mimes = append(src.mimes, mime)
	return true
}

// clipDevice receives selections for one client.
type clipDevice struct {
	client server.Client
	// control devices (ext_data_control_v1) see every selection.
	control bool
	kinds   [2]bool
	alive   func() bool
	// offer announces src (nil clears) as the selection of kind.
	offer func(kind int, src *clipSource)
	// finish ends a control device whose client lost CapClipboard; nil
	// for the focus-bound devices.
	finish func()
}

func registerClipboard(d *server.Display, s *Server) error {
	for _, register := range []func() error{
		func() error {
			return wayland.NewDataDeviceManagerGlobal(d, 3, func(c server.Client, v, id uint32) {
				_, _ = wayland.NewDataDeviceManager(c, int32(v), id, dataManager{s})
			})
		},
		func() error {
			return primaryselection.NewZwpPrimarySelectionDeviceManagerV1Global(d, 1, func(c server.Client, v, id uint32) {
				_, _ = primaryselection.NewZwpPrimarySelectionDeviceManagerV1(c, int32(v), id, primaryManager{s})
			})
		},
		func() error {
			err := extdatacontrol.NewExtDataControlManagerV1Global(d, 1, func(c server.Client, v, id uint32) {
				_, _ = extdatacontrol.NewExtDataControlManagerV1(c, int32(v), id, controlManager{s})
			})
			if err == nil {
				s.onPermissionWatch(s.revalidateClipboard)
			}
			return err
		},
	} {
		if err := register(); err != nil {
			return err
		}
	}
	return nil
}

// focusedClient is the client with keyboard focus.
func (s *Server) focusedClient() (server.Client, bool) {
	surf, _ := s.focusTarget(s.seat.focused)
	if surf == nil {
		return server.Client{}, false
	}
	return surf.Client(), true
}

// setSelection makes src the selection of kind and announces it. A
// replaced source is cancelled.
func (s *Server) setSelection(kind int, src *clipSource) {
	if s.protected() {
		if src != nil && src != s.selections[kind] && src.alive() {
			src.cancel()
		}
		s.exposeToX(kind, nil) // X clients must not read a protected selection
		return
	}
	old := s.selections[kind]
	if old == src {
		return
	}
	s.selections[kind] = src
	if old != nil && old.alive() {
		old.cancel()
	}
	s.announceAll(kind)
	s.exposeToX(kind, src)
}

// announceAll sends the selection of kind to the focused client and to
// clipboard managers.
func (s *Server) announceAll(kind int) {
	c, ok := s.focusedClient()
	s.announce(kind, func(d *clipDevice) bool { return d.control || ok && d.client == c })
}

// announce sends the selection of kind to the devices matching want.
func (s *Server) announce(kind int, want func(*clipDevice) bool) {
	if s.protected() {
		return
	}
	src := s.selections[kind]
	if src != nil && !src.alive() {
		src, s.selections[kind] = nil, nil
	}
	alive := s.clipDevices[:0]
	for _, d := range s.clipDevices {
		if !d.alive() {
			continue
		}
		if d.kinds[kind] && want(d) {
			if d.control && !s.mayUseCached(d.client, domain.CapClipboard) {
				s.finishClipDevice(d)
				continue
			}
			d.offer(kind, src)
		}
		alive = append(alive, d)
	}
	clear(s.clipDevices[len(alive):])
	s.clipDevices = alive
}

// focusSelections gives a client that just got keyboard focus the current
// selections, as the protocol asks before its keyboard enter.
func (s *Server) focusSelections() {
	c, ok := s.focusedClient()
	if !ok {
		return
	}
	for kind := range s.selections {
		s.announce(kind, func(d *clipDevice) bool { return !d.control && d.client == c })
	}
}

// addClipDevice tracks a device and sends it the selections it may see.
func (s *Server) addClipDevice(d *clipDevice) {
	s.clipDevices = append(s.clipDevices, d)
	if s.protected() {
		return
	}
	c, ok := s.focusedClient()
	if !d.control && (!ok || d.client != c) {
		return
	}
	for kind, src := range s.selections {
		if d.kinds[kind] {
			if src != nil && !src.alive() {
				src = nil
			}
			d.offer(kind, src)
		}
	}
}

// sourceGone clears the selections held by a destroyed source.
func (s *Server) sourceGone(src *clipSource) {
	s.dndSourceGone(src)
	s.withdrawSelections(src)
}

// withdrawSelections clears and re-announces every selection held by src,
// including clearing X11 exposure while the session is protected.
func (s *Server) withdrawSelections(src *clipSource) (withdrawn bool) {
	for kind := range s.selections {
		if s.selections[kind] == src {
			s.selections[kind] = nil
			withdrawn = true
			s.announceAll(kind)
			s.exposeToX(kind, nil)
		}
	}
	return withdrawn
}

// maySet reports whether a client may set the selection: only the
// focused one. Any client holding an offer may read it.
func (s *Server) maySet(c server.Client) bool {
	f, ok := s.focusedClient()
	return !s.protected() && ok && f == c
}

// setFocused sets a selection from a focus-bound device. A used source is
// ignored (it was already cancelled unless it is the current one); an
// unfocused client's source is cancelled.
func (s *Server) setFocused(c server.Client, kind int, src *clipSource) {
	if src != nil && src.used {
		return
	}
	if src != nil {
		src.used = true
	}
	if !s.maySet(c) {
		if src != nil {
			src.cancel()
		}
		return
	}
	s.setSelection(kind, src)
}

// receive hands the reader's pipe to the source if it is still the
// selection; the fd is always closed here (the event dups it). Protection
// rejects even previously announced offers. Transfers accepted before protection
// are client-to-client: their already handed-off pipes cannot be revoked here.
func (s *Server) receive(kind int, src *clipSource, mime string, fd int) {
	defer logging.CloseFD(s.log, fd, "clipboard pipe")
	if s.protected() || s.selections[kind] != src || !src.alive() || !s.mayTransferSelection(src) {
		return
	}
	for _, m := range src.mimes {
		if m == mime {
			src.send(mime, fd)
			return
		}
	}
}

// wl_data_device_manager

type dataManager struct{ server *Server }

func (m dataManager) CreateDataSource(r *wayland.DataDeviceManager, id uint32) {
	src := &clipSource{client: r.Client()}
	res, err := wayland.NewDataSource(r.Client(), r.Version(), id, dataSource{src})
	if err != nil {
		return
	}
	src.res = res
	src.send = func(mime string, fd int) { res.SendSend(mime, fd) }
	src.cancel = res.SendCancelled
	src.alive = res.Alive
	m.server.dataSources[res.Resource] = src
	res.OnDestroy = func() {
		delete(m.server.dataSources, res.Resource)
		m.server.sourceGone(src)
	}
}
func (m dataManager) GetDataDevice(r *wayland.DataDeviceManager, id uint32, _ *wayland.Seat) {
	s := m.server
	res, err := wayland.NewDataDevice(r.Client(), r.Version(), id, dataDevice{s})
	if err != nil {
		return
	}
	s.addDataDevice(r.Client(), res)
	s.addClipDevice(&clipDevice{client: r.Client(), kinds: [2]bool{selClipboard: true}, alive: res.Alive, offer: func(kind int, src *clipSource) {
		if src == nil {
			res.SendSelection(nil)
			return
		}
		offer, err := wayland.NewDataOffer(res.Client(), res.Version(), 0, dataOffer{s, src})
		if err != nil {
			return
		}
		res.SendDataOffer(offer)
		for _, mime := range src.mimes {
			offer.SendOffer(mime)
		}
		res.SendSelection(offer)
	}})
}
func (dataManager) Release(r *wayland.DataDeviceManager) { r.Destroy() }

type dataSource struct{ src *clipSource }

func (d dataSource) Offer(_ *wayland.DataSource, mime string) { d.src.addMime(mime) }
func (dataSource) Destroy(*wayland.DataSource)                {}

// SetActions records the actions the source allows for a drag: once only,
// before the drag.
func (d dataSource) SetActions(r *wayland.DataSource, actions uint32) {
	switch {
	case actions&^dndAllActions != 0:
		r.PostError(uint32(wayland.DataSourceErrorInvalidActionMask), "invalid action mask")
	case d.src.actionsSet || d.src.used:
		r.PostError(uint32(wayland.DataSourceErrorInvalidSource), "actions set twice or on a used source")
	default:
		d.src.actions, d.src.actionsSet = actions, true
	}
}

type dataDevice struct{ server *Server }

// StartDrag starts a drag answering the client's current press (dnd.go);
// anything else cancels the source.
func (d dataDevice) StartDrag(r *wayland.DataDevice, src *wayland.DataSource, origin, icon *wayland.Surface, serial uint32) {
	d.server.startDrag(r, src, origin, icon, serial)
}
func (d dataDevice) SetSelection(r *wayland.DataDevice, res *wayland.DataSource, _ uint32) {
	s := d.server
	var src *clipSource
	if res != nil {
		src = s.dataSources[res.Resource]
		if src == nil {
			return
		}
		if src.actionsSet {
			// Actions make a source drag-and-drop only.
			res.PostError(uint32(wayland.DataSourceErrorInvalidSource), "source with dnd actions used as selection")
			return
		}
	}
	s.setFocused(r.Client(), selClipboard, src)
}
func (dataDevice) Release(r *wayland.DataDevice) { r.Destroy() }

type dataOffer struct {
	server *Server
	src    *clipSource
}

func (dataOffer) Accept(*wayland.DataOffer, uint32, string) {}
func (o dataOffer) Receive(_ *wayland.DataOffer, mime string, fd int) {
	o.server.receive(selClipboard, o.src, mime, fd)
}
func (dataOffer) Destroy(*wayland.DataOffer)                    {}
func (dataOffer) Finish(*wayland.DataOffer)                     {}
func (dataOffer) SetActions(*wayland.DataOffer, uint32, uint32) {}

// zwp_primary_selection_device_manager_v1

type primaryManager struct{ server *Server }

func (m primaryManager) CreateSource(r *primaryselection.ZwpPrimarySelectionDeviceManagerV1, id uint32) {
	src := &clipSource{client: r.Client()}
	res, err := primaryselection.NewZwpPrimarySelectionSourceV1(r.Client(), r.Version(), id, primarySource{src})
	if err != nil {
		return
	}
	src.send = func(mime string, fd int) { res.SendSend(mime, fd) }
	src.cancel = res.SendCancelled
	src.alive = res.Alive
	m.server.primarySources[res.Resource] = src
	res.OnDestroy = func() {
		delete(m.server.primarySources, res.Resource)
		m.server.sourceGone(src)
	}
}
func (m primaryManager) GetDevice(r *primaryselection.ZwpPrimarySelectionDeviceManagerV1, id uint32, _ *wayland.Seat) {
	s := m.server
	res, err := primaryselection.NewZwpPrimarySelectionDeviceV1(r.Client(), r.Version(), id, primaryDevice{s})
	if err != nil {
		return
	}
	s.addClipDevice(&clipDevice{client: r.Client(), kinds: [2]bool{selPrimary: true}, alive: res.Alive, offer: func(kind int, src *clipSource) {
		if src == nil {
			res.SendSelection(nil)
			return
		}
		offer, err := primaryselection.NewZwpPrimarySelectionOfferV1(res.Client(), res.Version(), 0, primaryOffer{s, src})
		if err != nil {
			return
		}
		res.SendDataOffer(offer)
		for _, mime := range src.mimes {
			offer.SendOffer(mime)
		}
		res.SendSelection(offer)
	}})
}
func (primaryManager) Destroy(*primaryselection.ZwpPrimarySelectionDeviceManagerV1) {}

type primarySource struct{ src *clipSource }

func (p primarySource) Offer(_ *primaryselection.ZwpPrimarySelectionSourceV1, mime string) {
	p.src.addMime(mime)
}
func (primarySource) Destroy(*primaryselection.ZwpPrimarySelectionSourceV1) {}

type primaryDevice struct{ server *Server }

func (d primaryDevice) SetSelection(r *primaryselection.ZwpPrimarySelectionDeviceV1, res *primaryselection.ZwpPrimarySelectionSourceV1, _ uint32) {
	s := d.server
	var src *clipSource
	if res != nil {
		src = s.primarySources[res.Resource]
		if src == nil {
			return
		}
	}
	s.setFocused(r.Client(), selPrimary, src)
}
func (primaryDevice) Destroy(*primaryselection.ZwpPrimarySelectionDeviceV1) {}

type primaryOffer struct {
	server *Server
	src    *clipSource
}

func (o primaryOffer) Receive(_ *primaryselection.ZwpPrimarySelectionOfferV1, mime string, fd int) {
	o.server.receive(selPrimary, o.src, mime, fd)
}
func (primaryOffer) Destroy(*primaryselection.ZwpPrimarySelectionOfferV1) {}

// ext_data_control_manager_v1

// revalidateClipboard checks the data-control clients again after a policy
// change: a device whose client lost CapClipboard gets finished and no more
// selections, and its sources can no longer be set. Display goroutine only.
func (s *Server) revalidateClipboard() {
	allowed := map[server.Client]bool{}
	may := func(c server.Client) bool {
		ok, done := allowed[c]
		if !done {
			ok = s.mayUse(c, domain.CapClipboard)
			allowed[c] = ok
		}
		return ok
	}
	kept := s.clipDevices[:0]
	for _, d := range s.clipDevices {
		if !d.alive() {
			continue
		}
		if d.control && !may(d.client) {
			s.finishClipDevice(d)
			continue
		}
		kept = append(kept, d)
	}
	clear(s.clipDevices[len(kept):])
	s.clipDevices = kept
	for _, src := range s.controlSources {
		if !src.denied && !may(src.client) {
			s.revokeClipSource(src)
		}
	}
}

func (s *Server) finishClipDevice(d *clipDevice) {
	d.finish()
	s.log.Info().Int("pid", d.client.PID()).Msg("clipboard manager revoked")
}

func (s *Server) revokeClipSource(src *clipSource) {
	src.denied = true
	if s.withdrawSelections(src) && src.alive() {
		src.cancel()
	}
	src.mimes = nil
}

// mayTransferSelection checks the source, independently of the reader.
func (s *Server) mayTransferSelection(src *clipSource) bool {
	if !src.control {
		return true
	}
	if src.denied {
		return false
	}
	if s.mayUseCached(src.client, domain.CapClipboard) {
		return true
	}
	s.revokeClipSource(src)
	return false
}

type controlManager struct{ server *Server }

// CreateDataSource makes a data-control source; one of a client without
// CapClipboard is inert: it never becomes a selection.
func (m controlManager) CreateDataSource(r *extdatacontrol.ExtDataControlManagerV1, id uint32) {
	src := &clipSource{client: r.Client(), control: true, denied: !m.server.mayUse(r.Client(), domain.CapClipboard)}
	res, err := extdatacontrol.NewExtDataControlSourceV1(r.Client(), r.Version(), id, controlSource{src})
	if err != nil {
		return
	}
	src.send = func(mime string, fd int) { res.SendSend(mime, fd) }
	src.cancel = res.SendCancelled
	src.alive = res.Alive
	m.server.controlSources[res.Resource] = src
	res.OnDestroy = func() {
		delete(m.server.controlSources, res.Resource)
		m.server.sourceGone(src)
	}
}

// GetDataDevice makes a data-control device. One of a client without
// CapClipboard is finished at once and never sees a selection; a grant given
// later applies to the client's next device.
func (m controlManager) GetDataDevice(r *extdatacontrol.ExtDataControlManagerV1, id uint32, _ *wayland.Seat) {
	s := m.server
	dev := &controlDevice{server: s}
	res, err := extdatacontrol.NewExtDataControlDeviceV1(r.Client(), r.Version(), id, dev)
	if err != nil {
		return
	}
	res.OnDestroy = func() { dev.dead = true }
	finish := func() {
		dev.finished = true
		res.SendFinished()
	}
	var device *clipDevice
	if !s.mayUse(r.Client(), domain.CapClipboard) {
		// Silent until a grant, then it gets the selections.
		dev.waiting = true
		forget := s.deferGrant(r.Client(), domain.CapClipboard, func() {
			dev.waiting = false
			s.addClipDevice(device)
		})
		res.OnDestroy = func() { dev.dead = true; forget() }
	}
	device = &clipDevice{client: r.Client(), control: true, kinds: [2]bool{true, true}, alive: res.Alive, finish: finish, offer: func(kind int, src *clipSource) {
		send := res.SendSelection
		if kind == selPrimary {
			send = res.SendPrimarySelection
		}
		if src == nil {
			send(nil)
			return
		}
		offer, err := extdatacontrol.NewExtDataControlOfferV1(res.Client(), res.Version(), 0, controlOffer{s, dev, kind, src})
		if err != nil {
			return
		}
		res.SendDataOffer(offer)
		for _, mime := range src.mimes {
			offer.SendOffer(mime)
		}
		send(offer)
	}}
	if !dev.waiting {
		s.addClipDevice(device)
	}
}
func (controlManager) Destroy(*extdatacontrol.ExtDataControlManagerV1) {}

type controlSource struct{ src *clipSource }

func (c controlSource) Offer(r *extdatacontrol.ExtDataControlSourceV1, mime string) {
	if c.src.denied {
		return
	}
	if !c.src.addMime(mime) {
		r.PostError(uint32(extdatacontrol.ExtDataControlSourceV1ErrorInvalidOffer), "offer after the source was used")
	}
}
func (controlSource) Destroy(*extdatacontrol.ExtDataControlSourceV1) {}

// controlDevice is a data-control device; finished once its client is
// refused CapClipboard, after which its requests do nothing.
type controlDevice struct {
	server   *Server
	finished bool
	waiting  bool // refused at creation, until a grant (deferGrant)
	dead     bool // Shared by all offers, which can outlive the device resource.
}

func (d *controlDevice) SetSelection(r *extdatacontrol.ExtDataControlDeviceV1, res *extdatacontrol.ExtDataControlSourceV1) {
	d.set(r, selClipboard, res)
}
func (d *controlDevice) SetPrimarySelection(r *extdatacontrol.ExtDataControlDeviceV1, res *extdatacontrol.ExtDataControlSourceV1) {
	d.set(r, selPrimary, res)
}

// set lets a clipboard manager set a selection without focus. A source
// may be used once. A finished device sets nothing; a denied source is
// cancelled instead of becoming the selection.
func (d *controlDevice) set(r *extdatacontrol.ExtDataControlDeviceV1, kind int, res *extdatacontrol.ExtDataControlSourceV1) {
	if d.dead || d.finished || d.waiting || !d.server.mayUseCached(r.Client(), domain.CapClipboard) {
		return
	}
	s := d.server
	var src *clipSource
	if res != nil {
		src = s.controlSources[res.Resource]
		if src == nil {
			return
		}
		if src.denied {
			if !src.used && src.alive() {
				src.used = true
				src.cancel()
			}
			return
		}
		if src.used {
			r.PostError(uint32(extdatacontrol.ExtDataControlDeviceV1ErrorUsedSource), "source already used")
			return
		}
		src.used = true
	}
	s.setSelection(kind, src)
}
func (*controlDevice) Destroy(*extdatacontrol.ExtDataControlDeviceV1) {}

type controlOffer struct {
	server *Server
	dev    *controlDevice
	kind   int
	src    *clipSource
}

// Receive reads only for a live, authorized device.
func (o controlOffer) Receive(r *extdatacontrol.ExtDataControlOfferV1, mime string, fd int) {
	if o.dev.dead || o.dev.finished || o.dev.waiting || !o.server.mayUseCached(r.Client(), domain.CapClipboard) {
		logging.CloseFD(o.server.log, fd, "clipboard pipe")
		return
	}
	o.server.receive(o.kind, o.src, mime, fd)
}
func (controlOffer) Destroy(*extdatacontrol.ExtDataControlOfferV1) {}
