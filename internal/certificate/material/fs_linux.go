package material

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func openData(path string) (*os.File, error) {
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &how)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func ensureData(path string) error {
	f, err := openData(path)
	if err == nil {
		return f.Close()
	}
	if !os.IsNotExist(err) || path == "/" {
		return err
	}
	parent := filepath.Dir(path)
	if err = ensureData(parent); err != nil {
		return err
	}
	f, err = openData(parent)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Mkdirat(int(f.Fd()), filepath.Base(path), 0700)
}

func snapshotOwner(f *os.File) (owner, error) {
	var st unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &st)
	return owner{int(st.Uid), int(st.Gid)}, err
}

func identity(f *os.File, mode os.FileMode, base bool, who owner) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	if mode.IsDir() {
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return "", ErrConflict
		}
	} else if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return "", ErrConflict
	}
	if !base && (st.Mode&07777 != uint32(mode.Perm()) || int(st.Uid) != who.uid || int(st.Gid) != who.gid) {
		return "", ErrConflict
	}
	return fmt.Sprintf("%x/%x", st.Dev, st.Ino), nil
}

func (d *directory) open(name string, flags int, isDir bool) (*os.File, error) {
	how := unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOFOLLOW), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV}
	if isDir {
		how.Flags |= unix.O_DIRECTORY
	}
	if flags&os.O_CREATE != 0 {
		how.Mode = 0600
	}
	fd, err := unix.Openat2(int(d.Fd()), name, &how)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (d *directory) sync() error             { return d.Sync() }
func (d *directory) mkdir(name string) error { return unix.Mkdirat(int(d.Fd()), name, 0700) }
func (d *directory) unlink(name string, dir bool) error {
	flags := 0
	if dir {
		flags = unix.AT_REMOVEDIR
	}
	return unix.Unlinkat(int(d.Fd()), name, flags)
}

func switchDir(from *directory, src string, to *directory, dst string, exchange bool) error {
	flags := uint(unix.RENAME_NOREPLACE)
	if exchange {
		flags = unix.RENAME_EXCHANGE
	}
	return unix.Renameat2(int(from.Fd()), src, int(to.Fd()), dst, flags)
}

func renameKey(d *directory, from, to string) error {
	return switchDir(d, from, d, to, false)
}
