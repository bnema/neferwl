// Package controlallow reads the desktop control allowlist: the executables
// that may use the desktop control socket, and the caps each one holds. The
// file is /etc/neferwl/control-allow, root-owned and fixed, never read from
// the user config that a program of the same user could edit. It is separate
// from the capture allowlist and shares no format with it.
package controlallow

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bnema/neferwl/internal/domain"
)

// DefaultPath is where the allowlist lives.
const DefaultPath = "/etc/neferwl/control-allow"

// maxSize bounds what is read: a bigger file is invalid.
const maxSize = 1 << 20

// capNames maps the cap names of the file to caps.
var capNames = map[string]domain.Caps{
	"read":    domain.CapRead,
	"act":     domain.CapAct,
	"input":   domain.CapInput,
	"capture": domain.CapCapture,
	"admin":   domain.CapAdmin,
}

// Policy is an immutable grant table. The zero value grants nothing.
type Policy struct {
	grants map[string]domain.Caps
}

// Closed returns the policy that grants nothing: the file is missing,
// unreadable or invalid.
func Closed() *Policy { return &Policy{} }

// Len is the number of listed executables.
func (p *Policy) Len() int { return len(p.grants) }

func (p *Policy) equal(o *Policy) bool { return maps.Equal(p.grants, o.grants) }

// Caps returns the caps granted to the executable at path, 0 when it is not
// listed or is not an absolute path. The comparison is exact, on the cleaned
// path.
func (p *Policy) Caps(exe string) domain.Caps {
	if !filepath.IsAbs(exe) {
		return 0
	}
	return p.grants[filepath.Clean(exe)]
}

// UnsafeEntries returns, sorted, the listed paths that are missing or are
// symbolic links, stat'ed (Lstat) now in this process's namespace. Entries
// must be real paths: a symlink is followed when peers are matched, but a
// retargeted link or a missing file silently changes or voids a grant. It is
// advice for a warning; it never invalidates the policy.
func (p *Policy) UnsafeEntries() []string {
	var out []string
	for path := range p.grants {
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink != 0 {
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
//   - any other line is `<absolute exe path> <cap>[,<cap>...]`: the caps are
//     the last white-space separated field, the path is the rest, trimmed;
//   - caps are read, act, input, capture and admin;
//   - input requires admin: injected input runs the user's key binds (spawn a
//     terminal or launcher, quit the session) and types into a focused
//     terminal, so it is admin-level in practice. A line listing input
//     without admin is an error, not a silent upgrade or downgrade;
//   - an executable listed twice, an unknown or empty cap, a relative path
//     or a line without caps (a capture-allow line, `*`) is an error.
//
// An error names its line; the whole file is then invalid and the policy nil.
func Parse(r io.Reader) (*Policy, error) {
	p := &Policy{grants: map[string]domain.Caps{}}
	sc := bufio.NewScanner(io.LimitReader(r, maxSize+1))
	sc.Buffer(make([]byte, 0, 4096), maxSize+1)
	n, read := 0, 0
	for sc.Scan() {
		n++
		raw := sc.Text()
		read += len(raw) + 1
		if read > maxSize {
			return nil, &ParseError{Line: n, Text: clip(raw), Msg: "file too large"}
		}
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexAny(line, " \t")
		if i < 0 {
			return nil, &ParseError{Line: n, Text: clip(line), Msg: "want <absolute exe path> <caps>"}
		}
		path, capList := strings.TrimSpace(line[:i]), line[i+1:]
		if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || strings.HasSuffix(path, "/") {
			return nil, &ParseError{Line: n, Text: clip(line), Msg: "want an absolute executable path"}
		}
		var caps domain.Caps
		for name := range strings.SplitSeq(capList, ",") {
			c, ok := capNames[name]
			if !ok {
				return nil, &ParseError{Line: n, Text: clip(line), Msg: "unknown cap"}
			}
			caps |= c
		}
		if caps&domain.CapInput != 0 && caps&domain.CapAdmin == 0 {
			return nil, &ParseError{Line: n, Text: clip(line), Msg: "input requires admin"}
		}
		path = filepath.Clean(path)
		if _, dup := p.grants[path]; dup {
			return nil, &ParseError{Line: n, Text: clip(line), Msg: "duplicate executable"}
		}
		p.grants[path] = caps
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, &ParseError{Line: n + 1, Msg: "file too large"}
		}
		return nil, err
	}
	return p, nil
}

func clip(s string) string {
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}
