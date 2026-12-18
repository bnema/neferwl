package wayland

import (
	"context"
	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// permFile writes content as a permissions file and returns its path.
func permFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "permissions")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// permStore is a permissions store over content, owned by the test's uid.
func permStore(t *testing.T, content string) *permissions.Store {
	t.Helper()
	return permissions.NewStoreOwnedBy(permFile(t, content), uint32(os.Getuid()), clock.System{}, logging.For(context.Background(), "permissions"))
}

// selfExe is the real path of the test binary: the executable behind a real
// client connection from this very process.
func selfExe(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	return self
}

// permLine lists exe with caps in the permissions file format.
func permLine(exe string, caps domain.Caps) string {
	return exe + " " + strings.Join(caps.Names(), ",") + "\n"
}

// allowAllForTest is a permissions store granting caps to the test binary,
// so every real client of the test holds them.
func allowAllForTest(t *testing.T, caps domain.Caps) *permissions.Store {
	t.Helper()
	if caps == 0 {
		return permStore(t, "")
	}
	return permStore(t, permLine(selfExe(t), caps))
}

// withCaps is a keyboardServer setup granting caps to the test binary, so
// every real client of the test holds them.
func withCaps(t *testing.T, caps domain.Caps) func(*Server) {
	t.Helper()
	store := allowAllForTest(t, caps)
	return func(s *Server) { s.permissions = store }
}

func swapPolicy(t *testing.T, s *Server, caps domain.Caps) {
	t.Helper()
	setPermissions(t, s, allowAllForTest(t, caps), true)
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
