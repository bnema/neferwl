package wayland

import (
	"reflect"
	"slices"
	"strings"

	"github.com/bnema/neferwl/internal/domain"

	"bnema.dev/purego-libwayland/server"
	wlr "github.com/bnema/go-wayland-bindings/server/wlroutputmanagement"
)

type managementHead struct {
	res           *wlr.ZwlrOutputHeadV1
	modes         map[*server.Resource]domain.OutputMode
	modeResources []*wlr.ZwlrOutputModeV1
	info          domain.OutputHead
}
type outputManager struct {
	s       *Server
	res     *wlr.ZwlrOutputManagerV1
	heads   map[string]*managementHead
	stopped bool
	waiting bool // refused at bind, until a grant (deferGrant)
	// Unsubmitted configurations. Submitted ones awaiting a result are in outputReplies.
	configurations map[*outputConfiguration]struct{}
	places         map[string]domain.OutputPlacement
}

// registerOutputManagement advertises wlr-output-management to unsandboxed
// clients; only a client holding CapOutputs (mayUse, permission.go) gets a
// live manager: any other one waits, with no head, until a grant
// (deferGrant). A client whose grant goes is finished
// (revalidateOutputManagers).
func registerOutputManagement(d *server.Display, s *Server) error {
	if err := wlr.NewZwlrOutputManagerV1Global(d, 4, func(c server.Client, v, id uint32) {
		m := &outputManager{s: s, heads: map[string]*managementHead{}, places: map[string]domain.OutputPlacement{}}
		res, err := wlr.NewZwlrOutputManagerV1(c, int32(v), id, m)
		if err != nil {
			return
		}
		m.res = res
		activate := func() {
			if m.stopped {
				return
			}
			s.outputManagers = append(s.outputManagers, m)
			res.OnDestroy = func() { s.outputManagers = removeItem(s.outputManagers, m) }
			for _, h := range s.outputHeads.Heads {
				m.addHead(h)
			}
			m.update()
			res.SendDone(s.managementSerial)
		}
		if !s.mayUse(c, domain.CapOutputs) {
			// Refused: silent and unlisted until a grant. Its configurations
			// are cancelled: it has seen no serial.
			m.waiting = true
			res.OnDestroy = s.deferGrant(c, domain.CapOutputs, func() { m.waiting = false; activate() })
			return
		}
		activate()
	}); err != nil {
		return err
	}
	s.onPermissionWatch(s.revalidateOutputManagers)
	return nil
}
func (m *outputManager) Stop(_ *wlr.ZwlrOutputManagerV1) { m.finish() }

// finish ends the manager: it stops, sends finished, and the server
// destroys it.
func (m *outputManager) finish() {
	m.stopped = true
	for c := range m.configurations {
		c.cancel()
	}
	clear(m.configurations)
	// Admitted configurations keep their reply until core completes them.
	m.res.SendFinished()
	m.res.Destroy()
}

// revalidateOutputManagers finishes the manager of every client that no
// longer holds CapOutputs after a policy change, then removes it from
// Server.outputManagers. Finishing cancels only unsubmitted configurations.
// Display goroutine only (onPermissionWatch).
func (s *Server) revalidateOutputManagers() {
	s.outputManagers = slices.DeleteFunc(s.outputManagers, func(m *outputManager) bool {
		if !m.res.Alive() {
			return true
		}
		if s.mayUse(m.res.Client(), domain.CapOutputs) {
			return false
		}
		// The compaction owns removal; do not mutate the slice on destroy.
		m.res.OnDestroy = nil
		m.finish()
		return true
	})
}
func (m *outputManager) CreateConfiguration(r *wlr.ZwlrOutputManagerV1, id, serial uint32) {
	c := &outputConfiguration{manager: m, heads: map[string]*headConfiguration{}, serial: serial}
	res, err := wlr.NewZwlrOutputConfigurationV1(r.Client(), r.Version(), id, c)
	if err != nil {
		return
	}
	c.res = res
	res.OnDestroy = func() {
		delete(m.configurations, c)
		for _, h := range c.heads {
			if h.res != nil {
				h.res.Destroy()
			}
		}
		for id, pending := range m.s.outputReplies {
			if pending == c {
				delete(m.s.outputReplies, id)
			}
		}
	}
	if m.waiting || serial != m.s.managementSerial {
		c.cancel()
		return
	}
	if m.configurations == nil {
		m.configurations = make(map[*outputConfiguration]struct{})
	}
	m.configurations[c] = struct{}{}
}
func (m *outputManager) addHead(info domain.OutputHead) {
	h := &managementHead{info: info, modes: map[*server.Resource]domain.OutputMode{}}
	res, err := wlr.NewZwlrOutputHeadV1(m.res.Client(), m.res.Version(), 0, managementHeadHandler{})
	if err != nil {
		return
	}
	h.res = res
	m.heads[info.Info.Name] = h
	m.res.SendHead(res)
	res.SendName(info.Info.Name)
	make, model, serial := info.Info.Make, info.Info.Model, info.Info.Serial
	if info.Info.Virtual {
		make, model, serial = "NeferWL", "Virtual", ""
	}
	desc := strings.Join(strings.Fields(make+" "+model+" "+serial+" ("+info.Info.Name+")"), " ")
	res.SendDescription(desc)
	if !info.Info.Virtual && info.Info.PhysicalW > 0 && info.Info.PhysicalH > 0 {
		res.SendPhysicalSize(int32(info.Info.PhysicalW), int32(info.Info.PhysicalH))
	}
	if res.Version() >= 2 {
		res.SendMake(make)
		res.SendModel(model)
		res.SendSerialNumber(serial)
	}
	for _, mode := range info.Modes {
		mr, e := wlr.NewZwlrOutputModeV1(res.Client(), min(res.Version(), 3), 0, managementModeHandler{})
		if e != nil {
			continue
		}
		h.modes[mr.Resource] = mode
		h.modeResources = append(h.modeResources, mr)
		mr.OnDestroy = func() {
			delete(h.modes, mr.Resource)
			h.modeResources = removeItem(h.modeResources, mr)
		}
		res.SendMode(mr)
		mr.SendSize(int32(mode.Width), int32(mode.Height))
		mr.SendRefresh(int32(mode.RefreshMilli))
		if mode.Preferred {
			mr.SendPreferred()
		}
	}
	m.sendState(h, info)
}

