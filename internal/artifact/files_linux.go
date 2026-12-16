package artifact

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func fileIdentity(name string) (string, uint64, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_MNT_ID, &st); err != nil {
		return "", 0, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 {
		return "", 0, fmt.Errorf("mount identity unavailable")
	}
	return fmt.Sprintf("%d:%d:%d", st.Dev_major, st.Dev_minor, st.Ino), st.Mnt_id, nil
}

func moveExclusive(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

func checkSingleLink(file *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &st); err != nil {
		return err
	}
	if st.Nlink != 1 {
		return invalid("unsafe_entry", filepath.Base(file.Name()))
	}
	return nil
}

func replaceFile(from string, parent *os.File, name string) error {
	if err := unix.Renameat(unix.AT_FDCWD, from, int(parent.Fd()), name); err != nil {
		return err
	}
	return parent.Sync()
}

func syncDirectory(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func moveEntry(parent *os.File, src, dst string) error {
	fd := int(parent.Fd())
	return unix.Renameat2(fd, src, fd, dst, unix.RENAME_NOREPLACE)
}
