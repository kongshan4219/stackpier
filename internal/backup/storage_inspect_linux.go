package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func inspectDiskPlatform(target string) (PathDiskInfo, error) {
	var info PathDiskInfo
	info.PhysicalDisk = "unknown"
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, target, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_MNT_ID|unix.STATX_MODE, &st); err != nil {
		return info, err
	}
	info.Filesystem = fmt.Sprintf("%d:%d", st.Dev_major, st.Dev_minor)
	if st.Mask&unix.STATX_MNT_ID != 0 {
		if raw, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
			mntID := strconv.FormatUint(st.Mnt_id, 10)
			decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
			for _, line := range strings.Split(string(raw), "\n") {
				fields := strings.Fields(line)
				if len(fields) < 9 || fields[0] != mntID {
					continue
				}
				// mountinfo has optional fields before the separator.
				for i := 6; i+3 < len(fields); i++ {
					if fields[i] == "-" {
						info.FilesystemType = fields[i+1]
						info.Device = decode.Replace(fields[i+2])
						info.MountPoint = decode.Replace(fields[4])
						break
					}
				}
				break
			}
		}
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(target, &stat); err != nil {
		return info, err
	}
	info.FreeBytes = int64(stat.Bavail) * int64(stat.Bsize)
	info.TotalBytes = int64(stat.Blocks) * int64(stat.Bsize)
	if disk := resolvePhysicalDiskLinux(st.Dev_major, st.Dev_minor); disk != "" {
		info.PhysicalDisk = disk
	}
	return info, nil
}

// resolvePhysicalDiskLinux traces /sys/dev/block/<major>:<minor> to its parent
// physical block device when available. Virtual/overlay/tmpfs/unresolvable
// devices return "" so the caller reports "unknown".
func resolvePhysicalDiskLinux(major, minor uint32) string {
	if major == 0 {
		return ""
	}
	link, err := os.Readlink(fmt.Sprintf("/sys/dev/block/%d:%d", major, minor))
	if err != nil {
		return ""
	}
	abs := filepath.Clean(filepath.Join("/sys/dev/block", link))
	// If this is a partition, step up one level when parent has a "dev" file.
	if _, err := os.Stat(filepath.Join(abs, "partition")); err == nil {
		parent := filepath.Dir(abs)
		if _, pErr := os.Stat(filepath.Join(parent, "dev")); pErr == nil {
			abs = parent
		}
	}
	// If device-mapper/md has a single underlying slave, follow it once.
	if slaves, err := os.ReadDir(filepath.Join(abs, "slaves")); err == nil && len(slaves) == 1 {
		if target, lErr := os.Readlink(filepath.Join(abs, "slaves", slaves[0].Name())); lErr == nil {
			candidate := filepath.Clean(filepath.Join(abs, "slaves", target))
			if _, pErr := os.Stat(filepath.Join(candidate, "partition")); pErr == nil {
				parent := filepath.Dir(candidate)
				if _, pe := os.Stat(filepath.Join(parent, "dev")); pe == nil {
					candidate = parent
				}
			}
			abs = candidate
		}
	}
	name := filepath.Base(abs)
	if name == "" || name == "." || name == "/" {
		return ""
	}
	return name
}
