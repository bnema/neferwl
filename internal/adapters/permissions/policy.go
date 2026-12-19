// Package permissions reads the permissions file: the executables that hold
// privileged caps (control socket and privileged Wayland protocols), each
// grant optionally limited in time. The file is /etc/neferwl/permissions,
// root-owned and fixed, never read from the user config that a program of
// the same user could edit.
package permissions

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bnema/neferwl/internal/domain"
)

// maxSize bounds what is read: a bigger file is invalid.
const maxSize = 1 << 20

// AllowAllLine is the line that grants every cap to every executable.
const AllowAllLine = "allow-all"

// untilPrefix starts the optional expiry field of a line.
const untilPrefix = "until="

// rule is the grant of one executable.
type rule struct {
	caps  domain.Caps
	until time.Time // zero: permanent
}

// Policy is an immutable grant table. A nil or zero Policy grants nothing.
type Policy struct {
	rules map[string][]rule
	// allowAll grants every cap to every identified executable.
	allowAll bool
}

// AllowAll reports whether the file holds the allow-all line.
func (p *Policy) AllowAll() bool { return p != nil && p.allowAll }

// Entry is one rule of a policy, as listed to a user. A zero Until means the
// grant is permanent.
type Entry struct {
	Exe   string
	Caps  domain.Caps
	Until time.Time
}

// active reports whether r still grants at now.
func (r rule) active(now time.Time) bool {
	return r.until.IsZero() || now.Before(r.until)
}

// Caps returns the caps granted to the peer running exe with identity
// (dev, ino) at now; 0 when the executable is not listed, the grant has
// expired, the identity is zero or the listed file is not the peer's file.
// exe is text in the peer's own mount namespace, so the listed path is
// stat'ed here, in the caller's namespace, on every call, and must have the
// peer's device and inode. Nothing is cached.
func (p *Policy) Caps(exe string, dev, ino uint64, now time.Time) domain.Caps {
	caps, _ := p.CapsUntil(exe, dev, ino, now)
	return caps
}

// CapsUntil returns the active caps and the earliest expiry of an active
// line granting any of those caps. A zero expiry means none expires.
func (p *Policy) CapsUntil(exe string, dev, ino uint64, now time.Time) (domain.Caps, time.Time) {
	caps, until, _ := p.Match(exe, dev, ino, now)
	return caps, until
}

