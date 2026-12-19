package permissions

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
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
	data, err := readPolicyBytes(r)
	if err != nil {
		return nil, err
	}
	// Parse is the single validator: same errors, same line numbers.
	if _, err := parsePolicyBytes(data); err != nil {
		return nil, err
	}
	rs := &Rules{}
	sc := policyScanner(data)
	for sc.Scan() {
		raw := sc.Text()
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || line == AllowAllLine {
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
// `exe caps[ until=RFC3339Nano]`; every line ends with a newline.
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
		s += " " + untilPrefix + l.Until.Format(time.RFC3339Nano)
	}
	return s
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

// Add prunes expired grants, then merges into a permanent line or appends
// an independent timed line. On error rs is unchanged.
func (rs *Rules) Add(exe string, caps domain.Caps, dur time.Duration, now time.Time) error {
	_, err := rs.AddAll([]Grant{{Exe: exe, Caps: caps}}, dur, now)
	return err
}

// Grant is one executable and the caps AddAll gives it.
type Grant struct {
	Exe  string
	Caps domain.Caps
}

// AddAll is Add for several grants as one edit: expired grants are pruned
// once, and on error rs is unchanged. It returns, per grant, the index of
// the line now holding it.
func (rs *Rules) AddAll(grants []Grant, dur time.Duration, now time.Time) ([]int, error) {
	if dur < 0 {
		return nil, errors.New("permissions: negative duration")
	}
	var until time.Time
	if dur > 0 {
		until = now.Add(dur).UTC()
		if until.IsZero() || !until.After(now) {
			return nil, errors.New("permissions: positive duration must yield a nonzero expiry after now")
		}
	}
	next := Rules{Lines: slices.Clone(rs.Lines)}
	next.PruneExpired(now)
	at := make([]int, len(grants))
	for gi, g := range grants {
		if err := ValidExe(g.Exe); err != nil {
			return nil, err
		}
		if err := checkCaps(g.Caps); err != nil {
			return nil, err
		}
		l := Line{Exe: g.Exe, Caps: g.Caps, Until: until}
		i := -1
		if dur == 0 {
			i = slices.IndexFunc(next.Lines, func(old Line) bool { return old.Exe == g.Exe && old.Until.IsZero() })
		}
		if i >= 0 {
			l.Caps |= next.Lines[i].Caps
			next.Lines[i] = l
		} else {
			i = len(next.Lines)
			next.Lines = append(next.Lines, l)
		}
		if err := validLine(l); err != nil {
			return nil, err
		}
		if next.inputWithoutAdmin(g.Exe, now) {
			return nil, fmt.Errorf("permissions: %+q: input requires admin in the active grants", g.Exe)
		}
		at[gi] = i
	}
	rs.Lines = next.Lines
	return at, nil
}

// SetAllowAll adds or removes the allow-all line and reports whether rs
// changed.
func (rs *Rules) SetAllowAll(on bool) bool {
	i := slices.IndexFunc(rs.Lines, func(l Line) bool { return !l.IsRule() && strings.TrimSpace(l.Text) == AllowAllLine })
	switch {
	case on && i < 0:
		rs.Lines = append(rs.Lines, Line{Text: AllowAllLine})
	case !on && i >= 0:
		rs.Lines = slices.DeleteFunc(rs.Lines, func(l Line) bool { return !l.IsRule() && strings.TrimSpace(l.Text) == AllowAllLine })
	default:
		return false
	}
	return true
}

// Remove revokes caps across all lines. A zero caps removes every line for exe.
func (rs *Rules) Remove(exe string, caps domain.Caps) (bool, error) {
	return rs.RemoveAt(exe, caps, time.Now())
}

// RemoveAt is Remove with an explicit edit time.
func (rs *Rules) RemoveAt(exe string, caps domain.Caps, now time.Time) (bool, error) {
	if err := ValidExe(exe); err != nil {
		return false, err
	}
	if caps&^domain.CapsEvery != 0 {
		return false, fmt.Errorf("permissions: unknown cap bits %#x", uint16(caps&^domain.CapsEvery))
	}
	next := Rules{Lines: make([]Line, 0, len(rs.Lines))}
	changed := false
	for _, l := range rs.Lines {
		if l.Exe == exe && (caps == 0 || l.Caps&caps != 0) {
			changed = true
			if caps == 0 {
				continue
			}
			l.Caps &^= caps
			if l.Caps == 0 {
				continue
			}
		}
		next.Lines = append(next.Lines, l)
	}
	if !changed {
		return false, nil
	}
	if next.inputWithoutAdmin(exe, now) {
		return false, fmt.Errorf("permissions: %+q: removing admin would leave input; remove input too", exe)
	}
	rs.Lines = next.Lines
	return true, nil
}

func (rs *Rules) inputWithoutAdmin(exe string, now time.Time) bool {
	var caps domain.Caps
	for _, l := range rs.Lines {
		if l.Exe == exe && (l.Until.IsZero() || l.Until.After(now)) {
			caps |= l.Caps
		}
	}
	return caps&domain.CapInput != 0 && caps&domain.CapAdmin == 0
}

// PruneExpired drops expired lines unless they satisfy the parser's structural
// admin requirement for surviving input. Retained grants stay expired, and
// runtime checks still suppress input without active admin.
func (rs *Rules) PruneExpired(now time.Time) int {
	active := make(map[string]domain.Caps)
	for _, l := range rs.Lines {
		if l.IsRule() && (l.Until.IsZero() || l.Until.After(now)) {
			active[l.Exe] |= l.Caps
		}
	}
	kept := rs.Lines[:0]
	n := 0
	for _, l := range rs.Lines {
		if l.IsRule() && !l.Until.IsZero() && !now.Before(l.Until) {
			caps := active[l.Exe]
			if caps&domain.CapInput == 0 || caps&domain.CapAdmin != 0 || l.Caps&domain.CapAdmin == 0 {
				n++
				continue
			}
			// One expired admin line is sufficient for structural validation.
			active[l.Exe] |= domain.CapAdmin
		}
		kept = append(kept, l)
	}
	clear(rs.Lines[len(kept):])
	rs.Lines = kept
	return n
}

const lockName = ".permissions.lock"

// ErrCommittedNotDurable reports that the replacement is visible, but its
// persistence across a crash could not be confirmed.
type ErrCommittedNotDurable struct{ Err error }

func (e *ErrCommittedNotDurable) Error() string {
	return "permissions replaced, but the directory sync failed: " + e.Err.Error()
}
func (e *ErrCommittedNotDurable) Unwrap() error { return e.Err }

// ExpectedIdentity is the executable identity required at both edit and commit.
// Stat follows symlinks, as it does when resolving a policy rule.
type ExpectedIdentity struct {
	Path     string
	Dev, Ino uint64
}

func verifyAll(ids []ExpectedIdentity) error {
	for i := range ids {
		if err := ids[i].verify(); err != nil {
			return err
		}
	}
	return nil
}

func (id *ExpectedIdentity) verify() error {
	var st unix.Stat_t
	if err := unix.Stat(id.Path, &st); err != nil {
		return fmt.Errorf("--expect-id: cannot verify executable %+q: %w", id.Path, err)
	}
	dev := uint64(st.Dev) //nolint:unconvert // Dev is not uint64 on every arch
	if dev != id.Dev || st.Ino != id.Ino {
		return fmt.Errorf("--expect-id: executable identity mismatch for %+q: expected %d:%d, found %d:%d", id.Path, id.Dev, id.Ino, dev, st.Ino)
	}
	return nil
}

// Edit checks the whole directory chain, creates a missing final directory,
// and serializes the read–modify–replace transaction using a stable lock.
// A missing policy is empty. The replacement is mode 0644. A failure before
// rename leaves the original policy intact.
func Edit(path string, owner uint32, clock ports.Clock, expected []ExpectedIdentity, fn func(*Rules, time.Time) error) error {
	path = filepath.Clean(path)
	name := filepath.Base(path)
	if !filepath.IsAbs(path) || path == "/" || name == lockName {
		return fmt.Errorf("%q: invalid permissions file path", path)
	}
	pinned, err := openPolicyDir(path, owner, true)
	if err != nil {
		return fmt.Errorf("cannot trust permissions directory: %w; fix its ownership/mode or move the file away", err)
	}
	defer func() { _ = unix.Close(pinned) }()
	dir, err := openAt(pinned, ".", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()
	lock, err := lockPolicyDir(dir, owner)
	if err != nil {
		return fmt.Errorf("lock %s: %w", lockName, err)
	}
	defer func() { _ = unix.Close(lock) }()
	now := clock.Now()

	rs, err := readRules(dir, path, owner)
	if err != nil {
		return err
	}
	if err := verifyAll(expected); err != nil {
		return err
	}
	if err := fn(rs, now); err != nil {
		return err
	}
	rs.PruneExpired(now)
	data := rs.Bytes()
	if _, err := Parse(bytes.NewReader(data)); err != nil {
		return fmt.Errorf("invalid edited permissions: %w", err)
	}
	return writeAtomic(dir, name, owner, data, expected)
}

func lockPolicyDir(dir int, owner uint32) (int, error) {
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := openAt(dir, lockName, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err == nil {
		// With a restrictive umask the new inode might need owner access restored.
		err = unix.Fchmod(fd, 0o600)
	} else if errors.Is(err, unix.EEXIST) {
		fd, err = openAt(dir, lockName, flags, 0)
	}
	if err == nil {
		var st unix.Stat_t
		if err = unix.Fstat(fd, &st); err == nil && (st.Uid != owner || st.Mode != unix.S_IFREG|0o600) {
			err = errors.New("expected a regular owner-owned file with mode 0600")
		}
	}
	if err == nil {
		for {
			err = unix.Flock(fd, unix.LOCK_EX)
			if err != unix.EINTR {
				break
			}
		}
	}
	if err != nil && fd >= 0 {
		_ = unix.Close(fd)
	}
	return fd, err
}

func readRules(dir int, path string, owner uint32) (*Rules, error) {
	f, err := openPolicyFile(dir, path, owner)
	if errors.Is(err, fs.ErrNotExist) {
		return &Rules{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("refusing to edit untrusted permissions file: %w; fix its ownership/mode or move the file away", err)
	}
	rs, err := ParseRules(f)
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return rs, nil
}

func writeAtomic(dir int, name string, owner uint32, data []byte, expected []ExpectedIdentity) error {
	var fd int
	var tmp string
	for {
		tmp = ".permissions.tmp-" + rand.Text()
		var err error
		fd, err = openAt(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	f := os.NewFile(uintptr(fd), tmp)
	defer func() { _ = f.Close() }()
	renamed := false
	defer func() {
		if !renamed {
			_ = unix.Unlinkat(dir, tmp, 0)
		}
	}()
	if err := f.Chown(int(owner), int(owner)); err != nil {
		return err
	}
	if err := f.Chmod(fileMode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := verifyAll(expected); err != nil {
		return err
	}
	if err := unix.Renameat(dir, tmp, dir, name); err != nil {
		return err
	}
	renamed = true
	if err := unix.Fsync(dir); err != nil {
		return &ErrCommittedNotDurable{Err: err}
	}
	return nil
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
