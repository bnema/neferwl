package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
)

// testUID owns every permissions file the tests create, standing in for root.
var testUID = uint32(os.Getuid())

// asUser returns a privilege mock with euid and the test uid as file owner.
func asUser(t *testing.T, euid int) *mockprivilege {
	t.Helper()
	m := newMockprivilege(t)
	m.EXPECT().Geteuid().Return(euid).Maybe()
	m.EXPECT().FileOwner().Return(testUID).Maybe()
	// Keep fixture executables untrusted even when the test runs as root.
	m.EXPECT().ExeOwner().Return(testUID + 1).Maybe()
	return m
}

// runPermission runs the permission command with priv like Main does.
func runPermission(t *testing.T, priv privilege, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newPermissionCmd(priv)
	fs := flag.NewFlagSet(cmd.path(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := cmd.Setup(fs)
	err := run(context.Background(), Env{Stdout: &out, Stderr: &errOut}, args)
	return exitCode(&errOut, err), out.String(), errOut.String()
}

// permFile writes a permissions file with content in a fresh directory.
func permFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "permissions")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPermissionList(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "tool")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "gone")
	path := permFile(t, "# c\n"+exe+" read,act\n"+link+" capture until=2099-01-01T00:00:00Z\n"+missing+" admin until=2020-01-01T00:00:00Z\n", 0o644)

	code, out, errOut := runPermission(t, asUser(t, 1000), "list", "--file", path)
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("stdout %q", out)
	}
	// Sorted by executable; columns aligned.
	for i, want := range []string{missing + "  admin     expired 2020-01-01T00:00:00Z", link + "  capture   until 2099-01-01T00:00:00Z", exe + "  read,act  permanent"} {
		if lines[i] != want {
			t.Fatalf("line %d = %q, want %q", i, lines[i], want)
		}
	}
	for _, want := range []string{
		missing + ": missing",
		link + ": is a symbolic link",
		exe + ": " + exe + " is owned by uid " + strconv.Itoa(int(testUID)) + ": any program running as that user can replace it",
	} {
		if !strings.Contains(errOut, "warning: "+want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
}

func TestPermissionListFileProblems(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "permissions")
		code, out, errOut := runPermission(t, asUser(t, 1000), "list", "--file", path)
		if code != 0 || out != "no permissions file at "+path+"; every privileged feature is denied\n" || errOut != "" {
			t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		path := permFile(t, "/a read\ngrim read\n", 0o644)
		code, out, errOut := runPermission(t, asUser(t, 1000), "list", "--file", path)
		if code != 1 || out != "" || !strings.Contains(errOut, "line 2") {
			t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
		}
	})
	t.Run("untrusted", func(t *testing.T) {
		path := permFile(t, "/usr/bin/sh read\n", 0o666)
		code, out, errOut := runPermission(t, asUser(t, 1000), "list", "--file", path)
		if code != 0 || !strings.Contains(out, "/usr/bin/sh  read  permanent") ||
			!strings.Contains(errOut, "writable by group or others") || !strings.Contains(errOut, "denies every privileged feature") {
			t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
		}
	})
	t.Run("wrong owner", func(t *testing.T) {
		path := permFile(t, "/missing-tool read\n", 0o644)
		owner := testUID + 1
		priv := newMockprivilege(t)
		priv.EXPECT().FileOwner().Return(owner).Once()
		priv.EXPECT().ExeOwner().Return(owner).Once()
		code, out, errOut := runPermission(t, priv, "list", "--file", path)
		want := fmt.Sprintf("owned by uid %d, want ", testUID)
		if code != 0 || !strings.Contains(out, "/missing-tool  read  permanent") || !strings.Contains(errOut, want) {
			t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
		}
	})
	t.Run("empty", func(t *testing.T) {
		path := permFile(t, "# nothing\n", 0o644)
		code, out, _ := runPermission(t, asUser(t, 1000), "list", "--file", path)
		if code != 0 || !strings.Contains(out, "no entries") {
			t.Fatalf("code %d, stdout %q", code, out)
		}
	})
}

func TestPermissionAddNeedsRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	code, out, errOut := runPermission(t, asUser(t, 1000), "add", "--for", "1h", "--file", path, "--", "/opt/My App/x", "read")
	want := "needs root: sudo neferwl permission add --for 1h --file " + path + " -- '/opt/My App/x' read\n"
	if code != 1 || out != "" || errOut != want {
		t.Fatalf("code %d, stdout %q, stderr %q, want %q", code, out, errOut, want)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file written without root: %v", err)
	}
	if code, _, errOut := runPermission(t, asUser(t, 1000), "rm", "--file", path, "--", "/a"); code != 1 || !strings.Contains(errOut, "needs root: sudo neferwl permission rm") {
		t.Fatalf("rm: code %d, stderr %q", code, errOut)
	}
}

func TestPermissionAdd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "permissions") // directory created
	root := asUser(t, 0)
	code, out, errOut := runPermission(t, root, "add", "--file", path, "--", "/usr/bin/grim", "capture")
	if code != 0 || out != "/usr/bin/grim capture\n" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	// A timed grant is separate from the permanent grant.
	code, out, errOut = runPermission(t, root, "add", "--for", "1h", "--file", path, "--", "/usr/bin/grim", "read")
	if code != 0 || !strings.HasPrefix(out, "/usr/bin/grim read until=") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	// --for on a new line gives an expiry.
	code, out, errOut = runPermission(t, root, "add", "--for", "24h", "--file", path, "--", "/usr/bin/wtype", "keyboard")
	if code != 0 || !strings.HasPrefix(out, "/usr/bin/wtype keyboard until=") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(strings.TrimPrefix(out, "/usr/bin/wtype keyboard until=")))
	if err != nil || time.Until(until) < 23*time.Hour || time.Until(until) > 25*time.Hour {
		t.Fatalf("until %v, %v", until, err)
	}
	got := readFile(t, path)
	if !strings.HasPrefix(got, "/usr/bin/grim capture\n/usr/bin/grim read until=") {
		t.Fatalf("file %q", got)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode() != 0o644 {
		t.Fatalf("stat %v, %v", fi, err)
	}
	// The compositor's loader accepts the result.
	if _, err := permissions.Load(path, testUID); err != nil {
		t.Fatal(err)
	}
}

func TestPermissionAddExpectID(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	dev, ino, err := fileID(exe)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%d:%d", dev, ino)
	for _, tc := range []struct {
		name, exe, id, message string
		code                   int
	}{
		{"match", exe, id, "", 0},
		{"wrong device", exe, fmt.Sprintf("%d:%d", dev^1, ino), "executable identity mismatch", 1},
		{"wrong inode", exe, fmt.Sprintf("%d:%d", dev, ino^1), "executable identity mismatch", 1},
		{"missing", exe + "-missing", id, "cannot verify executable", 1},
		{"malformed", exe, "1:2:3", "expected decimal DEV:INO", 2},
		{"empty", exe, "", "expected decimal DEV:INO", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const original = "/a read\n"
			path := permFile(t, original, 0o644)
			code, out, errOut := runPermission(t, asUser(t, 0), "add", "--file", path, "--expect-id", tc.id, "--", tc.exe, "capture")
			if code != tc.code || !strings.Contains(errOut, tc.message) {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
			}
			got := readFile(t, path)
			if tc.code == 0 {
				if !strings.Contains(got, exe+" capture\n") {
					t.Errorf("grant not written: %q", got)
				}
			} else if out != "" || got != original {
				t.Errorf("failed grant changed policy: stdout %q, file %q", out, got)
			}
		})
	}
}

func TestPermissionAddRejects(t *testing.T) {
	path := permFile(t, "/a read\n", 0o644)
	root := asUser(t, 0)
	for _, tc := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"--", "/a", "bogus"}, 2, "unknown cap"},
		{[]string{"--", "/b", "input"}, 1, "input requires admin"},
		{[]string{"--", "rel", "read"}, 1, "clean absolute"},
		{[]string{"--", "/a"}, 2, "expected -- EXE CAPS"},
		{[]string{"--for", "-1h", "--", "/a", "read"}, 2, "negative"},
		{[]string{"--for", "0.1ns", "--", "/a", "capture"}, 2, "at least 1ns"},
		{[]string{"--for", "-0.1ns", "--", "/a", "capture"}, 2, "at least 1ns"},
		{[]string{"--for", "0ms", "--", "/a", "capture"}, 2, "at least 1ns"},
		{[]string{"--for", "soon", "--", "/a", "read"}, 2, "invalid value"},
	} {
		args := append([]string{"add", "--file", path}, tc.args...)
		code, _, errOut := runPermission(t, root, args...)
		if code != tc.code || !strings.Contains(errOut, tc.stderr) {
			t.Errorf("%v: code %d, stderr %q", tc.args, code, errOut)
		}
	}
	if got := readFile(t, path); got != "/a read\n" {
		t.Fatalf("file changed: %q", got)
	}
}

