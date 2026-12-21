//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package audit

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func openRegular(path string, forLock bool) (*os.File, error) {
	// Do not follow a file symlink or block on a pipe in place of the log.
	flags := unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if forLock {
		flags |= unix.O_RDWR | unix.O_CREAT
	} else {
		flags |= unix.O_RDONLY
	}
	fd, err := unix.Open(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errNotRegular
	}
	return f, nil
}

func tryFileLock(f *os.File) (func(), error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == unix.EWOULDBLOCK || err == unix.EINTR {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Closing the descriptor releases the lock. Keep the sidecar in place
	// so new contenders open the same file as existing waiters.
	return func() { _ = f.Close() }, nil
}

func privateTemp(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
}

func replaceFile(from, to string, overwrite bool) (bool, error) {
	dir, err := os.Open(filepath.Dir(to))
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if overwrite {
		if err := os.Rename(from, to); err != nil {
			return false, err
		}
	} else {
		// Initialize must not clobber a file made outside our lock.
		if err := os.Link(from, to); err != nil {
			return false, err
		}
		if err := os.Remove(from); err != nil {
			return true, err
		}
	}
	return true, dir.Sync()
}
