package controlallow

import (
	"errors"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

func TestParseValid(t *testing.T) {
	p, err := Parse(strings.NewReader(`# grants
/usr/bin/neferwl read

/usr/bin/tool   read,act,input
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
		"/usr/bin/tool":      domain.CapRead | domain.CapAct | domain.CapInput,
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
