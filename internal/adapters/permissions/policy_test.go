package permissions

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/domain"
)

var (
	t0    = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	later = t0.Add(time.Hour)
)

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []Entry
		errLine int
		errMsg  string
	}{
		{name: "comments and blanks", in: "# header\n\n  \t\n\t# indented\n/usr/bin/grim capture\n",
			want: []Entry{{Exe: "/usr/bin/grim", Caps: domain.CapCapture}}},
		{name: "path with spaces", in: "/opt/My App/bin/run  read,act \n",
			want: []Entry{{Exe: "/opt/My App/bin/run", Caps: domain.CapRead | domain.CapAct}}},
		{name: "until last", in: "/opt/My App/x keyboard,pointer until=2026-12-18T13:00:00Z\n",
			want: []Entry{{Exe: "/opt/My App/x", Caps: domain.CapKeyboard | domain.CapPointer, Until: later}}},
		{name: "expired line is valid", in: "/a read until=2020-01-01T00:00:00Z\n",
			want: []Entry{{Exe: "/a", Caps: domain.CapRead, Until: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}},
		{name: "input with admin", in: "/a input,admin\n", want: []Entry{{Exe: "/a", Caps: domain.CapInput | domain.CapAdmin}}},
		{name: "windows newline", in: "/a/b read\r\n", want: []Entry{{Exe: "/a/b", Caps: domain.CapRead}}},
		{name: "empty file", in: "", want: []Entry{}},
		{name: "incomplete timed rule", in: "# policy\n/a admin", errLine: 2, errMsg: "file must end with a newline"},
		{name: "relative", in: "/ok read\ngrim read\n", errLine: 2, errMsg: "absolute"},
		{name: "dot relative", in: "./grim read\n", errLine: 1, errMsg: "absolute"},
		{name: "nul in path", in: "# c\n/usr/g\x00rim read\n", errLine: 2, errMsg: "absolute"},
		{name: "control char in path", in: "/usr/g\x01rim read\n", errLine: 1, errMsg: "absolute"},
		{name: "trailing slash", in: "/usr/bin/ read\n", errLine: 1, errMsg: "absolute"},
		{name: "unclean path", in: "/usr//bin/grim read\n", errLine: 1, errMsg: "clean"},
		{name: "dotdot path", in: "/usr/bin/../bin/grim read\n", errLine: 1, errMsg: "clean"},
		{name: "unknown cap", in: "\n/a fly\n", errLine: 2, errMsg: "unknown cap"},
		{name: "empty cap", in: "/a read,,act\n", errLine: 1, errMsg: "empty cap"},
		{name: "input without admin", in: "/a read\n/b input\n", errLine: 2, errMsg: "input requires admin"},
		{name: "bad until", in: "/a read until=tomorrow\n", errLine: 1, errMsg: "until"},
		{name: "empty until", in: "/a read until=\n", errLine: 1, errMsg: "until"},
		{name: "until without caps", in: "/a until=2026-12-18T13:00:00Z\n", errLine: 1, errMsg: "want"},
		{name: "star path", in: "* read\n", errLine: 1, errMsg: "wildcard"},
		{name: "star in path", in: "/usr/bin/* read\n", errLine: 1, errMsg: "wildcard"},
		{name: "star cap", in: "/a *\n", errLine: 1, errMsg: "wildcard"},
		{name: "star alone", in: "*\n", errLine: 1, errMsg: "want"},
		{name: "path only", in: "/a read\n/usr/bin/grim\n", errLine: 2, errMsg: "want"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Parse(strings.NewReader(tc.in))
			if tc.errLine != 0 {
				var pe *ParseError
				if !errors.As(err, &pe) {
					t.Fatalf("Parse() = %v, %v; want ParseError", p, err)
				}
				if p != nil {
					t.Errorf("policy = %v, want nil", p)
				}
				if pe.Line != tc.errLine {
					t.Errorf("line = %d, want %d (%v)", pe.Line, tc.errLine, err)
				}
				if !strings.Contains(err.Error(), "line ") || !strings.Contains(err.Error(), tc.errMsg) {
					t.Errorf("error %q does not name the line or %q", err, tc.errMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			got := p.Entries()
			if !slices.EqualFunc(got, tc.want, func(a, b Entry) bool {
				return a.Exe == b.Exe && a.Caps == b.Caps && a.Until.Equal(b.Until)
			}) {
				t.Errorf("Entries() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseTooLarge(t *testing.T) {
	big := strings.Repeat("#"+strings.Repeat("x", 99)+"\n", maxSize/100+1)
	if _, err := Parse(strings.NewReader(big)); err == nil {
		t.Fatal("Parse(oversized) succeeded")
	}
}

// identity creates an executable file under dir and returns its path and
// device/inode.
func identity(t *testing.T, dir, name string) (string, uint64, uint64) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return path, uint64(st.Dev), st.Ino //nolint:unconvert // Dev is not uint64 on every arch
}

func TestAllowsAndCaps(t *testing.T) {
	dir := t.TempDir()
	perm, pdev, pino := identity(t, dir, "perm app")
	temp, tdev, tino := identity(t, dir, "temp")
	old, odev, oino := identity(t, dir, "old")
	unlisted, udev, uino := identity(t, dir, "unlisted")
	_, xdev, xino := identity(t, dir, "other")
	gone := filepath.Join(dir, "gone")
	in := perm + " read,act\n" +
		temp + " keyboard until=" + later.Format(time.RFC3339) + "\n" +
		old + " read until=" + t0.Format(time.RFC3339) + "\n" +
		gone + " read\n"
	p, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		exe      string
		dev, ino uint64
		c        domain.Caps
		now      time.Time
		want     bool
		wantCaps domain.Caps
	}{
		{name: "listed permanent", exe: perm, dev: pdev, ino: pino, c: domain.CapRead, now: t0, want: true, wantCaps: domain.CapRead | domain.CapAct},
		{name: "listed all bits", exe: perm, dev: pdev, ino: pino, c: domain.CapRead | domain.CapAct, now: t0, want: true, wantCaps: domain.CapRead | domain.CapAct},
		{name: "cap missing", exe: perm, dev: pdev, ino: pino, c: domain.CapRead | domain.CapAdmin, now: t0, wantCaps: domain.CapRead | domain.CapAct},
		{name: "empty cap set", exe: perm, dev: pdev, ino: pino, c: 0, now: t0, wantCaps: domain.CapRead | domain.CapAct},
		{name: "unclean exe is cleaned", exe: dir + "//perm app", dev: pdev, ino: pino, c: domain.CapRead, now: t0, want: true, wantCaps: domain.CapRead | domain.CapAct},
		{name: "unlisted", exe: unlisted, dev: udev, ino: uino, c: domain.CapRead, now: t0},
		{name: "temporary before expiry", exe: temp, dev: tdev, ino: tino, c: domain.CapKeyboard, now: t0, want: true, wantCaps: domain.CapKeyboard},
		{name: "temporary at expiry", exe: temp, dev: tdev, ino: tino, c: domain.CapKeyboard, now: later},
		{name: "expired", exe: old, dev: odev, ino: oino, c: domain.CapRead, now: t0},
		{name: "expired just before", exe: old, dev: odev, ino: oino, c: domain.CapRead, now: t0.Add(-time.Second), want: true, wantCaps: domain.CapRead},
		{name: "dev ino mismatch", exe: perm, dev: xdev, ino: xino, c: domain.CapRead, now: t0},
		{name: "ino mismatch", exe: perm, dev: pdev, ino: pino + 1, c: domain.CapRead, now: t0},
		{name: "missing file", exe: gone, dev: pdev, ino: pino, c: domain.CapRead, now: t0},
		{name: "zero identity", exe: perm, c: domain.CapRead, now: t0},
		{name: "empty exe", exe: "", dev: pdev, ino: pino, c: domain.CapRead, now: t0},
		{name: "relative exe", exe: "perm app", dev: pdev, ino: pino, c: domain.CapRead, now: t0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.Allows(tc.exe, tc.dev, tc.ino, tc.c, tc.now); got != tc.want {
				t.Errorf("Allows() = %v, want %v", got, tc.want)
			}
			if got := p.Caps(tc.exe, tc.dev, tc.ino, tc.now); got != tc.wantCaps {
				t.Errorf("Caps() = %v, want %v", got.Names(), tc.wantCaps.Names())
			}
		})
	}

	var nilPolicy *Policy
	if nilPolicy.Allows(perm, pdev, pino, domain.CapRead, t0) || nilPolicy.Caps(perm, pdev, pino, t0) != 0 || nilPolicy.Listed(perm) {
		t.Error("nil policy grants")
	}
}

func TestListed(t *testing.T) {
	p, err := Parse(strings.NewReader("/a read\n/b read until=2020-01-01T00:00:00Z\n"))
	if err != nil {
		t.Fatal(err)
	}
	for exe, want := range map[string]bool{"/a": true, "/b": true, "/a/": true, "/c": false, "a": false, "": false} {
		if got := p.Listed(exe); got != want {
			t.Errorf("Listed(%q) = %v, want %v", exe, got, want)
		}
	}
}

func TestNextExpiry(t *testing.T) {
	p, err := Parse(strings.NewReader(
		"/perm read\n" +
			"/past read until=2026-12-18T11:00:00Z\n" +
			"/now read until=2026-12-18T12:00:00Z\n" +
			"/late read until=2026-12-18T15:00:00+01:00\n" +
			"/soon read until=2026-12-18T13:00:00Z\n"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		now  time.Time
		want time.Time
		ok   bool
	}{
		{name: "before all", now: t0.Add(-2 * time.Hour), want: t0.Add(-time.Hour), ok: true},
		{name: "at an expiry is strict", now: t0, want: later, ok: true},
		{name: "between", now: later.Add(time.Minute), want: t0.Add(2 * time.Hour), ok: true},
		{name: "after all", now: t0.Add(2 * time.Hour)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := p.NextExpiry(tc.now)
			if ok != tc.ok || !got.Equal(tc.want) {
				t.Errorf("NextExpiry() = %v, %v; want %v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := (*Policy)(nil).NextExpiry(t0); ok {
		t.Error("nil policy has an expiry")
	}
}

func TestEntriesOrder(t *testing.T) {
	p, err := Parse(strings.NewReader("/z read\n/a b read\n/m act\n/a read\n"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range p.Entries() {
		got = append(got, e.Exe)
	}
	if want := []string{"/a", "/a b", "/m", "/z"}; !slices.Equal(got, want) {
		t.Errorf("Entries() order = %q, want %q", got, want)
	}
}

func TestUnsafeEntries(t *testing.T) {
	dir := t.TempDir()
	target, _, _ := identity(t, dir, "real")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	p, err := Parse(strings.NewReader(target + " read\n" + link + " read\n" + missing + " read\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.UnsafeEntries(), []string{link}; !slices.Equal(got, want) {
		t.Errorf("UnsafeEntries() = %q, want %q", got, want)
	}
}

func TestParsePackagedPermissions(t *testing.T) {
	data, err := os.ReadFile("../../../packaging/permissions")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	// reset restores what the packages install.
	if string(data) != string(defaultPolicy) {
		t.Fatal("internal/adapters/permissions/defaults differs from packaging/permissions: copy it over")
	}
	rs, err := DefaultRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range rs.Lines {
		if _, err := os.Lstat(l.Exe); l.IsRule() && strings.HasPrefix(l.Exe, "/usr/libexec/") && err != nil {
			t.Errorf("missing %s kept", l.Exe)
		}
	}
}

func TestCapsUntilSeveralLines(t *testing.T) {
	exe, dev, ino := identity(t, t.TempDir(), "tool")
	soon := t0.Add(time.Hour)
	inputEnd := t0.Add(2 * time.Hour)
	p, err := Parse(strings.NewReader(exe + " read\n" + exe + " input until=" + inputEnd.Format(time.RFC3339Nano) + "\n" + exe + " admin until=" + soon.Format(time.RFC3339Nano) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if entries := p.Entries(); len(entries) != 3 || entries[1].Caps != domain.CapInput || entries[2].Caps != domain.CapAdmin {
		t.Fatalf("entries: %+v", entries)
	}
	want := domain.CapRead | domain.CapInput | domain.CapAdmin
	if caps, until := p.CapsUntil(exe, dev, ino, t0); caps != want || !until.Equal(soon) || !p.Allows(exe, dev, ino, want, t0) {
		t.Fatalf("active union: %v until %v", caps, until)
	}
	if caps, until := p.CapsUntil(exe, dev, ino+1, t0); caps != 0 || !until.IsZero() {
		t.Fatalf("mismatched identity: %v until %v", caps, until)
	}
	if caps, until := p.CapsUntil(exe, dev, ino, soon); caps != domain.CapRead || !until.IsZero() {
		t.Fatalf("after admin expires: %v until %v", caps, until)
	}
	if next, ok := p.NextExpiry(soon); !ok || !next.Equal(inputEnd) {
		t.Fatalf("NextExpiry: %v, %v", next, ok)
	}
}

func TestMatchExpiredGrant(t *testing.T) {
	exe, dev, ino := identity(t, t.TempDir(), "tool")
	p, err := Parse(strings.NewReader(exe + " read until=" + t0.Format(time.RFC3339Nano) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if caps, until, matched := p.Match(exe, dev, ino, t0); caps != 0 || !until.IsZero() || !matched {
		t.Fatalf("expired grant: caps = %v, until = %v, matched = %v", caps, until, matched)
	}
	if caps, until, matched := p.Match(exe, dev, ino+1, t0); caps != 0 || !until.IsZero() || matched {
		t.Fatalf("wrong inode: caps = %v, until = %v, matched = %v", caps, until, matched)
	}
}

func TestAllowAll(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(exe, &st); err != nil {
		t.Fatal(err)
	}
	p, err := Parse(strings.NewReader("# x\nallow-all\n/usr/bin/grim capture\n"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if !p.AllowAll() || !p.Listed(exe) || p.Caps(exe, uint64(st.Dev), st.Ino, now) != domain.CapsEvery { //nolint:unconvert // Dev is not uint64 on every arch
		t.Fatalf("allow-all does not grant every cap")
	}
	if p.Caps(exe, 0, 0, now) != 0 {
		t.Fatal("allow-all granted a peer without identity")
	}
	if off, _ := Parse(strings.NewReader("/usr/bin/grim capture\n")); off.AllowAll() || p.equal(off) {
		t.Fatal("allow-all not part of the policy identity")
	}
	rs, err := ParseRules(strings.NewReader("# x\n/usr/bin/grim capture\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !rs.SetAllowAll(true) || rs.SetAllowAll(true) || string(rs.Bytes()) != "# x\n/usr/bin/grim capture\nallow-all\n" {
		t.Fatalf("SetAllowAll(true): %q", rs.Bytes())
	}
	if !rs.SetAllowAll(false) || rs.SetAllowAll(false) || string(rs.Bytes()) != "# x\n/usr/bin/grim capture\n" {
		t.Fatalf("SetAllowAll(false): %q", rs.Bytes())
	}
}
