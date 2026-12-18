package permissions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidExe(t *testing.T) {
	for _, path := range []string{"tool", "/a//tool", "/a/../tool", "/a/tool/", "/a/*", " /a/tool", "/a/tool ", "/a/to\x1bol", "/a/to\u0085ol"} {
		if err := ValidExe(path); err == nil {
			t.Errorf("ValidExe(%q) accepted invalid path", path)
		}
	}
	if err := ValidExe("/opt/My App/tool"); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(strings.NewReader("/a/to\u0085ol read\n")); err == nil {
		t.Fatal("parser accepted a Unicode control character in an executable path")
	}
}

func TestExeTrust(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(real, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "tool"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		want   Trust
		detail string
	}{
		{filepath.Join(link, "tool"), TrustReplaceable, real},
		{filepath.Join(link, "missing"), TrustMissing, "missing"},
		{loop, TrustUnverifiable, "unverifiable"},
		{filepath.Join(link, "tool", "child"), TrustUnverifiable, "unverifiable"},
	} {
		if state, msg := ExeTrust(tc.path); state != tc.want || !strings.Contains(msg, tc.detail) {
			t.Errorf("ExeTrust(%q) = %v, %q, want %v with %q", tc.path, state, msg, tc.want, tc.detail)
		}
	}
}
