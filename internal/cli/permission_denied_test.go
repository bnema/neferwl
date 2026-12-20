package cli

import (
	"bytes"
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/mock"
)

// rootExes are system executables root owns, safe to grant in tests.
var rootExes = []string{"/usr/bin/true", "/usr/bin/env"}

// tempExes writes executables named names in a fresh directory: files the
// user can replace.
func tempExes(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	var exes []string
	for _, n := range names {
		exe := filepath.Join(dir, n)
		if err := os.WriteFile(exe, []byte(n), 0o755); err != nil {
			t.Fatal(err)
		}
		exes = append(exes, exe)
	}
	return exes
}

// deniedFixture writes a denials file refusing each of exes caps; it
// returns the file and the executables' "DEV:INO".
func deniedFixture(t *testing.T, caps domain.Caps, exes ...string) (from string, ids []string) {
	t.Helper()
	from = filepath.Join(t.TempDir(), "denied")
	j := permissions.NewDenialJournal(from)
	for _, exe := range exes {
		dev, ino, err := fileID(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Record(domain.PermissionDenial{Exe: exe, Dev: dev, Ino: ino, Cap: caps}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, strconv.FormatUint(dev, 10)+":"+strconv.FormatUint(ino, 10))
	}
	return from, ids
}

// trustedUser is a user for whom root-owned executables are safe to grant.
func trustedUser(t *testing.T, interactive bool) *mockprivilege {
	t.Helper()
	m := newMockprivilege(t)
	m.EXPECT().Geteuid().Return(1000).Maybe()
	m.EXPECT().FileOwner().Return(testUID).Maybe()
	m.EXPECT().ExeOwner().Return(0).Maybe()
	m.EXPECT().Interactive().Return(interactive).Maybe()
	return m
}

func runDenied(t *testing.T, priv privilege, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newPermissionCmd(priv)
	fs := flag.NewFlagSet(cmd.path(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := cmd.Setup(fs)
	err := run(context.Background(), Env{Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errOut}, append([]string{"denied"}, args...))
	return exitCode(&errOut, err), out.String(), errOut.String()
}

// Granted programs leave the list; the others are listed, and without a
// terminal nothing is asked.
func TestPermissionDeniedList(t *testing.T) {
	exes := rootExes
	from, _ := deniedFixture(t, domain.CapKeyboard, exes...)
	path := permFile(t, exes[1]+" keyboard\n", 0o644)
	code, out, errOut := runDenied(t, trustedUser(t, false), "", "--file", path, "--from", from)
	if code != 0 || errOut != "" || !strings.HasSuffix(out, "\n1. true ("+exes[0]+"): keyboard\n") || strings.Contains(out, "Allow") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	empty := filepath.Join(t.TempDir(), "denied")
	if code, out, _ := runDenied(t, trustedUser(t, false), "", "--file", path, "--from", empty); code != 0 || !strings.Contains(out, "no denied program") {
		t.Fatalf("empty: code %d, stdout %q", code, out)
	}
}

// "Allow all" grants every safe program in one sudo call pinned to the
// refused identities.
func TestPermissionDeniedAllowAll(t *testing.T) {
	exes := rootExes
	from, ids := deniedFixture(t, domain.CapClipboard, exes...)
	path := permFile(t, "", 0o644)
	priv := trustedUser(t, true)
	var got [][]string
	priv.EXPECT().Sudo(mock.Anything).RunAndReturn(func(args []string) error {
		got = append(got, args)
		return nil
	})
	code, out, errOut := runDenied(t, priv, "1\n", "--file", path, "--from", from)
	if code != 0 || !strings.Contains(out, "Allow all of:\n  "+exes[0]+" clipboard\n  "+exes[1]+" clipboard\n?") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	want := []string{neferwlBin, "permission", "add", "--file", path, "--for", "1h", "--expect-id", ids[0], "--expect-id", ids[1], "--", exes[0], "clipboard", exes[1], "clipboard"}
	if len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("sudo %q, want %q", got, want)
	}
}

// "Choose one by one" asks each program; "no" skips it. A program whose
// file the user can replace is left out of "allow all" but still offered.
func TestPermissionDeniedOneByOne(t *testing.T) {
	exes := rootExes
	from, ids := deniedFixture(t, domain.CapKeyboard, exes...)
	path := permFile(t, "", 0o644)
	priv := trustedUser(t, true)
	var got [][]string
	priv.EXPECT().Sudo(mock.Anything).RunAndReturn(func(args []string) error {
		got = append(got, args)
		return nil
	})
	code, out, errOut := runDenied(t, priv, "c\nn\na\n", "--file", path, "--from", from)
	if code != 0 || strings.Count(out, "Allow "+exes[0]) != 1 {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	want := []string{neferwlBin, "permission", "add", "--file", path, "--expect-id", ids[1], "--", exes[1], "keyboard"}
	if len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("sudo %q, want %q", got, want)
	}

	// Untrusted files: no "allow all", straight to one by one; end of
	// input answers no.
	temp := tempExes(t, "tool")
	from, _ = deniedFixture(t, domain.CapKeyboard, temp...)
	untrusted := asUser(t, 1000)
	untrusted.EXPECT().Interactive().Return(true)
	code, out, _ = runDenied(t, untrusted, "", "--file", path, "--from", from)
	if code != 0 || strings.Contains(out, "Allow all") || !strings.Contains(out, "warning:") || !strings.Contains(out, "Allow "+temp[0]) {
		t.Fatalf("untrusted: code %d, stdout %q", code, out)
	}
}

// A path through a symlink is never safe to grant, even to a root-owned
// file: the link (or a link in its directories) could be replaced after.
func TestPermissionDeniedSymlinkUnsafe(t *testing.T) {
	dir := t.TempDir()
	link, linkedDir := filepath.Join(dir, "true"), filepath.Join(dir, "bin")
	if err := os.Symlink("/usr/bin/true", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin", linkedDir); err != nil {
		t.Fatal(err)
	}
	for _, exe := range []string{link, filepath.Join(linkedDir, "true")} {
		from, _ := deniedFixture(t, domain.CapKeyboard, exe)
		path := permFile(t, "", 0o644)
		// End of input: no grant, and no "allow all" offered.
		code, out, _ := runDenied(t, trustedUser(t, true), "a", "--file", path, "--from", from)
		if code != 0 || strings.Contains(out, "Allow all") || !strings.Contains(out, "   warning: ") {
			t.Fatalf("%s: code %d, stdout %q", exe, code, out)
		}
	}
}

// input and admin are never granted from the list: the command to type is
// shown instead.
func TestPermissionDeniedManualCaps(t *testing.T) {
	exes := rootExes[:1]
	from, ids := deniedFixture(t, domain.CapInput, exes...)
	path := permFile(t, "", 0o644)
	code, out, _ := runDenied(t, trustedUser(t, true), "", "--file", path, "--from", from)
	want := "input is granted only by hand: " + sudoBin + " " + neferwlBin + " permission add --file " + path + " --expect-id " + ids[0] + " -- " + exes[0] + " input,admin"
	if code != 0 || !strings.Contains(out, want) || strings.Contains(out, "Allow") {
		t.Fatalf("code %d, stdout %q, want %q", code, out, want)
	}
}
