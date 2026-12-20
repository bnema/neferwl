package permissions

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"golang.org/x/sys/unix"
)

func mustRules(t *testing.T, s string) *Rules {
	t.Helper()
	rs, err := ParseRules(strings.NewReader(s))
	if err != nil {
		t.Fatalf("ParseRules: %v", err)
	}
	return rs
}

func TestRulesAdd(t *testing.T) {
	soon := t0.Add(30 * time.Minute).Format(time.RFC3339)
	tests := []struct {
		name string
		in   string
		exe  string
		caps domain.Caps
		dur  time.Duration
		want string
	}{
		{name: "new permanent", in: "", exe: "/usr/bin/grim", caps: domain.CapCapture,
			want: "/usr/bin/grim capture\n"},
		{name: "new timed", in: "", exe: "/opt/My App/x", caps: domain.CapRead, dur: time.Hour,
			want: "/opt/My App/x read until=2026-12-18T13:00:00Z\n"},
		{name: "union keeps order", in: "# h\n/a read\n/b act\n", exe: "/a", caps: domain.CapAct | domain.CapRead,
			want: "# h\n/a read,act\n/b act\n"},
		{name: "timed addition to permanent", in: "/a read\n", exe: "/a", caps: domain.CapAct, dur: time.Hour,
			want: "/a read\n/a act until=2026-12-18T13:00:00Z\n"},
		{name: "dur on timed", in: "/a read until=" + soon + "\n", exe: "/a", caps: domain.CapAct, dur: time.Hour,
			want: "/a read until=" + soon + "\n/a act until=2026-12-18T13:00:00Z\n"},
		{name: "dur never shortens timed", in: "/a read until=2026-12-19T12:00:00Z\n", exe: "/a", caps: domain.CapAct, dur: time.Hour,
			want: "/a read until=2026-12-19T12:00:00Z\n/a act until=2026-12-18T13:00:00Z\n"},
		{name: "prunes expired before timed add", in: "/a input,admin until=2026-12-18T11:00:00Z\n", exe: "/a", caps: domain.CapRead, dur: time.Hour,
			want: "/a read until=2026-12-18T13:00:00Z\n"},
		{name: "permanent addition leaves timed intact", in: "/a act until=" + soon + "\n", exe: "/a", caps: domain.CapRead,
			want: "/a act until=" + soon + "\n/a read\n"},
		{name: "appended at end", in: "/a read\n# tail\n", exe: "/b", caps: domain.CapRead,
			want: "/a read\n# tail\n/b read\n"},
		{name: "input with admin", in: "/a admin\n", exe: "/a", caps: domain.CapInput,
			want: "/a input,admin\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rs := mustRules(t, tc.in)
			if err := addOne(rs, tc.exe, tc.caps, tc.dur, t0); err != nil {
				t.Fatalf("Add: %v", err)
			}
			if got := string(rs.Bytes()); got != tc.want {
				t.Fatalf("Bytes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRulesAddRejects(t *testing.T) {
	tests := []struct {
		name string
		exe  string
		caps domain.Caps
		dur  time.Duration
	}{
		{"relative", "grim", domain.CapRead, 0},
		{"empty", "", domain.CapRead, 0},
		{"unclean", "/usr//bin/grim", domain.CapRead, 0},
		{"dot", "/usr/./grim", domain.CapRead, 0},
		{"trailing slash", "/usr/bin/", domain.CapRead, 0},
		{"newline", "/usr/bin/a\nb", domain.CapRead, 0},
		{"control", "/usr/bin/a\x7f", domain.CapRead, 0},
		{"trailing space", "/usr/bin/a ", domain.CapRead, 0},
		{"wildcard", "/usr/bin/*", domain.CapRead, 0},
		{"no caps", "/a", 0, 0},
		{"unknown bits", "/a", domain.CapsEvery + 1<<14, 0},
		{"input without admin", "/a", domain.CapInput, 0},
		{"negative dur", "/a", domain.CapRead, -time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rs := mustRules(t, "/b read\n")
			if err := addOne(rs, tc.exe, tc.caps, tc.dur, t0); err == nil {
				t.Fatalf("Add(%q, %v) succeeded", tc.exe, tc.caps)
			}
			if got := string(rs.Bytes()); got != "/b read\n" {
				t.Fatalf("rules changed on error: %q", got)
			}
		})
	}
}

func TestRulesRemove(t *testing.T) {
	const in = "# c\n/a read,act\n/b input,capture,admin\n"
	tests := []struct {
		name    string
		exe     string
		caps    domain.Caps
		changed bool
		wantErr string
		want    string
	}{
		{name: "some caps", exe: "/a", caps: domain.CapAct, changed: true,
			want: "# c\n/a read\n/b input,capture,admin\n"},
		{name: "whole line", exe: "/a", caps: 0, changed: true,
			want: "# c\n/b input,capture,admin\n"},
		{name: "last caps drop line", exe: "/a", caps: domain.CapRead | domain.CapAct, changed: true,
			want: "# c\n/b input,capture,admin\n"},
		{name: "absent cap", exe: "/a", caps: domain.CapCapture, want: in},
		{name: "absent exe", exe: "/z", caps: 0, want: in},
		{name: "input and admin", exe: "/b", caps: domain.CapInput | domain.CapAdmin, changed: true,
			want: "# c\n/a read,act\n/b capture\n"},
		{name: "input alone", exe: "/b", caps: domain.CapInput, changed: true,
			want: "# c\n/a read,act\n/b capture,admin\n"},
		{name: "admin leaving input", exe: "/b", caps: domain.CapAdmin, wantErr: "remove input too", want: in},
		{name: "bad exe", exe: "b", caps: 0, wantErr: "absolute", want: in},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rs := mustRules(t, in)
			changed, err := rs.RemoveAt(tc.exe, tc.caps, time.Now())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Remove err = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Remove: %v", err)
			}
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			if got := string(rs.Bytes()); got != tc.want {
				t.Fatalf("Bytes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRulesPruneExpired(t *testing.T) {
	rs := mustRules(t, "# keep\n/old read until=2026-12-18T11:00:00Z\n/edge read until=2026-12-18T12:00:00Z\n"+
		"/new read until=2026-12-18T13:00:00Z\n\n/perm act\n")
	if n := rs.PruneExpired(t0); n != 2 {
		t.Fatalf("pruned %d, want 2", n)
	}
	want := "# keep\n/new read until=2026-12-18T13:00:00Z\n\n/perm act\n"
	if got := string(rs.Bytes()); got != want {
		t.Fatalf("Bytes = %q, want %q", got, want)
	}
}

func TestParseRulesMatchesParse(t *testing.T) {
	for _, in := range []string{
		"grim read\n", "/a\n", "/a input\n", "/a read until=never\n",
		"/a read", "/a/ read\n", "/a/* read\n", "/a bogus\n", strings.Repeat("#", maxSize+1),
	} {
		_, perr := Parse(strings.NewReader(in))
		_, rerr := ParseRules(strings.NewReader(in))
		if perr == nil || rerr == nil || perr.Error() != rerr.Error() {
			t.Fatalf("%.40q: Parse err %v, ParseRules err %v", in, perr, rerr)
		}
	}
}

func TestRulesRoundTrip(t *testing.T) {
	in := "# header\n\n  \t# indented\n/opt/My App/bin/run   act,read\n/b  admin,input until=2026-12-18T14:00:00+01:00\n/c capture\n"
	rs := mustRules(t, in)
	out := rs.Bytes()
	want, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("Parse(Bytes): %v\n%s", err, out)
	}
	we, ge := want.Entries(), got.Entries()
	if len(we) != len(ge) {
		t.Fatalf("entries %v, want %v", ge, we)
	}
	for i := range we {
		if we[i].Exe != ge[i].Exe || we[i].Caps != ge[i].Caps || !we[i].Until.Equal(ge[i].Until) {
			t.Fatalf("entry %d = %+v, want %+v", i, ge[i], we[i])
		}
	}
	if !strings.HasPrefix(string(out), "# header\n\n  \t# indented\n/opt/My App/bin/run read,act\n") {
		t.Fatalf("comments or canonical form lost:\n%s", out)
	}
	again := mustRules(t, string(out)).Bytes()
	if !bytes.Equal(again, out) {
		t.Fatalf("not stable:\n%s\n%s", out, again)
	}
}

func TestEditCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	err := Edit(path, uid, editTestClock(t), nil, func(rs *Rules, now time.Time) error {
		return addOne(rs, "/usr/bin/grim", domain.CapCapture, time.Hour, now)
	})
	if err != nil {
		t.Fatalf("Edit: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "/usr/bin/grim capture until=2026-12-18T13:00:00Z\n"; string(data) != want {
		t.Fatalf("file = %q, want %q", data, want)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0o644 {
		t.Fatalf("mode = %v, want 0644", fi.Mode())
	}
	// The written file is accepted by the loader.
	p, err := Load(path, uid)
	if err != nil || !p.Listed("/usr/bin/grim") {
		t.Fatalf("load = %v, %v", p, err)
	}
	assertOnlyFile(t, filepath.Dir(path))
}

func TestEditUpdatesAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	in := "# keep me\n/old read until=2026-12-18T11:00:00Z\n/a read\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Edit(path, uid, editTestClock(t), nil, func(rs *Rules, now time.Time) error {
		return addOne(rs, "/a", domain.CapAct, 0, now)
	})
	if err != nil {
		t.Fatalf("Edit: %v", err)
	}
	data, _ := os.ReadFile(path)
	if want := "# keep me\n/a read,act\n"; string(data) != want {
		t.Fatalf("file = %q, want %q", data, want)
	}
	fi, _ := os.Stat(path)
	if fi.Mode() != 0o644 {
		t.Fatalf("mode = %v, want 0644", fi.Mode())
	}
	assertOnlyFile(t, filepath.Dir(path))
}

func TestEditFnErrorLeavesOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	in := "/a read\n/old read until=2020-01-01T00:00:00Z\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := Edit(path, uid, editTestClock(t), nil, func(rs *Rules, now time.Time) error {
		_ = addOne(rs, "/b", domain.CapRead, 0, now)
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Edit err = %v, want boom", err)
	}
	assertUnchanged(t, path, in, 0o600)
}

func TestEditInvalidFileNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	in := "/a read\ngrim read\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	err := Edit(path, uid, editTestClock(t), nil, func(*Rules, time.Time) error { called = true; return nil })
	var pe *ParseError
	if !errors.As(err, &pe) || pe.Line != 2 {
		t.Fatalf("Edit err = %v, want ParseError line 2", err)
	}
	if called {
		t.Fatal("fn called on an invalid file")
	}
	assertUnchanged(t, path, in, 0o600)
}

func TestEditRefusesSymlinks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	in := "/a read\n"
	if err := os.WriteFile(real, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "permissions")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	add := func(rs *Rules, now time.Time) error { return addOne(rs, "/b", domain.CapRead, 0, now) }
	if err := Edit(link, uid, editTestClock(t), nil, add); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Edit through file symlink err = %v", err)
	}
	assertUnchanged(t, real, in, 0o600)

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(dir, "linkdir")
	if err := os.Symlink(sub, dirLink); err != nil {
		t.Fatal(err)
	}
	if err := Edit(filepath.Join(dirLink, "permissions"), uid, editTestClock(t), nil, add); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Edit through dir symlink err = %v", err)
	}
	if entries, _ := os.ReadDir(sub); len(entries) != 0 {
		t.Fatalf("files written through dir symlink: %v", entries)
	}
}

