package permissions

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
)

func TestDenialJournal(t *testing.T) {
	path := DenialsPath(t.TempDir())
	j := NewDenialJournal(path)
	if got, err := ReadDenials(path); err != nil || got != nil {
		t.Fatalf("missing file: %v, %v", got, err)
	}
	// No identity, no record.
	if err := j.Record(domain.PermissionDenial{Exe: "/usr/bin/a", Cap: domain.CapKeyboard}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file written without identity: %v", err)
	}
	for _, d := range []domain.PermissionDenial{
		{Exe: "/usr/bin/a", Dev: 1, Ino: 2, Cap: domain.CapKeyboard},
		{Exe: "/usr/bin/a", Dev: 1, Ino: 2, Cap: domain.CapClipboard},
		{Exe: "/opt/My App/b", Dev: 1, Ino: 3, Cap: domain.CapInput},
	} {
		if err := j.Record(d); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadDenials(path)
	want := []Denial{
		{Exe: "/usr/bin/a", Dev: 1, Ino: 2, Caps: domain.CapKeyboard | domain.CapClipboard},
		{Exe: "/opt/My App/b", Dev: 1, Ino: 3, Caps: domain.CapInput},
	}
	if err != nil || len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("read %v, %v, want %v", got, err, want)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", fi, err)
	}
	if err := j.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file kept after Remove: %v", err)
	}
}

// The journal keeps the newest programs only.
func TestDenialJournalBounded(t *testing.T) {
	path := DenialsPath(t.TempDir())
	j := NewDenialJournal(path)
	for i := range maxDenials + 3 {
		if err := j.Record(domain.PermissionDenial{Exe: "/usr/bin/p" + strconv.Itoa(i), Dev: 1, Ino: uint64(i + 1), Cap: domain.CapRead}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadDenials(path)
	if err != nil || len(got) != maxDenials || got[0].Exe != "/usr/bin/p3" {
		t.Fatalf("read %d entries, first %v, %v", len(got), got[0], err)
	}
}

// A failed write keeps the denial pending, so the same denial is written
// once it can be; a written duplicate does not rewrite the file.
func TestDenialJournalRetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	path := DenialsPath(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	j := NewDenialJournal(path)
	if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
		t.Fatal(err)
	}
	d := domain.PermissionDenial{Exe: "/usr/bin/a", Dev: 1, Ino: 2, Cap: domain.CapKeyboard}
	if err := j.Record(d); err == nil {
		t.Fatal("write into a read-only directory succeeded")
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := j.Record(d); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadDenials(path); err != nil || len(got) != 1 {
		t.Fatalf("retried denial: %v, %v", got, err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Record(d); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("duplicate denial rewrote the file")
	}
}

// CanonicalTrust walks the path itself, stopping at the first unsafe
// component: a symlink, even to a root-owned file, is never trusted; root's
// own real paths are. Under a user directory the walk stops there first.
func TestCanonicalTrust(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("fixtures under a root-owned temporary directory are trusted")
	}
	dir := t.TempDir()
	link, linkedDir := filepath.Join(dir, "true"), filepath.Join(dir, "bin")
	if err := os.Symlink("/usr/bin/true", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin", linkedDir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "tool")
	if err := os.WriteFile(file, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want Trust
	}{
		{"/usr/bin/true", TrustTrusted},
		{link, TrustReplaceable},
		{filepath.Join(linkedDir, "true"), TrustReplaceable},
		{file, TrustReplaceable},
		{"/usr/bin/neferwl-none", TrustMissing},
	} {
		if got, msg := CanonicalTrust(tc.path, 0); got != tc.want {
			t.Errorf("%s: %v (%s), want %v", tc.path, got, msg, tc.want)
		}
	}
	// A root-owned symlink to a root-owned file is refused too; merged-/usr
	// systems have one in /bin.
	if fi, err := os.Lstat("/bin"); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if got, msg := CanonicalTrust("/bin/true", 0); got != TrustUnverifiable || !strings.Contains(msg, "symbolic link") {
			t.Errorf("/bin/true: %v (%s), want a symbolic link refusal", got, msg)
		}
	}
}

// Long paths: the journal drops its oldest programs to stay within the
// size the reader accepts, and the reader refuses a larger file.
func TestDenialJournalSizeBound(t *testing.T) {
	path := DenialsPath(t.TempDir())
	j := NewDenialJournal(path)
	long := "/usr/" + strings.Repeat("x", 4000)
	for i := range 20 {
		if err := j.Record(domain.PermissionDenial{Exe: long + strconv.Itoa(i), Dev: 1, Ino: uint64(i + 1), Cap: domain.CapRead}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadDenials(path)
	if err != nil || len(got) == 0 || len(got) >= 20 || got[len(got)-1].Exe != long+"19" {
		t.Fatalf("read %d entries, %v", len(got), err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("1 2 read /a\n", maxDenialsSize)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDenials(path); err == nil {
		t.Fatal("oversized file read")
	}
}

// Malformed lines are skipped and a symlink is refused.
func TestReadDenialsUntrusted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "denied")
	content := "1 2 keyboard /usr/bin/a\nbad line\n1 x read /b\n1 2 bogus /c\n1 2 read relative\n1 2 read /usr/bin/\u202ex\n3 4 input /usr/bin/d\n5 6 read /usr/bin/partial"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadDenials(path)
	if err != nil || len(got) != 2 || got[0].Exe != "/usr/bin/a" || got[1].Caps != domain.CapInput {
		t.Fatalf("read %v, %v", got, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDenials(link); err == nil {
		t.Fatal("symlink read")
	}
}
