package wayland

import (
	"context"
	"testing"

	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/sessionsecurity"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// privilegedInterfaces are the globals a sandboxed client must not see.
var privilegedInterfaces = []string{
	"zwlr_layer_shell_v1",
	"ext_session_lock_manager_v1",
	"wp_drm_lease_device_v1",
	"zwp_keyboard_shortcuts_inhibit_manager_v1",
	"wp_security_context_manager_v1",
	"zwp_virtual_keyboard_manager_v1",
	"zwlr_virtual_pointer_manager_v1",
	"zwp_input_method_manager_v2",
	"ext_data_control_manager_v1",
	"zwlr_foreign_toplevel_manager_v1",
	"ext_foreign_toplevel_list_v1",
	"ext_workspace_manager_v1",
	"zwlr_output_manager_v1",
	"zwlr_output_power_manager_v1",
	"zwlr_screencopy_manager_v1",
	"ext_image_copy_capture_manager_v1",
	"ext_output_image_capture_source_manager_v1",
	"ext_foreign_toplevel_image_capture_source_manager_v1",
	"neferwl_image_capture_source_manager_v1",
	"neferwl_capture_exclusion_manager_v1",
}

// sandboxServer runs a server advertising every privileged global, session
// lock and a drm lease device included.
func sandboxServer(t *testing.T) (*admissionHarness, chan ports.LeaseMessage) {
	t.Helper()
	h := &admissionHarness{dir: t.TempDir()}
	leases := make(chan ports.LeaseMessage, 4)
	channels := Channels{
		SecurityChanges: make(chan domain.SecurityState, 16),
		SecurityEvents:  make(chan ports.SecurityBackendEvent, 16),
		LeaseRequests:   make(chan ports.LeaseMessage, 16),
		LeaseEvents:     leases,
	}
	s, err := New(Options{RuntimeDir: h.dir, Outputs: testOutputs, Security: &sessionsecurity.Gate{}}, channels, logging.For(context.Background(), "wayland"))
	if err != nil {
		t.Fatal(err)
	}
	h.s = s
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	run := guardedServerRun(t, s, ctx)
	go func() { done <- run() }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return h, leases
}

// A sandboxed client's registry lacks every privileged global; an unsandboxed
// client sees them all.
func TestSandboxHidesPrivilegedGlobals(t *testing.T) {
	h, leases := sandboxServer(t)
	plain := protocolClient(t, h.s, h.dir)
	leases <- ports.LeaseConnectors{Card: "/dev/dri/card-test", Device: leaseFD(t), Connectors: []domain.LeaseConnector{{Card: "/dev/dri/card-test", Name: "DP-1", ConnectorID: 42}}}
	dispatchUntil(t, plain, func() bool { _, ok := plain.Registry().FindGlobal("wp_drm_lease_device_v1"); return ok })
	for _, iface := range privilegedInterfaces {
		if _, ok := plain.Registry().FindGlobal(iface); !ok {
			t.Errorf("unsandboxed client lacks %s", iface)
		}
	}

	l := newSandboxListener(t)
	cc := newContextClient(t, h)
	cc.commit(t, l, "org.flatpak", "org.example.App")
	sandboxed := l.connect(t)
	for _, iface := range privilegedInterfaces {
		if _, ok := sandboxed.Registry().FindGlobal(iface); ok {
			t.Errorf("sandboxed client sees %s", iface)
		}
	}
	// Ordinary globals stay visible.
	for _, iface := range []string{"wl_compositor", "xdg_wm_base", "wl_seat", "wl_output", "wl_data_device_manager"} {
		if _, ok := sandboxed.Registry().FindGlobal(iface); !ok {
			t.Errorf("sandboxed client lacks %s", iface)
		}
	}
}

// Every hidden interface is in the privileged list the test checks.
func TestSandboxHiddenMatchesPrivileged(t *testing.T) {
	if len(sandboxHidden) != len(privilegedInterfaces) {
		t.Fatalf("sandboxHidden has %d interfaces, want %d", len(sandboxHidden), len(privilegedInterfaces))
	}
	for _, iface := range privilegedInterfaces {
		if _, ok := sandboxHidden[iface]; !ok {
			t.Errorf("sandboxHidden lacks %s", iface)
		}
	}
}
