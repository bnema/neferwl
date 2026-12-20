package permissions

import (
	"bytes"
	_ "embed"
	"os"
	"strings"
)

// defaultPolicy is the permissions file the packages install; a test keeps
// it equal to packaging/permissions.
//
//go:embed defaults
var defaultPolicy []byte

// DefaultRules returns the packaged permissions. The /usr/libexec lines,
// Debian's paths, are left out where /usr/libexec lacks them, as the Arch
// packages do.
func DefaultRules() (*Rules, error) {
	rs, err := ParseRules(bytes.NewReader(defaultPolicy))
	if err != nil {
		return nil, err
	}
	kept := rs.Lines[:0]
	for _, l := range rs.Lines {
		if l.IsRule() && strings.HasPrefix(l.Exe, "/usr/libexec/") {
			if _, err := os.Lstat(l.Exe); err != nil {
				continue
			}
		}
		kept = append(kept, l)
	}
	rs.Lines = kept
	return rs, nil
}
