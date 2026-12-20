package permissions

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/bnema/neferwl/internal/domain"
	"golang.org/x/sys/unix"
)

// DenialsName is the file, in the user's neferwl runtime directory, where
// the desktop session lists the programs it refused.
const DenialsName = "denied"

// maxDenials bounds the programs a denials file lists; the oldest go first.
const maxDenials = 64

// maxDenialsSize bounds what ReadDenials reads.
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

// NewDenialJournal starts an empty journal at path; the file is written at
// the first denial.
func NewDenialJournal(path string) *DenialJournal { return &DenialJournal{path: path} }

// Record adds d to the journal and rewrites the file when it gains a program
// or a cap. A denial without executable identity is not recorded.
func (j *DenialJournal) Record(d domain.PermissionDenial) error {
	if d.Dev == 0 && d.Ino == 0 || ValidExe(d.Exe) != nil || d.Cap == 0 {
		return nil
	}
	i := slices.IndexFunc(j.entries, func(e Denial) bool { return e.Exe == d.Exe && e.Dev == d.Dev && e.Ino == d.Ino })
	switch {
	case i >= 0 && j.entries[i].Caps&d.Cap == d.Cap:
		return nil
	case i >= 0:
		j.entries[i].Caps |= d.Cap
	default:
		if len(j.entries) == maxDenials {
			j.entries = slices.Delete(j.entries, 0, 1)
		}
		j.entries = append(j.entries, Denial{Exe: d.Exe, Dev: d.Dev, Ino: d.Ino, Caps: d.Cap})
	}
	return j.write()
}

// Remove deletes the journal file.
func (j *DenialJournal) Remove() error {
	if err := os.Remove(j.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// write replaces the file atomically, readable by its owner only.
func (j *DenialJournal) write() error {
	var b bytes.Buffer
	for _, e := range j.entries {
		fmt.Fprintf(&b, "%d %d %s %s\n", e.Dev, e.Ino, strings.Join(e.Caps.Names(), ","), e.Exe)
	}
	dir := filepath.Dir(j.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+DenialsName+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(b.Bytes())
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

// ReadDenials reads a denials file. It does not follow a symlink, reads at
// most 64 KiB and skips malformed lines; a missing file lists nothing.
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
	var out []Denial
	sc := bufio.NewScanner(io.LimitReader(f, maxDenialsSize))
	for sc.Scan() && len(out) < maxDenials {
		if d, ok := parseDenial(sc.Text()); ok {
			out = append(out, d)
		}
	}
	return out, sc.Err()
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
	if err1 != nil || err2 != nil || err3 != nil || ValidExe(fields[3]) != nil {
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