// Match returns the active caps and earliest expiry as in CapsUntil, plus
// whether exe is listed and its current device and inode match the peer.
// A match can hold no caps when its grant has expired.
func (p *Policy) Match(exe string, dev, ino uint64, now time.Time) (domain.Caps, time.Time, bool) {
	if p == nil || !filepath.IsAbs(exe) || (dev == 0 && ino == 0) {
		return 0, time.Time{}, false
	}
	if p.allowAll {
		return domain.CapsEvery, time.Time{}, true
	}
	path := filepath.Clean(exe)
	lines := p.rules[path]
	if len(lines) == 0 {
		return 0, time.Time{}, false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, time.Time{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || uint64(st.Dev) != dev || st.Ino != ino { //nolint:unconvert // Dev is not uint64 on every arch
		return 0, time.Time{}, false
	}
	var caps domain.Caps
	for _, r := range lines {
		if r.active(now) {
			caps |= r.caps
		}
	}
	if caps&domain.CapAdmin == 0 {
		caps &^= domain.CapInput
	}
	var next time.Time
	for _, r := range lines {
		if r.caps&caps != 0 && r.until.After(now) && !r.until.IsZero() && (next.IsZero() || r.until.Before(next)) {
			next = r.until
		}
	}
	return caps, next, true
}

// Allows reports whether the peer running exe with identity (dev, ino) holds
// every cap of c at now, with the checks of Caps. An empty c refuses.
func (p *Policy) Allows(exe string, dev, ino uint64, c domain.Caps, now time.Time) bool {
	return c != 0 && p.Caps(exe, dev, ino, now)&c == c
}

// Listed reports whether exe is listed, expired or not, without any identity
// check.
func (p *Policy) Listed(exe string) bool {
	if p == nil || !filepath.IsAbs(exe) {
		return false
	}
	if p.allowAll {
		return true
	}
	_, ok := p.rules[filepath.Clean(exe)]
	return ok
}

// NextExpiry returns the earliest expiry strictly after now, and false when
// no grant expires after now.
func (p *Policy) NextExpiry(now time.Time) (time.Time, bool) {
	var next time.Time
	if p == nil {
		return next, false
	}
	for _, lines := range p.rules {
		for _, r := range lines {
			if r.until.IsZero() || !r.until.After(now) {
				continue
			}
			if next.IsZero() || r.until.Before(next) {
				next = r.until
			}
		}
	}
	return next, !next.IsZero()
}

// Entries returns every rule, expired ones included, sorted by executable.
func (p *Policy) Entries() []Entry {
	if p == nil {
		return nil
	}
	out := make([]Entry, 0, len(p.rules))
	for exe, lines := range p.rules {
		for _, r := range lines {
			out = append(out, Entry{Exe: exe, Caps: r.caps, Until: r.until})
		}
	}
	slices.SortStableFunc(out, func(a, b Entry) int { return strings.Compare(a.Exe, b.Exe) })
	return out
}

// UnsafeEntries returns, sorted, the listed paths that are symbolic links,
// stat'ed (Lstat) now in this process's namespace: a retargeted link
// silently changes a grant. Missing files are not returned; the caller may
// log them separately. It is advice for a warning; it never invalidates the
// policy.
func (p *Policy) UnsafeEntries() []string {
	if p == nil {
		return nil
	}
	var out []string
	for path := range p.rules {
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// ParseError names the offending line of an invalid file.
type ParseError struct {
	Line int
	Text string
	Msg  string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("line %d: %s: %q", e.Line, e.Msg, e.Text)
}

// Parse reads the file format:
//
//   - blank lines and lines starting with `#` are ignored;
//   - the line `allow-all` grants every cap to every identified executable;
//   - any other line is `<absolute exe path> <cap>[,<cap>...] [until=<RFC3339Nano>]`,
//     tokenised from the end: an optional last white-space separated field
//     starting with `until=`, then the caps field; the path is the rest,
//     trimmed, and may contain spaces;
//   - input requires admin on at least one line for the same executable;
//   - a relative, unclean or `/`-terminated path, a control character in the
//     path, `*` anywhere in the path or caps, an unknown or empty cap, a bad
//     until, or a line without caps is an error.
//
// An expired line is valid and grants nothing. An error names its line; the
// whole file is then invalid and the policy nil.
func Parse(r io.Reader) (*Policy, error) {
	data, err := readPolicyBytes(r)
	if err != nil {
		return nil, err
	}
	return parsePolicyBytes(data)
}

func readPolicyBytes(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSize {
		return nil, &ParseError{Line: bytes.Count(data[:maxSize], []byte{'\n'}) + 1, Msg: "file too large"}
	}
	return data, nil
}

func policyScanner(data []byte) *bufio.Scanner {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), maxSize+1)
	return sc
}

// parsePolicyBytes parses data already bounded by readPolicyBytes.
func parsePolicyBytes(data []byte) (*Policy, error) {
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return nil, &ParseError{Line: bytes.Count(data, []byte{'\n'}) + 1, Msg: "file must end with a newline"}
	}
	p := &Policy{rules: map[string][]rule{}}
	sc := policyScanner(data)
	n := 0
	firstInput := map[string]int{}
	allCaps := map[string]domain.Caps{}
	for sc.Scan() {
		n++
		raw := sc.Text()
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == AllowAllLine {
			p.allowAll = true
			continue
		}
		path, ru, msg := parseLine(line)
		if msg != "" {
			return nil, &ParseError{Line: n, Text: clip(line), Msg: msg}
		}
		if ru.caps&domain.CapInput != 0 && firstInput[path] == 0 {
			firstInput[path] = n
		}
		allCaps[path] |= ru.caps
		p.rules[path] = append(p.rules[path], ru)
	}
	var firstBad int
	var badPath string
	for path, line := range firstInput {
		if allCaps[path]&domain.CapAdmin == 0 && (firstBad == 0 || line < firstBad) {
			firstBad, badPath = line, path
		}
	}
	if firstBad != 0 {
		return nil, &ParseError{Line: firstBad, Text: clip(badPath), Msg: "cap input requires admin"}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return p, nil
}

// parseLine parses one trimmed, non-comment line. A non-empty msg describes
// why the line is invalid.
func parseLine(line string) (path string, r rule, msg string) {
	rest, last, ok := cutLast(line)
	if !ok {
		return "", rule{}, "want <absolute exe path> <caps> [until=<RFC3339Nano>]"
	}
	if v, isUntil := strings.CutPrefix(last, untilPrefix); isUntil {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return "", rule{}, "bad until, want RFC3339Nano"
		}
		if t.IsZero() {
			return "", rule{}, "until must not be the zero instant"
		}
		r.until = t
		if rest, last, ok = cutLast(rest); !ok {
			return "", rule{}, "want <absolute exe path> <caps> [until=<RFC3339Nano>]"
		}
	}
	path = rest
	if err := ValidExe(path); err != nil {
		return "", rule{}, err.Error()
	}
	if strings.Contains(last, "*") {
		return "", rule{}, "wildcard not allowed"
	}
	// Parse the line's cap names independently of the input/admin dependency.
	caps, err := domain.ParseCaps(last + ",admin")
	if err != nil {
		return "", rule{}, err.Error()
	}
	if !slices.ContainsFunc(strings.Split(last, ","), func(s string) bool { return strings.TrimSpace(s) == "admin" }) {
		caps &^= domain.CapAdmin
	}
	r.caps = caps
	return path, r, ""
}

// cutLast splits s at its last white space into the trimmed rest and the
// last field; ok is false when s has a single field.
func cutLast(s string) (rest, last string, ok bool) {
	i := strings.LastIndexAny(s, " \t")
	if i < 0 {
		return "", "", false
	}
	rest = strings.TrimSpace(s[:i])
	if rest == "" {
		return "", "", false
	}
	return rest, s[i+1:], true
}

func clip(s string) string {
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}
