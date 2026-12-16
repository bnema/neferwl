package controlallow

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

func TestParseValid(t *testing.T) {
	p, err := Parse(strings.NewReader(`# grants
/usr/bin/neferwl read

/usr/bin/tool   read,act,input,admin
	/opt/my app/bin	admin
/usr/bin/cap capture,read
#/usr/bin/commented read
`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Len() != 4 {
		t.Fatalf("len = %d", p.Len())
	}
	for exe, want := range map[string]domain.Caps{
		"/usr/bin/neferwl":   domain.CapRead,
		"/usr/bin/tool":      domain.CapRead | domain.CapAct | domain.CapInput | domain.CapAdmin,
		"/opt/my app/bin":    domain.CapAdmin,
		"/usr/bin/cap":       domain.CapCapture | domain.CapRead,
		"/usr/bin//neferwl":  domain.CapRead,
		"/usr/bin/other":     0,
		"usr/bin/neferwl":    0,
		"":                   0,
		"/usr/bin/commented": 0,
	} {
		if got := p.Caps(exe); got != want {
			t.Errorf("Caps(%q) = %v, want %v", exe, got, want)
		}
	}
}

func TestParseEmptyGrantsNothing(t *testing.T) {
	p, err := Parse(strings.NewReader("# nothing\n\n"))
	if err != nil || p.Len() != 0 || p.Caps("/usr/bin/x") != 0 {
		t.Fatalf("p=%v err=%v", p, err)
	}
	if Closed().Caps("/usr/bin/x") != 0 || (&Policy{}).Caps("/usr/bin/x") != 0 {
		t.Fatal("closed policy grants")
	}
}

func TestParseInvalid(t *testing.T) {
	for name, in := range map[string]string{
		"unknown cap":       "/usr/bin/a read\n/usr/bin/b read,root\n",
		"empty cap":         "/usr/bin/a read,\n",
		"upper case cap":    "/usr/bin/a READ\n",
		"duplicate exe":     "/usr/bin/a read\n/usr/bin/a act\n",
		"duplicate cleaned": "/usr/bin/a read\n/usr/bin//a act\n",
		"relative path":     "usr/bin/a read\n",
		"dot path":          "./a read\n",
		"directory":         "/usr/bin/ read\n",
		"star wildcard":     "* read\n",
		"star alone":        "*\n",
		"star all caps":     "* read,act,input,capture,admin\n",
		"capture-allow":     "/usr/bin/grim\n",
		"bare path":         "/usr/bin/a read\n/usr/bin/grim\n",
		"nul in path":       "/usr/bin/a\x00b read\n",
		"input alone":       "/usr/bin/a input\n",
		"read and input":    "/usr/bin/a read,input\n",
		"input beside ok":   "/usr/bin/a admin\n/usr/bin/b act,input\n",
	} {
		p, err := Parse(strings.NewReader(in))
		var pe *ParseError
		if p != nil || !errors.As(err, &pe) {
			t.Errorf("%s: p=%v err=%v", name, p, err)
		}
	}
}

func TestParseErrorNamesLine(t *testing.T) {
	_, err := Parse(strings.NewReader("# c\n/usr/bin/a read\n/usr/bin/b nope\n"))
	var pe *ParseError
	if !errors.As(err, &pe) || pe.Line != 3 {
		t.Fatalf("err = %v", err)
	}
}

func TestParseTooLarge(t *testing.T) {
	in := strings.Repeat("# padding padding padding padding\n", maxSize/30)
	if p, err := Parse(strings.NewReader(in)); p != nil || err == nil {
		t.Fatalf("p=%v err=%v", p, err)
	}
	long := "/usr/bin/" + strings.Repeat("a", maxSize) + " read\n"
	if p, err := Parse(strings.NewReader(long)); p != nil || err == nil {
		t.Fatalf("long line: p=%v err=%v", p, err)
	}
}

// Injected input is admin-level: input without admin is refused, naming why.
func TestParseInputRequiresAdmin(t *testing.T) {
	p, err := Parse(strings.NewReader("/usr/bin/a input,admin\n/usr/bin/b admin,input,read\n"))
	if err != nil || p.Caps("/usr/bin/a") != domain.CapInput|domain.CapAdmin {
		t.Fatalf("input,admin: p=%v err=%v", p, err)
	}
	for _, in := range []string{"/usr/bin/a input\n", "/usr/bin/a read,input\n"} {
		p, err := Parse(strings.NewReader(in))
		var pe *ParseError
		if p != nil || !errors.As(err, &pe) || pe.Line != 1 || pe.Msg != "input requires admin" {
			t.Errorf("%q: p=%v err=%v", in, p, err)
		}
	}
	// The store treats it as any invalid file: nothing is granted, one error.
	path := filepath.Join(t.TempDir(), "control-allow")
	mustWrite(t, path, "/usr/bin/a admin\n/usr/bin/b read,input\n", 0o644)
	var out logBuf
	s := newTestStore(path, testLog(&out))
	if s.Caps(peer("/usr/bin/a")) != 0 || s.Policy().Len() != 0 {
		t.Fatal("invalid file grants")
	}
	if log := out.String(); strings.Count(log, `"level":"error"`) != 1 || !strings.Contains(log, "input requires admin") || !strings.Contains(log, `"line":2`) {
		t.Fatalf("log = %s", log)
	}
}

// A symlinked or missing entry is warned about, once per path; the file stays
// valid and its other entries still grant.
func TestStoreWarnsOnSymlinkAndMissingEntries(t *testing.T) {
	dir := t.TempDir()
	real := realExe(t, dir, "real")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	path := filepath.Join(dir, "control-allow")
	mustWrite(t, path, real+" admin\n"+link+" read\n"+missing+" read\n", 0o644)
	var out logBuf
	s := newTestStore(path, testLog(&out))
	if got := s.Policy().UnsafeEntries(); !slices.Equal(got, []string{link, missing}) {
		t.Fatalf("UnsafeEntries = %v", got)
	}
	if s.Policy().Len() != 3 || s.Caps(peer(real)) != domain.CapAdmin {
		t.Fatal("warnings invalidated the file")
	}
	s.reload(false, false) // the same entries again: no second warning
	log := out.String()
	for _, p := range []string{link, missing} {
		if n := strings.Count(log, `"level":"warn"`); n != 2 || strings.Count(log, `"path":"`+p+`"`) != 1 {
			t.Fatalf("path %s: %d warnings: %s", p, n, log)
		}
	}
	if strings.Count(log, "entries must be real paths") != 2 || strings.Contains(log, `"path":"`+real+`"`) {
		t.Fatalf("log = %s", log)
	}
}
