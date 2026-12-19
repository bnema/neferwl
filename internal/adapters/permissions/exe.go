package permissions

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
)

// ValidExe checks whether path can be represented as an executable in the
// permissions file. It does not consult the filesystem.
func ValidExe(path string) error {
	if strings.Contains(path, "*") {
		return errors.New("wildcard not allowed in executable path")
	}
	if !filepath.IsAbs(path) || strings.HasSuffix(path, "/") || filepath.Clean(path) != path ||
		strings.TrimSpace(path) != path || strings.ContainsFunc(path, unicode.IsControl) {
		return errors.New("want a clean absolute executable path")
	}
	return nil
}

// Trust is an assessment of who can modify the resolved executable path.
type Trust int

const (
	TrustTrusted Trust = iota
	TrustReplaceable
	TrustMissing
	TrustUnverifiable
)

// ExeTrust resolves symlinks and checks the real executable and all its
// ancestors. This is diagnostic only: the filesystem may change afterwards.
// A sticky writable directory is allowed if the checked child is root-owned.
func ExeTrust(path string) (Trust, string) {
	return ExeTrustOwnedBy(path, 0)
}

// ExeTrustOwnedBy checks executable trust against owner instead of root.
func ExeTrustOwnedBy(path string, owner uint32) (Trust, string) {
	if err := ValidExe(path); err != nil {
		return TrustUnverifiable, "unverifiable: " + err.Error()
	}
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return TrustMissing, "missing, no program holds its permissions"
	}
	if err != nil {
		return TrustUnverifiable, fmt.Sprintf("unverifiable: %v", err)
	}
	var reason string
	for p := real; ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return TrustUnverifiable, fmt.Sprintf("unverifiable: %v", err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || (p == real && !fi.Mode().IsRegular()) || (p != real && !fi.IsDir()) {
			return TrustUnverifiable, fmt.Sprintf("unverifiable: %s is not a regular executable or its containing directory", p)
		}
		if reason == "" {
			switch {
			case st.Uid != owner:
				reason = fmt.Sprintf("%s is owned by uid %d: any program running as that user can replace it", p, st.Uid)
			case fi.Mode().Perm()&0o022 != 0 && (!fi.IsDir() || fi.Mode()&fs.ModeSticky == 0):
				reason = fmt.Sprintf("%s is writable by group or others (mode %04o): any program running as such a user can replace it", p, fi.Mode().Perm())
			}
		}
		if p == "/" {
			break
		}
	}
	if reason != "" {
		return TrustReplaceable, reason
	}
	return TrustTrusted, ""
}
