package backup

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func inspectDiskPlatform(target string) (PathDiskInfo, error) {
	var info PathDiskInfo
	info.PhysicalDisk = "unknown"
	f, err := os.Open(target)
	if err != nil {
		return info, err
	}
	defer f.Close()
	var st windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st); err != nil {
		return info, err
	}
	info.Device = fmt.Sprint(st.VolumeSerialNumber)
	info.Filesystem = info.Device
	info.MountPoint = filepath.VolumeName(target) + "\\"
	p, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return info, err
	}
	var free, total uint64
	if err = windows.GetDiskFreeSpaceEx(p, &free, &total, nil); err != nil {
		return info, err
	}
	info.FreeBytes = int64(free)
	info.TotalBytes = int64(total)
	// Without admin IOCTL calls, physical disk sharing across Windows drive
	// volumes cannot be determined reliably; report "unknown" honestly.
	return info, nil
}
