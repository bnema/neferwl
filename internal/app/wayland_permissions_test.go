package app

import (
	"testing"

	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
)

func TestWaylandAllowAll(t *testing.T) {
	for _, tc := range []struct {
		name            string
		backend         domain.Backend
		profile         domain.Profile
		permissionsPath string
		want            bool
	}{
		{"ephemeral", domain.BackendHeadless, domain.ProfileEphemeral, "", true},
		{"ephemeral with permissions file", domain.BackendHeadless, domain.ProfileEphemeral, "/test/permissions", false},
		{"persistent", domain.BackendHeadless, domain.ProfilePersistent, "", false},
		{"DRM", domain.BackendDRM, domain.ProfileEphemeral, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := core.PlanBackend(tc.backend, tc.profile, core.PlanOverrides{})
			if got := waylandAllowAll(plan, tc.permissionsPath); got != tc.want {
				t.Errorf("AllowAll = %v, want %v", got, tc.want)
			}
		})
	}
}
