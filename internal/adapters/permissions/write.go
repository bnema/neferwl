package permissions

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"golang.org/x/sys/unix"
)

// fileMode is the mode of a written permissions file.
const fileMode fs.FileMode = 0o644

// Line is one line of a permissions file as edited. A comment or blank line
// has an empty Exe and keeps its Text verbatim; a rule line has Exe and Caps
// set, and a zero Until when permanent.
type Line struct {
	Text  string
	Exe   string
	Caps  domain.Caps
	Until time.Time
}

// IsRule reports whether l is a rule line.
func (l Line) IsRule() bool { return l.Exe != "" }

// Rules is an editable permissions file: every line in order, comments and
// blank lines kept as they were.
type Rules struct {
	Lines []Line
}

// ParseRules reads the file format of Parse, keeping comments, blank lines
// and order. It rejects exactly what Parse rejects.
func ParseRules(r io.Reader) (*Rules, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSize+1))
	if err != nil {
		return nil, err
	}
	// Parse is the single validator: same errors, same line numbers.
	if _, err := Parse(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	rs := &Rules{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), maxSize+1)
	for sc.Scan() {
		raw := sc.Text()
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			rs.Lines = append(rs.Lines, Line{Text: raw})
			continue
		}
		path, ru, msg := parseLine(line)
		if msg != "" { // unreachable: Parse accepted the file
			return nil, fmt.Errorf("permissions: %s: %q", msg, clip(line))
		}
		rs.Lines = append(rs.Lines, Line{Exe: path, Caps: ru.caps, Until: ru.until})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return rs, nil
}

