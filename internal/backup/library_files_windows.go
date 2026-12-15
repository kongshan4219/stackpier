package backup

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func inspectVolume(dir string) (volumeInfo, error) {
	var v volumeInfo
	f, err := os.Open(dir)
	if err != nil {
		return v, err
	}
	defer f.Close()
	var st windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st); err != nil {
		return v, err
	}
	if st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return v, os.ErrInvalid
	}
	v.Identity = fmt.Sprintf("%d:%d:%d", st.VolumeSerialNumber, st.FileIndexHigh, st.FileIndexLow)
	v.Device = fmt.Sprint(st.VolumeSerialNumber)
	v.Filesystem = v.Device
	v.Mount = filepath.VolumeName(dir) + "\\"
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return v, err
	}
	var free uint64
	if err = windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return v, err
	}
	v.Free = int64(free)
	return v, nil
}

func singlePrivateLink(f *os.File) bool {
	var st windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st) == nil && st.NumberOfLinks == 1 && st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func movePrivate(from, to string) error {
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH)
}

func syncPrivateDir(string) error { return nil }
func samePrivateMount(dir, name string) bool {
	return filepath.VolumeName(dir) == filepath.VolumeName(name)
}

func removePrivateTree(root, rel string) error {
	base, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer base.Close()
	return base.RemoveAll(rel)
}