func TestPermissionAddWarnsReplaceable(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "permissions")
	code, _, errOut := runPermission(t, asUser(t, 0), "add", "--file", path, "--", exe, "read")
	if code != 0 || !strings.Contains(errOut, "any program running as that user can replace it") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestPermissionRemove(t *testing.T) {
	root := asUser(t, 0)
	path := permFile(t, "# c\n/a read,act\n/b input,admin\n", 0o644)
	for _, tc := range []struct {
		args   []string
		code   int
		stdout string
		stderr string
		file   string
	}{
		{[]string{"/a", "act"}, 0, "/a read\n", "", "# c\n/a read\n/b input,admin\n"},
		{[]string{"/b", "admin"}, 1, "", "remove input too", "# c\n/a read\n/b input,admin\n"},
		{[]string{"/a", "capture"}, 1, "", "holds none of capture", "# c\n/a read\n/b input,admin\n"},
		{[]string{"/z"}, 1, "", "/z is not listed", "# c\n/a read\n/b input,admin\n"},
		{[]string{"/b"}, 0, "removed /b\n", "", "# c\n/a read\n"},
		{[]string{"/a", "read"}, 0, "removed /a\n", "", "# c\n"},
	} {
		args := append([]string{"rm", "--file", path, "--"}, tc.args...)
		code, out, errOut := runPermission(t, root, args...)
		if code != tc.code || out != tc.stdout || (tc.stderr == "" && errOut != "") || !strings.Contains(errOut, tc.stderr) {
			t.Fatalf("%v: code %d, stdout %q, stderr %q", tc.args, code, out, errOut)
		}
		if got := readFile(t, path); got != tc.file {
			t.Fatalf("%v: file %q, want %q", tc.args, got, tc.file)
		}
	}
	missing := filepath.Join(t.TempDir(), "permissions")
	if code, _, errOut := runPermission(t, root, "rm", "--file", missing, "--", "/a"); code != 1 || !strings.Contains(errOut, "not listed") {
		t.Fatalf("missing file: code %d, stderr %q", code, errOut)
	}
}

func TestPermissionWhy(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	pid := strconv.Itoa(os.Getpid())
	good := permFile(t, self+" read,capture\n"+other+" act until=2020-01-01T00:00:00Z\n", 0o644)
	for _, tc := range []struct {
		name   string
		file   string
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{"pid allowed", good, []string{"--pid", pid, "capture"}, 0, "allowed: " + self + " holds capture\n", ""},
		{"exe allowed", good, []string{self, "read"}, 0, "allowed: " + self + " holds read\n", ""},
		{"cap not granted", good, []string{"--pid", pid, "admin"}, 1, "", "denied: cap not granted"},
		{"not listed", good, []string{"/usr/bin/nothing", "read"}, 1, "", "denied: not listed: /usr/bin/nothing"},
		{"expired", good, []string{other, "act"}, 1, "", "denied: expired at 2020-01-01T00:00:00Z"},
		{"file invalid", permFile(t, "/a read\n/a bogus\n", 0o644), []string{"/a", "read"}, 1, "", "denied: file invalid: line 2"},
		{"file missing", filepath.Join(t.TempDir(), "none"), []string{"/a", "read"}, 1, "", "denied: file missing"},
		{"file untrusted", permFile(t, self+" read\n", 0o666), []string{self, "read"}, 1, "", "denied: file untrusted"},
		{"unknown cap", good, []string{self, "bogus"}, 2, "", "unknown cap"},
		{"no subject", good, []string{"read"}, 2, "", "expected (--pid PID | EXE) CAP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"why", "--file", tc.file}, tc.args...)
			code, out, errOut := runPermission(t, asUser(t, 1000), args...)
			if code != tc.code || out != tc.stdout || (tc.stderr == "" && errOut != "") || !strings.Contains(errOut, tc.stderr) {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
			}
		})
	}
}