// Bytes serialises rs. Rule lines are written canonically as
// `exe caps[ until=RFC3339]`; every line ends with a newline.
func (rs *Rules) Bytes() []byte {
	var b bytes.Buffer
	for _, l := range rs.Lines {
		if l.IsRule() {
			b.WriteString(formatRule(l))
		} else {
			b.WriteString(l.Text)
		}
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func formatRule(l Line) string {
	s := l.Exe + " " + strings.Join(l.Caps.Names(), ",")
	if !l.Until.IsZero() {
		s += " " + untilPrefix + l.Until.Format(time.RFC3339)
	}
	return s
}

// find returns the index of the rule line of exe, or -1.
func (rs *Rules) find(exe string) int {
	for i, l := range rs.Lines {
		if l.IsRule() && l.Exe == exe {
			return i
		}
	}
	return -1
}

// checkExe rejects a path the file format would not accept as is.
func checkExe(exe string) error {
	if exe == "" || !filepath.IsAbs(exe) || strings.HasSuffix(exe, "/") || hasControl(exe) ||
		strings.Contains(exe, "*") || filepath.Clean(exe) != exe || strings.TrimSpace(exe) != exe {
		return fmt.Errorf("permissions: %q is not a clean absolute executable path", exe)
	}
	return nil
}

// checkCaps rejects an empty set or unknown bits.
func checkCaps(c domain.Caps) error {
	if c == 0 {
		return errors.New("permissions: no caps given")
	}
	if c&^domain.CapsEvery != 0 {
		return fmt.Errorf("permissions: unknown cap bits %#x", uint16(c&^domain.CapsEvery))
	}
	return nil
}

// validLine checks that l serialises to a line Parse reads back unchanged.
func validLine(l Line) error {
	path, ru, msg := parseLine(formatRule(l))
	if msg != "" {
		return fmt.Errorf("permissions: %s", msg)
	}
	if path != l.Exe || ru.caps != l.Caps || !ru.until.Equal(l.Until) {
		return fmt.Errorf("permissions: %q does not round-trip", formatRule(l))
	}
	return nil
}

// Add grants caps to exe, as a union with an existing line, or as a new line
// appended at the end. dur == 0 makes the line permanent. dur > 0 never
// shortens a grant: a permanent line stays permanent, a timed line keeps the
// later of its expiry and now+dur, and a new line expires at now+dur. now+dur
// is truncated to the second. The resulting line must be valid (input requires
// admin); on error rs is unchanged.
func (rs *Rules) Add(exe string, caps domain.Caps, dur time.Duration, now time.Time) error {
	if err := checkExe(exe); err != nil {
		return err
	}
	if err := checkCaps(caps); err != nil {
		return err
	}
	if dur < 0 {
		return errors.New("permissions: negative duration")
	}
	i := rs.find(exe)
	l := Line{Exe: exe}
	if i >= 0 {
		l = rs.Lines[i]
	}
	permanent := i >= 0 && l.Until.IsZero()
	l.Caps |= caps
	switch {
	case dur == 0:
		l.Until = time.Time{}
	case !permanent:
		if until := now.Add(dur).UTC().Truncate(time.Second); until.After(l.Until) {
			l.Until = until
		}
	}
	if err := validLine(l); err != nil {
		return err
	}
	if i >= 0 {
		rs.Lines[i] = l
	} else {
		rs.Lines = append(rs.Lines, l)
	}
	return nil
}

// Remove revokes caps from exe; caps == 0 removes the whole line, as does
// removing its last cap. Removing admin while input stays is an error. It
// reports whether rs changed; on error rs is unchanged.
func (rs *Rules) Remove(exe string, caps domain.Caps) (bool, error) {
	if err := checkExe(exe); err != nil {
		return false, err
	}
	if caps&^domain.CapsEvery != 0 {
		return false, fmt.Errorf("permissions: unknown cap bits %#x", uint16(caps&^domain.CapsEvery))
	}
	i := rs.find(exe)
	if i < 0 {
		return false, nil
	}
	l := rs.Lines[i]
	if caps == 0 || l.Caps&^caps == 0 {
		rs.Lines = append(rs.Lines[:i], rs.Lines[i+1:]...)
		return true, nil
	}
	if l.Caps&caps == 0 {
		return false, nil
	}
	l.Caps &^= caps
	if l.Caps&domain.CapInput != 0 && l.Caps&domain.CapAdmin == 0 {
		return false, errors.New("permissions: removing admin would leave input; remove input too")
	}
	if err := validLine(l); err != nil {
		return false, err
	}
	rs.Lines[i] = l
	return true, nil
}

// PruneExpired drops the rule lines expired at now and returns how many.
func (rs *Rules) PruneExpired(now time.Time) int {
	kept := rs.Lines[:0]
	n := 0
	for _, l := range rs.Lines {
		if l.IsRule() && !l.Until.IsZero() && !now.Before(l.Until) {
			n++
			continue
		}
		kept = append(kept, l)
	}
	clear(rs.Lines[len(kept):])
	rs.Lines = kept
	return n
}

// Edit reads the permissions file at path (a missing file is empty), applies
// fn, prunes the lines expired at now and atomically replaces the file: a
// new temporary file in the same directory, mode 0644, owned by
// owner:owner, synced, renamed over path, then the directory is synced.
// Production passes owner 0; tests pass their own uid. path and its
// directory must not be symbolic links, and an existing file must be a
// regular, valid permissions file. On any error the original file is left
// untouched and the temporary file removed.
func Edit(path string, owner uint32, now time.Time, fn func(*Rules) error) error {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s: path is not absolute", path)
	}
	dir := filepath.Dir(path)
	if err := notSymlink(dir, true); err != nil {
		return err
	}
	rs, err := readRules(path)
	if err != nil {
		return err
	}
	if err := fn(rs); err != nil {
		return err
	}
	rs.PruneExpired(now)
	return writeAtomic(path, dir, owner, rs.Bytes())
}

// notSymlink checks that p is not a symbolic link and, when wantDir, that it
// is a directory.
func notSymlink(p string, wantDir bool) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s: is a symbolic link", p)
	}
	if wantDir && !fi.IsDir() {
		return fmt.Errorf("%s: not a directory", p)
	}
	return nil
}

// readRules reads path without following a symlink; a missing file gives
// empty rules.
func readRules(path string) (*Rules, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return &Rules{}, nil
	}
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("%s: is a symbolic link", path)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	rs, err := ParseRules(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return rs, nil
}

// writeAtomic replaces path with data through a temporary file in dir.
func writeAtomic(path, dir string, owner uint32, data []byte) (err error) {
	// CreateTemp opens with O_CREATE|O_EXCL under a fresh random name.
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if err != nil && !renamed {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = f.Chmod(fileMode); err != nil {
		return err
	}
	if err = f.Chown(int(owner), int(owner)); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	renamed = true
	// The file is replaced; a failed directory sync only weakens durability.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// String returns the line as Bytes writes it, without the newline.
func (l Line) String() string {
	if l.IsRule() {
		return formatRule(l)
	}
	return l.Text
}

// Load reads the permissions file at path with the trust checks of the
// compositor: owner (0 in production) must own the file, which nobody else
// may write, and every directory down to it must be safe. A missing file
// gives an error wrapping fs.ErrNotExist, an invalid one a *ParseError.
func Load(path string, owner uint32) (*Policy, error) {
	return load(path, owner)
}
