package permissions

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bnema/neferwl/internal/domain"
	"golang.org/x/sys/unix"
)

// DenialsName is the file, in the user's neferwl runtime directory, where
// the desktop session lists the programs it refused.
const DenialsName = "denied"

// maxDenials bounds the programs a denials file lists; the oldest go first.
const maxDenials = 64

// maxDenialsSize bounds the file: the journal drops its oldest programs to
// fit, and ReadDenials refuses a larger one.
const maxDenialsSize = 64 << 10

// DenialsPath is the denials file of the desktop session under runtimeDir.
func DenialsPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, "neferwl", DenialsName)
}

// Denial is one refused program: the executable file and every cap it was
// refused since the session started.
type Denial struct {
	Exe      string
	Dev, Ino uint64
	Caps     domain.Caps
}

// DenialJournal keeps the programs a session refused in a file the user
// reads with `neferwl permission denied`. It is not safe for concurrent use.
type DenialJournal struct {
	path    string
	entries []Denial // oldest first
}

// NewDenialJournal starts an empty journal at path and removes the file a
// previous session may have left. The file is written at the first denial.
func NewDenialJournal(path string) *DenialJournal {
	j := &DenialJournal{path: path}
	_ = j.Remove() // a missing file is fine; a stuck one fails the next write
	return j
}

// Record adds d to the journal and rewrites the file when it gains a program
// or a cap. A denial without executable identity, or whose path cannot be
// shown safely, is not recorded. A failed write keeps the journal as it was,
// so the same denial is tried again.
func (j *DenialJournal) Record(d domain.PermissionDenial) error {
	if d.Dev == 0 && d.Ino == 0 || !DisplayableExe(d.Exe) || d.Cap == 0 {
		return nil
	}
	i := slices.IndexFunc(j.entries, func(e Denial) bool { return e.Exe == d.Exe && e.Dev == d.Dev && e.Ino == d.Ino })
	if i >= 0 && j.entries[i].Caps&d.Cap == d.Cap {
		return nil
	}
	next := slices.Clone(j.entries)
	if i >= 0 {
		next[i].Caps |= d.Cap
	} else {
		next = append(next, Denial{Exe: d.Exe, Dev: d.Dev, Ino: d.Ino, Caps: d.Cap})
	}
	data := encodeDenials(&next)
	if err := j.write(data); err != nil {
		return err
	}
	j.entries = next
	return nil
}

// encodeDenials serialises entries, first dropping the oldest until they fit
// maxDenials and maxDenialsSize.
func encodeDenials(entries *[]Denial) []byte {
	lines := make([]string, len(*entries))
	size := 0
	for i, e := range *entries {
		lines[i] = strconv.FormatUint(e.Dev, 10) + " " + strconv.FormatUint(e.Ino, 10) + " " + strings.Join(e.Caps.Names(), ",") + " " + e.Exe + "\n"
		size += len(lines[i])
	}
	drop := 0
	for len(lines)-drop > maxDenials || size > maxDenialsSize {
		size -= len(lines[drop])
		drop++
	}
	*entries = (*entries)[drop:]
	return []byte(strings.Join(lines[drop:], ""))
}

// DisplayableExe reports whether exe is a clean absolute path that shows in a
// terminal or notification as it is: valid UTF-8 without control, format,
// bidirectional or separator characters.
func DisplayableExe(exe string) bool {
	return ValidExe(exe) == nil && utf8.ValidString(exe) && !strings.ContainsFunc(exe, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Bidi_Control, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
	})
}

// Remove deletes the journal file.
func (j *DenialJournal) Remove() error {
	if err := os.Remove(j.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// write replaces the file with data atomically, readable by its owner only.
func (j *DenialJournal) write(data []byte) error {
	dir := filepath.Dir(j.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+DenialsName+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, j.path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// ReadDenials reads a denials file. It does not follow a symlink, refuses a
// file over 64 KiB and skips malformed lines and paths unsafe to show; a
// missing file lists nothing.
func ReadDenials(path string) ([]Denial, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxDenialsSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDenialsSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxDenialsSize)
	}
	var out []Denial
	for line := range strings.Lines(string(data)) {
		if len(out) == maxDenials {
			break
		}
		if d, ok := parseDenial(strings.TrimSuffix(line, "\n")); ok && strings.HasSuffix(line, "\n") {
			out = append(out, d)
		}
	}
	return out, nil
}

// parseDenial parses "DEV INO CAPS EXE"; EXE may hold spaces.
func parseDenial(line string) (Denial, bool) {
	fields := strings.SplitN(line, " ", 4)
	if len(fields) != 4 {
		return Denial{}, false
	}
	dev, err1 := strconv.ParseUint(fields[0], 10, 64)
	ino, err2 := strconv.ParseUint(fields[1], 10, 64)
	caps, err3 := parseCapList(fields[2])
	if err1 != nil || err2 != nil || err3 != nil || !DisplayableExe(fields[3]) {
		return Denial{}, false
	}
	return Denial{Exe: fields[3], Dev: dev, Ino: ino, Caps: caps}, true
}

// parseCapList parses cap names without ParseCaps' input-needs-admin rule:
// a denial may name input alone.
func parseCapList(s string) (domain.Caps, error) {
	var caps domain.Caps
	for name := range strings.SplitSeq(s, ",") {
		c, err := domain.ParseCaps(name)
		if err != nil && name == "input" {
			c, err = domain.CapInput, nil
		}
		if err != nil {
			return 0, err
		}
		caps |= c
	}
	return caps, nil
}