// TestExplainIdentityMismatch covers a process running another file than the
// listed one (a bind mount in its namespace), which a pid of this test
// cannot show.
func TestExplainIdentityMismatch(t *testing.T) {
	dir := t.TempDir()
	listed := filepath.Join(dir, "listed")
	if err := os.WriteFile(listed, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	pol, err := permissions.Parse(strings.NewReader(listed + " read\n"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := explain(pol, listed, 0, 0, domain.CapRead, now); err != nil {
		t.Fatalf("listed file itself: %v", err)
	}
	err = explain(pol, listed, 1, 2, domain.CapRead, now)
	if err == nil || !strings.Contains(err.Error(), "identity mismatch (dev/ino): the process runs 1/2") {
		t.Fatalf("err = %v", err)
	}
	if err := os.Remove(listed); err != nil {
		t.Fatal(err)
	}
	err = explain(pol, listed, 0, 0, domain.CapRead, now)
	if err == nil || !strings.Contains(err.Error(), "identity mismatch") || !strings.Contains(err.Error(), "cannot be stat'ed") {
		t.Fatalf("err = %v", err)
	}
}

// TestPermissionRegistered runs the registered command through Execute.
func TestPermissionRegistered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	// Directory trust can affect stderr, but not dispatch or the missing-file result.
	code, out, errOut := execute(t, "permission", "list", "--file", path)
	if code != 0 || !strings.Contains(out, "no permissions file at "+path) {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, _, errOut := execute(t, "permission", "bogus"); code != 2 || !strings.Contains(errOut, "unknown permission verb") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	if code, out, _ := execute(t, "--help"); code != 0 || !strings.Contains(out, "neferwl permission list|denied|add|rm|why|allow-all|reset") {
		t.Fatalf("help: code %d, stdout %q", code, out)
	}
	if os.Geteuid() != 0 {
		if code, _, errOut := execute(t, "permission", "add", "--file", path, "--", "/a", "read"); code != 1 || !strings.Contains(errOut, "needs root") {
			t.Fatalf("add: code %d, stderr %q", code, errOut)
		}
	}
}

func TestPermissionWhyPIDUsage(t *testing.T) {
	path := permFile(t, "/a read\n", 0o644)
	for _, args := range [][]string{
		{"--pid=0", "/a", "read"}, {"--pid=0", "read"}, {"--pid=-1", "read"},
		{"--pid=4194305", "read"}, {"--pid=4294967297", "read"}, {"--pid=9223372036854775808", "read"},
		{"--pid=1", "/a", "read"},
	} {
		if code, out, errOut := runPermission(t, asUser(t, 1000), append([]string{"why", "--file", path}, args...)...); code != 2 || out != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
	if err := checkPIDIdentity(1, 2, peerexe.ExeFile{Dev: 1, Ino: 2}); err == nil || !strings.Contains(err.Error(), "resolved pid 2") {
		t.Fatalf("PID mismatch: %v", err)
	}
	if err := checkPIDIdentity(1, 1, peerexe.ExeFile{Path: "/a"}); err == nil || !strings.Contains(err.Error(), "no executable identity") {
		t.Fatalf("missing identity: %v", err)
	}
}

func TestPermissionDisplayPath(t *testing.T) {
	const exe = "/a\u202e\u200d\xff"
	const shown = `/a\u202e\u200d\xff`
	if got := displayPath(exe + "\n\x1b\u0085"); got != shown+`\n\x1b\u0085` {
		t.Fatalf("displayPath = %q", got)
	}
	path := permFile(t, exe+" read\n", 0o644)
	if code, out, errOut := runPermission(t, asUser(t, 1000), "list", "--file", path); code != 0 || !strings.Contains(out, shown) || !strings.Contains(errOut, shown) || strings.Contains(out+errOut, exe) {
		t.Fatalf("list: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, _, errOut := runPermission(t, asUser(t, 1000), "why", "--file", path, "/wrong\n\x1b\u202e\xff", "read"); code != 1 || errOut != "denied: not listed: "+`/wrong\n\x1b\u202e\xff`+"\n" {
		t.Fatalf("why: code %d, stderr %q", code, errOut)
	}
	if code, out, errOut := runPermission(t, asUser(t, 0), "rm", "--file", path, "--", exe); code != 0 || out != "removed "+shown+"\n" {
		t.Fatalf("rm: code %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestPermissionAddSubsecond(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions")
	var out bytes.Buffer
	clock := portsmocks.NewMockClock(t)
	clock.EXPECT().Now().Return(time.Date(2026, 12, 18, 12, 0, 0, 123000000, time.UTC)).Once()
	p := permCmd{env: Env{Stdout: &out, Stderr: io.Discard}, priv: asUser(t, 0), clock: clock}
	if err := p.add([]string{"--file", path, "--for", "1ns", "--", "/a", "read"}); err != nil {
		t.Fatal(err)
	}
	const line = "/a read until=2026-12-18T12:00:00.123000001Z\n"
	if got := readFile(t, path); got != line || out.String() != line {
		t.Fatalf("file %q, stdout %q", got, out.String())
	}
}

func TestPermissionListSeveralLines(t *testing.T) {
	path := permFile(t, "/a read\n/a act until=2099-01-01T00:00:00Z\n", 0o644)
	code, out, errOut := runPermission(t, asUser(t, 1000), "list", "--file", path)
	rows := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(rows) != 2 || strings.Join(strings.Fields(rows[0]), " ") != "/a read permanent" || strings.Join(strings.Fields(rows[1]), " ") != "/a act until 2099-01-01T00:00:00Z" {
		t.Fatalf("list: %d, %q, %q", code, out, errOut)
	}
}

func TestPermissionEditsIgnoreUnrelatedExpiredAdmin(t *testing.T) {
	const dormant = "/a input\n/a admin until=2020-01-01T00:00:00Z\n"
	for _, tc := range []struct{ verb, cap, want string }{
		{"rm", "act", dormant + "/b read\n"},
		{"add", "capture", dormant + "/b read,act,capture\n"},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			path := permFile(t, dormant+"/b read,act\n", 0o644)
			code, out, errOut := runPermission(t, asUser(t, 0), tc.verb, "--file", path, "--", "/b", tc.cap)
			if code != 0 {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
			}
			if got := readFile(t, path); got != tc.want {
				t.Fatalf("policy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPermissionAddExplicitPermanentDuration(t *testing.T) {
	for _, value := range []string{"0", "0s"} {
		t.Run(value, func(t *testing.T) {
			path := permFile(t, "", 0o644)
			code, out, errOut := runPermission(t, asUser(t, 0), "add", "--file", path, "--for", value, "--", "/a", "read")
			if code != 0 || out != "/a read\n" || readFile(t, path) != out {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
			}
		})
	}
}

func TestPermissionAddSeveralExecutables(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, exe := range []string{a, b} {
		if err := os.WriteFile(exe, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	id := func(exe string) string {
		dev, ino, err := fileID(exe)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d:%d", dev, ino)
	}
	path := permFile(t, "/a read\n", 0o644)
	root := asUser(t, 0)
	code, out, errOut := runPermission(t, root, "add", "--file", path, "--expect-id", id(a), "--expect-id", id(a), "--", a, "capture", b, "keyboard")
	if code != 1 || !strings.Contains(errOut, "executable identity mismatch") || readFile(t, path) != "/a read\n" {
		t.Fatalf("mismatched second id: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	code, out, errOut = runPermission(t, root, "add", "--file", path, "--expect-id", id(a), "--", a, "capture", b, "keyboard")
	if code != 2 || !strings.Contains(errOut, "got 1 --expect-id for 2 executables") {
		t.Fatalf("id count: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	code, out, errOut = runPermission(t, root, "add", "--file", path, "--", a, "capture", b)
	if code != 2 {
		t.Fatalf("odd args: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	code, out, errOut = runPermission(t, root, "add", "--file", path, "--expect-id", id(a), "--expect-id", id(b), "--", a, "capture", b, "keyboard")
	if code != 0 || out != a+" capture\n"+b+" keyboard\n" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if got := readFile(t, path); !strings.Contains(got, a+" capture\n") || !strings.Contains(got, b+" keyboard\n") {
		t.Fatalf("grants not written: %q", got)
	}
}

// runVerb runs the permission command with stdin answering its questions.
func runVerb(t *testing.T, priv privilege, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newPermissionCmd(priv)
	fs := flag.NewFlagSet(cmd.path(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := cmd.Setup(fs)
	err := run(context.Background(), Env{Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errOut}, args)
	return exitCode(&errOut, err), out.String(), errOut.String()
}

// reset puts back the packaged permissions and keeps the old file as .bak;
// it asks first, needs root and refuses pkexec.
func TestPermissionReset(t *testing.T) {
	path := permFile(t, "/a read\nallow-all\n", 0o644)
	root := asUser(t, 0)
	root.EXPECT().Getenv("PKEXEC_UID").Return("").Maybe()
	root.EXPECT().Interactive().Return(true).Maybe()
	defaults, err := permissions.DefaultRules()
	if err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runVerb(t, root, "n\n", "reset", "--file", path); code != 0 || !strings.Contains(out, "nothing changed") || readFile(t, path) != "/a read\nallow-all\n" {
		t.Fatalf("no: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, out, errOut := runVerb(t, root, "y\n", "reset", "--file", path); code != 0 || !strings.Contains(out, "reset "+path) {
		t.Fatalf("yes: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if got := readFile(t, path); got != string(defaults.Bytes()) {
		t.Fatalf("file %q, want the defaults", got)
	}
	if got := readFile(t, path+".bak"); got != "/a read\nallow-all\n" {
		t.Fatalf("backup %q", got)
	}
	if _, err := permissions.Load(path, testUID); err != nil {
		t.Fatal(err)
	}
	noTTY := asUser(t, 0)
	noTTY.EXPECT().Getenv("PKEXEC_UID").Return("").Maybe()
	noTTY.EXPECT().Interactive().Return(false).Maybe()
	if code, _, errOut := runVerb(t, noTTY, "", "reset", "--file", path); code != 2 || !strings.Contains(errOut, "--yes") {
		t.Fatalf("no terminal: code %d, stderr %q", code, errOut)
	}
	if code, _, errOut := runVerb(t, noTTY, "", "reset", "--file", path, "--yes"); code != 0 {
		t.Fatalf("--yes: code %d, stderr %q", code, errOut)
	}
	if code, _, errOut := runVerb(t, asUser(t, 1000), "", "reset", "--file", path); code == 0 || !strings.Contains(errOut, "needs root") {
		t.Fatalf("non-root: code %d, stderr %q", code, errOut)
	}
	viaPkexec := asUser(t, 0)
	viaPkexec.EXPECT().Getenv("PKEXEC_UID").Return("1000")
	if code, _, errOut := runVerb(t, viaPkexec, "", "reset", "--file", path, "--yes"); code == 0 || !strings.Contains(errOut, "pkexec") {
		t.Fatalf("pkexec: code %d, stderr %q", code, errOut)
	}
}

func TestPermissionAllowAll(t *testing.T) {
	path := permFile(t, "/a read\n", 0o644)
	root := asUser(t, 0)
	root.EXPECT().Getenv("PKEXEC_UID").Return("").Maybe()
	code, out, errOut := runPermission(t, root, "allow-all", "--file", path, "on")
	if code != 0 || !strings.Contains(out, "allow-all on") || readFile(t, path) != "/a read\nallow-all\n" {
		t.Fatalf("on: code %d, stdout %q, stderr %q, file %q", code, out, errOut, readFile(t, path))
	}
	code, out, _ = runPermission(t, root, "list", "--file", path)
	if code != 0 || !strings.Contains(out, "allow-all is on") {
		t.Fatalf("list: code %d, stdout %q", code, out)
	}
	code, _, errOut = runPermission(t, root, "why", "--file", path, "/usr/bin/other", "keyboard")
	if code != 0 {
		t.Fatalf("why under allow-all: code %d, stderr %q", code, errOut)
	}
	code, out, errOut = runPermission(t, root, "allow-all", "--file", path, "off")
	if code != 0 || !strings.Contains(out, "allow-all off") || readFile(t, path) != "/a read\n" {
		t.Fatalf("off: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, _, _ := runPermission(t, root, "allow-all", "--file", path, "maybe"); code != 2 {
		t.Fatalf("bad arg: code %d", code)
	}
	if code, _, errOut := runPermission(t, asUser(t, 1000), "allow-all", "--file", path, "on"); code == 0 || !strings.Contains(errOut, "needs root") {
		t.Fatalf("non-root: code %d, stderr %q", code, errOut)
	}
	viaPkexec := asUser(t, 0)
	viaPkexec.EXPECT().Getenv("PKEXEC_UID").Return("1000")
	if code, _, errOut := runPermission(t, viaPkexec, "allow-all", "--file", path, "on"); code == 0 || !strings.Contains(errOut, "pkexec") || readFile(t, path) != "/a read\n" {
		t.Fatalf("pkexec: code %d, stderr %q", code, errOut)
	}
}
