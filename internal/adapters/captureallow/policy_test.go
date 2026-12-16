package captureallow

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		mode     Mode
		allowed  []string
		refused  []string
		errLine  int
		wantFail bool
	}{
		{name: "paths comments blanks", in: "# header\n\n/usr/bin/grim\n  /usr/lib/xdg-desktop-portal-gnome  \n\t# indented comment\n/opt/a#b\n",
			mode: ModeList, allowed: []string{"/usr/bin/grim", "/usr/lib/xdg-desktop-portal-gnome", "/opt/a#b"}, refused: []string{"/usr/bin/grim2", "/usr/bin", "grim", ""}},
		{name: "cleaned", in: "/usr//bin/../bin/grim\n", mode: ModeList, allowed: []string{"/usr/bin/grim"}},
		{name: "no trailing newline", in: "/a/b", mode: ModeList, allowed: []string{"/a/b"}},
		{name: "empty file allows nothing", in: "", mode: ModeList, refused: []string{"/usr/bin/grim"}},
		{name: "star disables", in: "# all\n*\n", mode: ModeDisabled, allowed: []string{"/anything"}},
		{name: "star with paths still disables", in: "/usr/bin/grim\n*\n", mode: ModeDisabled, allowed: []string{"/x"}},
		{name: "relative", in: "/ok\ngrim\n", errLine: 2, wantFail: true},
		{name: "dot relative", in: "./grim\n", errLine: 1, wantFail: true},
		{name: "glob is not star", in: "/usr/bin/*\n", mode: ModeList, allowed: []string{"/usr/bin/*"}, refused: []string{"/usr/bin/grim"}},
		{name: "star inside garbage", in: "# c\n\n* \nfoo bar\n", errLine: 4, wantFail: true},
		{name: "directory", in: "/usr/bin/\n", errLine: 1, wantFail: true},
		{name: "nul", in: "/usr/bin/g\x00rim\n", errLine: 1, wantFail: true},
		{name: "windows newline", in: "/a/b\r\n", mode: ModeList, allowed: []string{"/a/b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Parse(strings.NewReader(tc.in))
			if tc.wantFail {
				var pe *ParseError
				if !errors.As(err, &pe) || pe.Line != tc.errLine || p != nil {
					t.Fatalf("Parse = %v, %v; want ParseError on line %d", p, err, tc.errLine)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Mode() != tc.mode {
				t.Fatalf("mode %v, want %v", p.Mode(), tc.mode)
			}
			for _, e := range tc.allowed {
				if !p.Listed(e) && p.Mode() != ModeDisabled {
					t.Errorf("%q not listed", e)
				}
				if p.Mode() == ModeDisabled && !p.Allows(e, 0, 0) {
					t.Errorf("%q refused", e)
				}
			}
			for _, e := range tc.refused {
				if p.Listed(e) || p.Allows(e, 1, 1) {
					t.Errorf("%q allowed", e)
				}
			}
		})
	}
}

func TestParseTooLarge(t *testing.T) {
	_, err := Parse(strings.NewReader(strings.Repeat("# filler line\n", maxSize/10)))
	var pe *ParseError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want ParseError", err)
	}
	_, err = Parse(strings.NewReader("/" + strings.Repeat("a", maxSize+10)))
	if !errors.As(err, &pe) {
		t.Fatalf("long line err = %v, want ParseError", err)
	}
}

func TestBuiltin(t *testing.T) {
	p := Builtin()
	want := []string{"/usr/bin/grim", "/usr/bin/nefercap", "/usr/lib/xdg-desktop-portal-gnome", "/usr/libexec/xdg-desktop-portal-gnome"}
	if p.Mode() != ModeList || p.Len() != len(want) {
		t.Fatalf("mode %v, len %d", p.Mode(), p.Len())
	}
	for _, e := range want {
		if !p.Listed(e) {
			t.Fatalf("%s not listed", e)
		}
	}
	if p.Listed("/usr/bin/other") {
		t.Fatal("unlisted allowed")
	}
}

func TestPolicyModes(t *testing.T) {
	if !Disabled().Allows("/x", 0, 0) || Closed().Allows("/x", 1, 1) || (&Policy{}).Allows("/x", 1, 1) {
		t.Fatal("Disabled allows, Closed and the zero value refuse")
	}
	p, _ := Parse(strings.NewReader("/a\n"))
	if p.Allows("a", 1, 1) {
		t.Fatal("relative exe allowed")
	}
}

// fileID is the device and inode of the file at path.
func fileID(t *testing.T, path string) (dev, ino uint64) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return uint64(st.Dev), st.Ino
}

func TestAllowsChecksFileIdentity(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, f := range []string{a, b} {
		if err := os.WriteFile(f, []byte(f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	aDev, aIno := fileID(t, a)
	bDev, bIno := fileID(t, b)
	p, err := Parse(strings.NewReader(a + "\n" + filepath.Join(dir, "missing") + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		path     string
		dev, ino uint64
		want     bool
	}{
		{"same file", a, aDev, aIno, true},
		{"cleaned path", dir + "//./a", aDev, aIno, true},
		{"listed path, other file", a, bDev, bIno, false},
		{"other device", a, aDev + 1, aIno, false},
		{"zero identity", a, 0, 0, false},
		{"listed file missing", filepath.Join(dir, "missing"), aDev, aIno, false},
		{"not listed", b, bDev, bIno, false},
	} {
		if got := p.Allows(tc.path, tc.dev, tc.ino); got != tc.want {
			t.Errorf("%s: Allows = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Nothing is cached: replacing the file changes the answer at once.
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if p.Allows(a, aDev, aIno) {
		t.Error("removed file still allowed")
	}
	if err := os.Rename(b, a); err != nil {
		t.Fatal(err)
	}
	if !p.Allows(a, bDev, bIno) || p.Allows(a, aDev, aIno) {
		t.Error("replaced file: the new identity must be the one that passes")
	}
}