func assertUnchanged(t *testing.T, path, want string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("file = %q, want original %q", data, want)
	}
	fi, _ := os.Stat(path)
	if fi.Mode() != mode {
		t.Fatalf("mode = %v, want %v", fi.Mode(), mode)
	}
	assertOnlyFile(t, filepath.Dir(path))
}

// assertOnlyFile checks that no temporary file is left in dir.
func assertOnlyFile(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary file left: %s", e.Name())
		}
	}
}

func TestEditRejectsUntrustedPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	const original = "/a admin\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o662); err != nil {
		t.Fatal(err)
	}
	err := Edit(path, uid, editTestClock(t), nil, func(*Rules, time.Time) error { t.Error("mutator called for an untrusted file"); return nil })
	if err == nil || !strings.Contains(err.Error(), "writable by group or others") || !strings.Contains(err.Error(), "fix its ownership/mode or move the file away") {
		t.Fatalf("Edit: %v", err)
	}
	assertUnchanged(t, path, original, 0o662)
}

func TestEditRejectsUntrustedAncestorBeforeCreatingDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "missing")
	err := Edit(filepath.Join(child, "permissions"), uid, editTestClock(t), nil, func(*Rules, time.Time) error { t.Error("mutator called"); return nil })
	if err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Fatalf("Edit: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("untrusted ancestor modified: %v, %v", entries, err)
	}
}

func TestEditPinsDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "policy")
	moved := filepath.Join(parent, "moved")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const filename = "permissions"
	if err := Edit(filepath.Join(dir, filename), uid, editTestClock(t), nil, func(rs *Rules, now time.Time) error {
		if err := os.Rename(dir, moved); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
		return addOne(rs, "/a", domain.CapRead, 0, now)
	}); err != nil {
		t.Fatal(err)
	}
	assertUnchanged(t, filepath.Join(moved, filename), "/a read\n", 0o644)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("replacement directory modified: %v, %v", entries, err)
	}
}

func TestEditStableLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions")
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 2)
		for _, exe := range []string{"/a", "/b"} {
			go func() {
				done <- Edit(path, uid, editTestClock(t), nil, func(rs *Rules, now time.Time) error {
					fd, err := unix.Open(filepath.Join(dir, lockName), unix.O_RDONLY|unix.O_CLOEXEC, 0)
					if err != nil {
						return err
					}
					defer func() { _ = unix.Close(fd) }()
					if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
						t.Errorf("stable lock not held by editor: %v", err)
					}
					return addOne(rs, exe, domain.CapRead, 0, now)
				})
			}()
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	})
	p, err := Load(path, uid)
	if err != nil || !p.Listed("/a") || !p.Listed("/b") {
		t.Fatalf("lost update: %v, %v", p, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, lockName)); err != nil || fi.Mode() != 0o600 {
		t.Fatalf("lock stat: %v, %v", fi, err)
	}
}

func TestWriteAtomicCommittedNotDurable(t *testing.T) {
	dir := t.TempDir()
	// O_PATH permits openat and renameat but cannot itself be fsynced.
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	const content = "/a read\n"
	err = writeAtomic(fd, "permissions", uid, []byte(content), nil)
	var committed *ErrCommittedNotDurable
	if !errors.As(err, &committed) || !errors.Is(err, unix.EBADF) {
		t.Fatalf("writeAtomic: %v", err)
	}
	assertUnchanged(t, filepath.Join(dir, "permissions"), content, 0o644)
}

