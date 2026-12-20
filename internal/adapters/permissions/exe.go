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

// CanonicalTrust checks path itself, from / down, without following any
// symlink: every component must be a real directory (the last a regular
// file) owned by owner and not writable by group or others, a sticky
// directory excepted. The walk is top-down, so each component is checked
// inside a directory already known to be one only owner can change: the
// verdict cannot be split between two filesystem states.
func CanonicalTrust(path string, owner uint32) (Trust, string) {
	if err := ValidExe(path); err != nil {
		return TrustUnverifiable, "unverifiable: " + err.Error()
	}
	p := "/"
	parts := strings.Split(path[1:], "/")
	for i := -1; i < len(parts); i++ {
		if i >= 0 {
			p = filepath.Join(p, parts[i])
		}
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return TrustMissing, "missing, no program holds its permissions"
		}
		if err != nil {
			return TrustUnverifiable, fmt.Sprintf("unverifiable: %v", err)
		}
		last := i == len(parts)-1
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			return TrustUnverifiable, p + " is a symbolic link: the path is not its canonical file"
		case last && !fi.Mode().IsRegular(), !last && !fi.IsDir():
			return TrustUnverifiable, "unverifiable: " + p + " is not a regular executable or its containing directory"
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		switch {
		case !ok:
			return TrustUnverifiable, "unverifiable: " + p + " has no owner"
		case st.Uid != owner:
			return TrustReplaceable, fmt.Sprintf("%s is owned by uid %d: any program running as that user can replace it", p, st.Uid)
		case fi.Mode().Perm()&0o022 != 0 && (!fi.IsDir() || fi.Mode()&fs.ModeSticky == 0):
			return TrustReplaceable, fmt.Sprintf("%s is writable by group or others (mode %04o): any program running as such a user can replace it", p, fi.Mode().Perm())
		}
	}
	return TrustTrusted, ""
}

// TrustedHelper reports whether path is a root-owned executable that only
// root can replace: every component, including symlinks and their target
// chains. Linux symlink permission bits are not meaningful; ownership and
// the containing directory's permissions protect the link itself.
func TrustedHelper(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	dir := "/"
	info, err := os.Lstat(dir)
	if err != nil || !rootOwned(info) || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	parts := strings.Split(path[1:], "/")
	links := 0
	for len(parts) != 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, part)
		info, err := os.Lstat(next)
		if err != nil || !rootOwned(info) {
			return false
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			links++
			if links > 40 {
				return false
			}
			target, err := os.Readlink(next)
			if err != nil {
				return false
			}
			if filepath.IsAbs(target) {
				dir = "/"
			}
			parts = append(strings.Split(target, "/"), parts...)
			continue
		}
		if info.Mode().Perm()&0o022 != 0 {
			return false
		}
		if len(parts) == 0 {
			return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
		}
		if !info.IsDir() {
			return false
		}
		dir = next
	}
	return false
}

func rootOwned(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}
