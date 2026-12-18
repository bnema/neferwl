package wayland

import (
	"slices"
	"testing"
	"time"

	"bnema.dev/wlturbo"
	extlist "github.com/bnema/go-wayland-bindings/server/extforeigntoplevellist"
	extws "github.com/bnema/go-wayland-bindings/server/extworkspace"
	wlrtop "github.com/bnema/go-wayland-bindings/server/wlrforeigntoplevelmanagement"
	wlrout "github.com/bnema/go-wayland-bindings/server/wlroutputmanagement"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// gatedManager is a global gated at bind by a cap: binding it gets a live
// manager (announce first) or finished, and a revocation finishes it.
type gatedManager struct {
	iface    string
	version  uint32
	cap      domain.Caps
	announce uint32 // the manager event that announces an object
	finished uint32
	// seed gives the server something to announce; listed counts the
	// server's managers.
	seed   func(t *testing.T, s *Server, c *wlturbo.Display, events <-chan ports.ClientEvent)
	listed func(s *Server) int
}

var gatedManagers = []gatedManager{
	{
		iface: "zwlr_foreign_toplevel_manager_v1", version: 3, cap: domain.CapWindows,
		announce: wlrtop.ZwlrForeignToplevelManagerV1EventToplevel, finished: wlrtop.ZwlrForeignToplevelManagerV1EventFinished,
		seed: seedWindow, listed: func(s *Server) int { return len(s.toplevelManagers) },
	},
	{
		iface: "ext_foreign_toplevel_list_v1", version: 1, cap: domain.CapWindows,
		announce: extlist.ExtForeignToplevelListV1EventToplevel, finished: extlist.ExtForeignToplevelListV1EventFinished,
		seed: seedWindow, listed: func(s *Server) int { return len(s.extToplevelLists) },
	},
	{
		iface: "ext_workspace_manager_v1", version: 1, cap: domain.CapWindows,
		announce: extws.ExtWorkspaceManagerV1EventWorkspace, finished: extws.ExtWorkspaceManagerV1EventFinished,
		seed: func(t *testing.T, s *Server, _ *wlturbo.Display, _ <-chan ports.ClientEvent) {
			t.Helper()
			snapshot := domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "1", Active: true}}}}}
			if !s.display.Do(func() { s.updateWorkspaces(snapshot) }) {
				t.Fatal("display stopped")
			}
		},
		listed: func(s *Server) int { return len(s.workspaceManagers) },
	},
	{
		iface: "zwlr_output_manager_v1", version: 4, cap: domain.CapOutputs,
		announce: wlrout.ZwlrOutputManagerV1EventHead, finished: wlrout.ZwlrOutputManagerV1EventFinished,
		seed: func(t *testing.T, s *Server, _ *wlturbo.Display, _ <-chan ports.ClientEvent) {
			t.Helper()
			if !s.display.Do(func() { s.setOutputHeads(testHead()) }) {
				t.Fatal("display stopped")
			}
		},
		listed: func(s *Server) int { return len(s.outputManagers) },
	},
}

// seedWindow maps a toplevel of c, so the toplevel lists have one to
// announce.
func seedWindow(t *testing.T, _ *Server, c *wlturbo.Display, events <-chan ports.ClientEvent) {
	t.Helper()
	surfaceMapper(t, c, events)()
}

// gateServer runs a lifecycle server whose policy is content, and returns
// the server and a client of it, seeded by g. The client runs the test
// binary.
func gateServer(t *testing.T, g gatedManager, content string) (*Server, *wlturbo.Display) {
	t.Helper()
	s, events, _, dir := lifecycleServer(t)
	setPermissions(t, s, permStore(t, content), false)
	c := protocolClient(t, s, dir)
	g.seed(t, s, c, events)
	return s, c
}

// setPermissions installs store as the policy in force, and with notify runs
// the revalidators as a policy change does.
func setPermissions(t *testing.T, s *Server, store *permissions.Store, notify bool) {
	t.Helper()
	if !s.display.Do(func() {
		s.permissions = store
		if notify {
			s.onPermissionsChanged()
		}
	}) {
		t.Fatal("display stopped")
	}
}

