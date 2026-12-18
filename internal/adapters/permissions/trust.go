package permissions

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openPolicyDir checks and pins every component, without resolving any symlinks.
// A sticky writable directory is allowed: the checked owner of the next
// component (or policy file) prevents other users from replacing it.
func openPolicyDir(path string, owner uint32, create bool) (int, error) {
	const flags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, err
	}
	dir := filepath.Dir(path)
	current := "/"
	for {
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		switch {
		case err != nil:
		case st.Uid != 0 && st.Uid != owner:
			err = fmt.Errorf("owned by uid %d, want root", st.Uid)
		case st.Mode&0o022 != 0 && st.Mode&unix.S_ISVTX == 0:
			err = fmt.Errorf("writable by group or others (mode %04o)", st.Mode&0o7777)
		}
		if err != nil {
			_ = unix.Close(fd)
			return -1, &fs.PathError{Op: "check directory", Path: current, Err: err}
		}
		if current == dir {
			return fd, nil
		}
		rest := strings.TrimPrefix(strings.TrimPrefix(dir, current), "/")
		name, _, more := strings.Cut(rest, "/")
		next, err := unix.Openat(fd, name, flags, 0)
		if errors.Is(err, unix.ENOENT) && create && !more {
			// Only the final directory may be created. A concurrent creator may
			// win; either way, check the directory actually opened below.
			if mkErr := unix.Mkdirat(fd, name, 0o755); mkErr == nil || errors.Is(mkErr, unix.EEXIST) {
				next, err = unix.Openat(fd, name, flags, 0)
			} else {
				err = mkErr
			}
		}
		_ = unix.Close(fd)
		current = filepath.Join(current, name)
		if err != nil {
			if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
				err = fmt.Errorf("not a real directory (symbolic link?): %w", err)
			}
			return -1, &fs.PathError{Op: "open directory", Path: current, Err: err}
		}
		fd = next
	}
}

func openPolicyFile(dir int, path string, owner uint32) (*os.File, error) {
	fd, err := openAt(dir, filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			err = fmt.Errorf("is a symbolic link: %w", err)
		}
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	switch {
	case err != nil:
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		err = errors.New("not a regular file")
	case st.Uid != owner:
		err = fmt.Errorf("owned by uid %d, want %d", st.Uid, owner)
	case st.Mode&0o022 != 0:
		err = fmt.Errorf("writable by group or others (mode %04o)", st.Mode&0o7777)
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "check file", Path: path, Err: err}
	}
	_ = unix.SetNonblock(fd, false)
	return os.NewFile(uintptr(fd), path), nil
}

func openAt(dir int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dir, name, flags, mode)
		if err != unix.EINTR {
			return fd, err
		}
	}
}
