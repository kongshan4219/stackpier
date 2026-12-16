package material

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func identity(f *os.File, mode os.FileMode, _ bool, _ owner) (string, error) {
	var i windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &i); err != nil {
		return "", err
	}
	if i.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (!mode.IsDir() && i.NumberOfLinks != 1) {
		return "", ErrConflict
	}
	return fmt.Sprintf("%x/%x/%x", i.VolumeSerialNumber, i.FileIndexHigh, i.FileIndexLow), nil
}
