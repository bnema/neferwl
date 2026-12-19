package core

import (
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

func TestPlanBackend(t *testing.T) {
	drm := BackendPlan{KMS: true, RequireRenderNode: true, FixedHeads: HeadsConnectors, IsolateVirtuals: true, Input: InputLibinputLibseat, SessionDBus: SessionDBusAlways, LogindPowerKeys: true, PersistScales: true, AutoTerminal: true, Control: true, ControlKind: domain.KindDesktop}
	ephemeral := BackendPlan{FixedHeads: HeadsSized, IsolateVirtuals: true, SessionDBus: SessionDBusFlagOnly, AutoTerminal: true, Control: true, ControlKind: domain.KindEphemeral, UngatedWayland: true}
	persistent := BackendPlan{RequireRenderNode: true, FixedHeads: HeadsNone, Input: InputLibinputDirect, SessionDBus: SessionDBusAlways, PersistScales: true, Control: true, ControlKind: domain.KindPersistent}
	for _, b := range []domain.Backend{domain.BackendDRM, domain.BackendHeadless, "server", "bogus"} {
		for _, p := range []domain.Profile{domain.ProfileEphemeral, domain.ProfilePersistent} {
			base := BackendPlan{}
			switch b {
			case domain.BackendDRM:
				base = drm
			case domain.BackendHeadless:
				base = ephemeral
				if p == domain.ProfilePersistent {
					base = persistent
				}
			}
			if got := PlanBackend(b, p, PlanOverrides{}); got != base {
				t.Fatalf("%s/%s: %+v want %+v", b, p, got, base)
			}
			// Exercise every combination of explicit true/false overrides and inputs.
			for bits := 0; bits < 8; bits++ {
				dbus, terminal := bits&1 != 0, bits&2 != 0
				input := InputNone
				if bits&4 != 0 {
					input = InputLibinputDirect
				}
				overrides := PlanOverrides{SessionDBus: &dbus, AutoTerminal: &terminal, Input: &input}
				want := base
				if b == domain.BackendHeadless {
					want.SessionDBus = SessionDBusFlagOnly
					if dbus {
						want.SessionDBus = SessionDBusAlways
					}
					want.AutoTerminal = terminal
					want.Input = input
				}
				if b == domain.BackendDRM && !terminal {
					want.AutoTerminal = false
				}
				if got := PlanBackend(b, p, overrides); got != want {
					t.Fatalf("%s/%s override %d: %+v want %+v", b, p, bits, got, want)
				}
			}
		}
	}
	// Explicit sizes give headless sized heads in every profile; DRM keeps
	// its connectors.
	for _, p := range []domain.Profile{domain.ProfileEphemeral, domain.ProfilePersistent} {
		want := PlanBackend(domain.BackendHeadless, p, PlanOverrides{})
		want.FixedHeads = HeadsSized
		if got := PlanBackend(domain.BackendHeadless, p, PlanOverrides{SizedHeads: true}); got != want {
			t.Fatalf("sized %s: %+v want %+v", p, got, want)
		}
	}
	if got := PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, PlanOverrides{SizedHeads: true}); got != drm {
		t.Fatalf("sized drm: %+v", got)
	}
	if got := PlanBackend(domain.BackendHeadless, domain.Profile(99), PlanOverrides{}); got != (BackendPlan{}) {
		t.Fatal(got)
	}
}

// Only DRM serves a desktop control session; every other plan keeps its kind
// (headless profiles) or has no control at all.
func TestPlanBackendControlKind(t *testing.T) {
	for _, tc := range []struct {
		b       domain.Backend
		p       domain.Profile
		control bool
		kind    domain.SessionKind
	}{
		{domain.BackendDRM, domain.ProfileEphemeral, true, domain.KindDesktop},
		{domain.BackendDRM, domain.ProfilePersistent, true, domain.KindDesktop},
		{domain.BackendHeadless, domain.ProfileEphemeral, true, domain.KindEphemeral},
		{domain.BackendHeadless, domain.ProfilePersistent, true, domain.KindPersistent},
		{"server", domain.ProfileEphemeral, false, domain.KindEphemeral},
		{domain.BackendHeadless, domain.Profile(99), false, domain.KindEphemeral},
	} {
		got := PlanBackend(tc.b, tc.p, PlanOverrides{})
		if got.Control != tc.control || got.ControlKind != tc.kind {
			t.Errorf("%s/%s: control %v kind %v, want %v %v", tc.b, tc.p, got.Control, got.ControlKind, tc.control, tc.kind)
		}
		// No override turns a desktop into a headless session or back.
		dbus, terminal, input := false, false, InputNone
		got = PlanBackend(tc.b, tc.p, PlanOverrides{SessionDBus: &dbus, AutoTerminal: &terminal, Input: &input, SizedHeads: true})
		if got.Control != tc.control || got.ControlKind != tc.kind {
			t.Errorf("%s/%s with overrides: control %v kind %v", tc.b, tc.p, got.Control, got.ControlKind)
		}
	}
}
