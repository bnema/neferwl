package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

// selfExe is the real path of the test binary: the executable behind every
// Wayland or D-Bus client the test runs in process.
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

// permissionLine grants caps to exe in the permissions file format.
func permissionLine(exe string, caps domain.Caps) string {
	return exe + " " + strings.Join(caps.Names(), ",") + "\n"
}

// writePermissions writes content as a permissions file owned by the test's
// uid (Options.permissionsOwner) and returns its path.
func writePermissions(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "permissions")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