//hexcheck:ignore suspicious-business-logic-in-adapter compares inventory values and sends protocol updates without deciding output policy
func (m *outputManager) update() {
	if m.stopped {
		return
	}
	wanted := map[string]domain.OutputHead{}
	for _, h := range m.s.outputHeads.Heads {
		wanted[h.Info.Name] = h
	}
	for name, h := range m.heads {
		if _, ok := wanted[name]; !ok {
			h.res.SendFinished()
			for _, mode := range h.modeResources {
				mode.SendFinished()
			}
			delete(m.heads, name)
			delete(m.places, name)
		}
	}
	for _, info := range m.s.outputHeads.Heads {
		h := m.heads[info.Info.Name]
		if h != nil && (!reflect.DeepEqual(h.info.Modes, info.Modes) || h.info.Info.Make != info.Info.Make || h.info.Info.Model != info.Info.Model || h.info.Info.Serial != info.Info.Serial || h.info.Info.PhysicalW != info.Info.PhysicalW || h.info.Info.PhysicalH != info.Info.PhysicalH) {
			h.res.SendFinished()
			for _, mode := range h.modeResources {
				mode.SendFinished()
			}
			delete(m.heads, info.Info.Name)
			delete(m.places, info.Info.Name)
			h = nil
		}
		if h == nil {
			m.addHead(info)
			continue // addHead has already sent the initial state.
		}
		changed := !reflect.DeepEqual(h.info, info)
		placementChanged := !m.places[info.Info.Name].Equal(m.s.placementFor(info.Info.Name))
		if !changed && !placementChanged {
			continue
		}
		m.sendState(h, info)
	}
}
func (m *outputManager) sendState(h *managementHead, info domain.OutputHead) {
	h.info = info
	enabled := int32(0)
	if info.Enabled {
		enabled = 1
	}
	h.res.SendEnabled(enabled)
	if info.Enabled {
		for res, mode := range h.modes {
			if info.Current != nil && mode.Width == info.Current.Width && mode.Height == info.Current.Height && mode.RefreshMilli == info.Current.RefreshMilli {
				h.res.SendCurrentMode(wlr.WrapZwlrOutputModeV1(res))
				break
			}
		}
		place := m.s.placementFor(info.Info.Name)
		if place.Info.Name != "" {
			h.res.SendPosition(int32(place.X), int32(place.Y))
			h.res.SendScale(server.FixedFromFloat(place.Scale))
			h.res.SendTransform(int32(place.Transform))
		} else {
			h.res.SendTransform(0)
		}
	}
	m.places[info.Info.Name] = m.s.placementFor(info.Info.Name)
}
func (s *Server) placementFor(name string) domain.OutputPlacement {
	for _, p := range s.outputPlaces {
		if p.Info.Name == name {
			return p
		}
	}
	return domain.OutputPlacement{}
}
func (s *Server) setOutputHeads(h domain.OutputHeads) {
	if reflect.DeepEqual(s.outputHeads, h) {
		return
	}
	s.outputHeads = h
	s.castInventoryChanged()
	s.refreshOutputManagers()
}
func (s *Server) refreshOutputManagers() {
	s.managementSerial++
	if s.managementSerial == 0 {
		s.managementSerial++
	}
	// Walk backwards because finish removes the manager through OnDestroy.
	for i := len(s.outputManagers) - 1; i >= 0; i-- {
		m := s.outputManagers[i]
		if m.stopped || !m.res.Alive() {
			continue
		}
		if !s.mayUseCached(m.res.Client(), domain.CapOutputs) {
			m.finish()
			continue
		}
		m.update()
		m.res.SendDone(s.managementSerial)
	}
}

type managementHeadHandler struct{}

func (managementHeadHandler) Release(*wlr.ZwlrOutputHeadV1) {}

type managementModeHandler struct{}

func (managementModeHandler) Release(*wlr.ZwlrOutputModeV1) {}