// bindGated binds g on c and records the opcodes of the manager's events.
func bindGated(t *testing.T, c *wlturbo.Display, g gatedManager) *eventProxy {
	t.Helper()
	p := &eventProxy{events: make(chan [2]uint32, 32)}
	p.SetID(bindVersion(t, c, g.iface, g.version))
	registerWireProxy(c, p)
	roundtripWithin(t, c, 2*time.Second)
	return p
}

// opcodes drains what p received so far; run a roundtrip first.
func opcodes(p *eventProxy) []uint32 {
	var out []uint32
	for {
		select {
		case e := <-p.events:
			out = append(out, e[0])
		default:
			return out
		}
	}
}

func listedOn(t *testing.T, s *Server, g gatedManager) int {
	t.Helper()
	n := -1
	if !s.display.Do(func() { n = g.listed(s) }) {
		t.Fatal("display stopped")
	}
	return n
}

// A client without the cap still sees the global; its bind gets finished
// and nothing else, and it is not listed. A client with it gets the
// inventory, and loses it with the grant: finished, and unlisted.
func TestPermissionGatedManagers(t *testing.T) {
	self := selfExe(t)
	for _, g := range gatedManagers {
		t.Run(g.iface, func(t *testing.T) {
			t.Run("denied", func(t *testing.T) {
				s, c := gateServer(t, g, permLine(self, domain.CapCapture))
				if _, ok := c.Registry().FindGlobal(g.iface); !ok {
					t.Fatalf("%s not advertised to a client without the cap", g.iface)
				}
				p := bindGated(t, c, g)
				if got := opcodes(p); !slices.Equal(got, []uint32{g.finished}) {
					t.Fatalf("denied bind got events %v, want only finished (%d)", got, g.finished)
				}
				if n := listedOn(t, s, g); n != 0 {
					t.Fatalf("denied manager listed: %d", n)
				}
			})
			t.Run("allowed then revoked", func(t *testing.T) {
				s, c := gateServer(t, g, permLine(self, g.cap))
				p := bindGated(t, c, g)
				got := opcodes(p)
				if !slices.Contains(got, g.announce) || slices.Contains(got, g.finished) {
					t.Fatalf("allowed bind got events %v, want an announcement (%d) and no finished", got, g.announce)
				}
				if n := listedOn(t, s, g); n != 1 {
					t.Fatalf("allowed manager listed %d times", n)
				}
				// A change that keeps the cap keeps the manager.
				setPermissions(t, s, permStore(t, permLine(self, g.cap|domain.CapCapture)), true)
				roundtripWithin(t, c, 2*time.Second)
				if got := opcodes(p); slices.Contains(got, g.finished) || listedOn(t, s, g) != 1 {
					t.Fatalf("kept grant finished the manager: %v", got)
				}
				setPermissions(t, s, permStore(t, permLine(self, domain.CapCapture)), true)
				roundtripWithin(t, c, 2*time.Second)
				if got := opcodes(p); !slices.Equal(got, []uint32{g.finished}) {
					t.Fatalf("revoked manager got %v, want only finished (%d)", got, g.finished)
				}
				if n := listedOn(t, s, g); n != 0 {
					t.Fatalf("revoked manager still listed: %d", n)
				}
			})
			t.Run("grant applies on the next bind", func(t *testing.T) {
				s, c := gateServer(t, g, permLine(self, domain.CapCapture))
				if got := opcodes(bindGated(t, c, g)); !slices.Equal(got, []uint32{g.finished}) {
					t.Fatalf("denied bind got %v", got)
				}
				setPermissions(t, s, permStore(t, permLine(self, g.cap)), true)
				got := opcodes(bindGated(t, c, g))
				if !slices.Contains(got, g.announce) || slices.Contains(got, g.finished) {
					t.Fatalf("bind after the grant got %v", got)
				}
				if n := listedOn(t, s, g); n != 1 {
					t.Fatalf("listed %d after the grant", n)
				}
			})
		})
	}
}

func TestRemoveItemClearsDiscardedSlot(t *testing.T) {
	a, b := new(int), new(int)
	list := []*int{a, b}
	kept := removeItem(list, a)
	if len(kept) != 1 || kept[0] != b || list[1] != nil {
		t.Fatal("removal did not preserve the survivor and clear the discarded slot")
	}
}