func TestPolicyRawByteLimit(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		oversized  bool
	}{
		{"exact with newline", strings.Repeat("#", maxSize-1) + "\n", false},
		{"over without newline", strings.Repeat("#", maxSize+1), true},
		{"exact CRLF", strings.Repeat("#\r\n", maxSize/3-1) + "# #\n", false},
		{"oversized CRLF", strings.Repeat("#\r\n", maxSize/3+1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, perr := Parse(strings.NewReader(tc.data))
			rs, rerr := ParseRules(strings.NewReader(tc.data))
			if !tc.oversized {
				if perr != nil || rerr != nil {
					t.Fatalf("exact-limit policy rejected: Parse %v, ParseRules %v", perr, rerr)
				}
				return
			}
			var pe, re *ParseError
			if p != nil || rs != nil || !errors.As(perr, &pe) || !errors.As(rerr, &re) || pe.Msg != "file too large" || *pe != *re {
				t.Fatalf("expected matching size errors: Parse %v, ParseRules %v", perr, rerr)
			}
		})
	}
}

func TestRejectExplicitZeroUntil(t *testing.T) {
	for _, stamp := range []string{"0001-01-01T00:00:00Z", "0001-01-01T01:00:00+01:00", "0000-12-31T23:00:00-01:00"} {
		data := "/a admin until=" + stamp + "\n"
		p, err := Parse(strings.NewReader(data))
		if p != nil || err == nil || !strings.Contains(err.Error(), "zero instant") {
			t.Errorf("Parse(%q) = %v, %v", stamp, p, err)
		}
		if rs, err := ParseRules(strings.NewReader(data)); rs != nil || err == nil {
			t.Errorf("ParseRules(%q) = %v, %v", stamp, rs, err)
		}
	}
}

func TestEditRejectsInvalidOutput(t *testing.T) {
	for _, tc := range []struct {
		name, original, wantErr string
		line                    Line
	}{
		{"over limit", strings.Repeat("#", maxSize-1) + "\n", "file too large", Line{Exe: "/b", Caps: domain.CapRead}},
		{"invalid syntax", "/a read\n", "clean absolute", Line{Exe: "relative", Caps: domain.CapRead}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "permissions")
			if err := os.WriteFile(path, []byte(tc.original), 0o600); err != nil {
				t.Fatal(err)
			}
			err := Edit(path, uid, editTestClock(t), nil, func(rs *Rules, _ time.Time) error { rs.Lines = append(rs.Lines, tc.line); return nil })
			var pe *ParseError
			if !errors.As(err, &pe) || !strings.Contains(pe.Msg, tc.wantErr) {
				t.Fatalf("Edit: %v", err)
			}
			assertUnchanged(t, path, tc.original, 0o600)
		})
	}
}

func TestRulesSubsecondExpiry(t *testing.T) {
	const original = "/a read until=2026-12-18T13:00:00.123456789Z\n"
	rs := mustRules(t, original)
	now := t0.Add(123 * time.Millisecond)
	if err := addOne(rs, "/b", domain.CapAct, time.Nanosecond, now); err != nil {
		t.Fatal(err)
	}
	data := rs.Bytes()
	if got := string(data); got != original+"/b act until=2026-12-18T12:00:00.123000001Z\n" {
		t.Fatalf("Bytes = %q", got)
	}
	p, err := Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if until, ok := p.NextExpiry(now); !ok || !until.Equal(now.Add(time.Nanosecond)) {
		t.Fatalf("NextExpiry = %v, %v", until, ok)
	}
	if err := addOne(rs, "/c", domain.CapAct, time.Nanosecond, time.Time{}.Add(-time.Nanosecond)); err == nil {
		t.Fatal("timed add accepted a zero expiry")
	}
	if !bytes.Equal(rs.Bytes(), data) {
		t.Fatal("failed add changed rules")
	}
}

