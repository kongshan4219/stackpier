package artifact

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func fileIdentity(name string) (string, uint64, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	var st windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st); err != nil {
		return "", 0, err
	}
	if st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", 0, os.ErrInvalid
	}
	return fmt.Sprintf("%d:%d:%d", st.VolumeSerialNumber, st.FileIndexHigh, st.FileIndexLow), uint64(st.VolumeSerialNumber), nil
}
func moveExclusive(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

func moveFile(from, to string, flags uint32) error {
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(a, b, flags)
}

// Directories do not support FlushFileBuffers. Moves request write-through.
func syncDirectory(string) error { return nil }

func checkSingleLink(file *os.File) error {
	var st windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &st); err != nil {
		return err
	}
	if st.NumberOfLinks != 1 {
		return invalid("unsafe_entry", filepath.Base(file.Name()))
	}
	return nil
}

func replaceFile(from string, parent *os.File, name string) error {
	return moveFile(from, filepath.Join(parent.Name(), name), windows.MOVEFILE_WRITE_THROUGH|windows.MOVEFILE_REPLACE_EXISTING)
}

func moveEntry(parent *os.File, src, dst string) error {
	if !filepath.IsAbs(src) {
		src = filepath.Join(parent.Name(), src)
	}
	if !filepath.IsAbs(dst) {
		dst = filepath.Join(parent.Name(), dst)
	}
	return moveExclusive(src, dst)
}
