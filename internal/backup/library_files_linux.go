package backup

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func inspectVolume(dir string) (volumeInfo, error) {
	var v volumeInfo
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, dir, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_MNT_ID|unix.STATX_MODE, &st); err != nil {
		return v, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0077 != 0 {
		return v, os.ErrPermission
	}
	v.Filesystem = fmt.Sprintf("%d:%d", st.Dev_major, st.Dev_minor)
	v.Identity = fmt.Sprintf("%s:%d", v.Filesystem, st.Ino)
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return v, err
	}
	for _, line := range strings.Split(string(info), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 || fields[0] != strconv.FormatUint(st.Mnt_id, 10) {
			continue
		}
		decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
		v.Device = decode.Replace(fields[len(fields)-2])
		v.Mount = decode.Replace(fields[4])
		break
	}
	if v.Mount == "" {
		return v, os.ErrInvalid
	}
	var stat unix.Statfs_t
	if err = unix.Statfs(dir, &stat); err != nil {
		return v, err
	}
	if stat.Flags&unix.ST_RDONLY != 0 {
		return v, os.ErrPermission
	}
	v.Free = int64(stat.Bavail) * int64(stat.Bsize)
	return v, nil
}

func singlePrivateLink(f *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Nlink == 1 && st.Mode&0077 == 0
}

func movePrivate(from, to string) error {
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	if err := syncPrivateDir(filepath.Dir(to)); err != nil {
		return err
	}
	return syncPrivateDir(filepath.Dir(from))
}

func syncPrivateDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func privateMount(fd int, name string) (uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(fd, name, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st); err != nil {
		return 0, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, os.ErrInvalid
	}
	return st.Mnt_id, nil
}

func samePrivateMount(dir, name string) bool {
	a, err := privateMount(unix.AT_FDCWD, dir)
	if err != nil {
		return false
	}
	b, err := privateMount(unix.AT_FDCWD, name)
	return err == nil && a == b
}

// RemoveAll does not stop at a bind mount, including a bind with the same
// st_dev. Open and check each directory handle before reading any children.
func removePrivateTree(root, rel string) error {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open(root, flags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	mount, err := privateMount(fd, "")
	if err != nil {
		return err
	}
	var remove func(int, string) error
	remove = func(parent int, rel string) error {
		part, rest, more := strings.Cut(rel, "/")
		child, err := unix.Openat(parent, part, flags, 0)
		if err == unix.ENOENT {
			return nil
		}
		if err == unix.ENOTDIR && !more {
			return unix.Unlinkat(parent, part, 0)
		}
		if err != nil {
			return err
		}
		dir := os.NewFile(uintptr(child), part)
		defer dir.Close()
		if id, e := privateMount(child, ""); e != nil || id != mount {
			return unavailableLibrary("mount_changed")
		}
		if more {
			return remove(child, rest)
		}
		for {
			names, err := dir.Readdirnames(128)
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			for _, name := range names {
				if err = remove(child, name); err != nil {
					return err
				}
			}
		}
		return unix.Unlinkat(parent, part, unix.AT_REMOVEDIR)
	}
	return remove(fd, rel)
}