func TestRulesInputAcrossLines(t *testing.T) {
	rs := mustRules(t, "/a admin until=2026-12-18T13:00:00Z\n/a read,act\n")
	if err := addOne(rs, "/a", domain.CapInput|domain.CapRead, time.Hour, t0); err != nil {
		t.Fatal(err)
	}
	before := string(rs.Bytes())
	if changed, err := rs.RemoveAt("/a", domain.CapAdmin, t0); changed || err == nil || string(rs.Bytes()) != before {
		t.Fatalf("removed required admin: %v, %v", changed, err)
	}
	if changed, err := rs.RemoveAt("/a", domain.CapRead, t0); !changed || err != nil {
		t.Fatalf("remove across lines: %v, %v", changed, err)
	}
	if changed, err := rs.RemoveAt("/a", domain.CapAdmin|domain.CapInput, t0); !changed || err != nil {
		t.Fatalf("remove input and admin: %v, %v", changed, err)
	}
	if got := string(rs.Bytes()); got != "/a act\n" {
		t.Fatalf("rules after remove: %q", got)
	}
	expired := mustRules(t, "/a admin until=2026-12-18T12:00:00Z\n")
	if err := addOne(expired, "/a", domain.CapInput, time.Hour, t0); err == nil {
		t.Fatal("expired admin supported input grant")
	}
}

func TestEditRechecksExpectedIdentityBeforeReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions")
	exe := filepath.Join(dir, "tool")
	const original = "/a read\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(exe, &st); err != nil {
		t.Fatal(err)
	}
	id := ExpectedIdentity{Path: exe, Dev: uint64(st.Dev), Ino: st.Ino} //nolint:unconvert // Dev is not uint64 on every arch
	called := false
	edit := func(rs *Rules, now time.Time) error {
		called = true
		// Keep the old inode alive so the replacement cannot reuse it.
		if err := os.Rename(exe, exe+".old"); err != nil {
			return err
		}
		if err := os.WriteFile(exe, nil, 0o755); err != nil {
			return err
		}
		return addOne(rs, exe, domain.CapCapture, 0, now)
	}
	if err := Edit(path, uid, editTestClock(t), []ExpectedIdentity{id}, edit); !called || err == nil || !strings.Contains(err.Error(), "executable identity mismatch") {
		t.Fatalf("Edit with changed identity: callback called=%v, err=%v", called, err)
	}
	assertUnchanged(t, path, original, 0o600)

	called = false
	if err := Edit(path, uid, editTestClock(t), []ExpectedIdentity{id}, edit); called || err == nil || !strings.Contains(err.Error(), "executable identity mismatch") {
		t.Fatalf("Edit with initial mismatch: callback called=%v, err=%v", called, err)
	}
	assertUnchanged(t, path, original, 0o600)
}

func editTestClock(t *testing.T) *portsmocks.MockClock {
	t.Helper()
	clock := portsmocks.NewMockClock(t)
	clock.EXPECT().Now().Return(t0).Maybe()
	return clock
}

func TestEditReadsTransactionTimeUnderLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions")
	mustWrite(t, path, "/old read until=2026-12-18T12:30:00Z\n", 0o644)
	lockPath := filepath.Join(dir, lockName)
	mustWrite(t, lockPath, "", 0o600)
	fd, err := unix.Open(lockPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	clock := portsmocks.NewMockClock(t)
	clock.EXPECT().Now().RunAndReturn(func() time.Time {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			_ = unix.Flock(fd, unix.LOCK_UN)
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("edit lock not held when clock was read: %v", err)
		}
		return t0.Add(time.Hour)
	}).Once()
	if err := Edit(path, uid, clock, nil, func(rs *Rules, now time.Time) error {
		return addOne(rs, "/a", domain.CapRead, time.Hour, now)
	}); err != nil {
		t.Fatal(err)
	}
	assertUnchanged(t, path, "/a read until=2026-12-18T14:00:00Z\n", 0o644)
}

// addOne grants one executable as AddAll does.
func addOne(rs *Rules, exe string, caps domain.Caps, dur time.Duration, now time.Time) error {
	_, err := rs.AddAll([]Grant{{Exe: exe, Caps: caps}}, dur, now)
	return err
}
