package backup

import (
	"os"
	"path/filepath"
	"strings"
)

// PathDiskInfo describes the filesystem, free space, and resolved physical
// block device for a backup storage directory.
type PathDiskInfo struct {
	Path           string `json:"path"`
	Exists         bool   `json:"exists"`
	MountPoint     string `json:"mount_point"`
	Device         string `json:"device"`
	Filesystem     string `json:"filesystem"` // filesystem identity, not its format
	FilesystemType string `json:"filesystem_type,omitempty"`
	FreeBytes      int64  `json:"free_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
	PhysicalDisk   string `json:"physical_disk"`
	Error          string `json:"error,omitempty"`
}

// PathInspectionReport summarizes storage readiness and physical-disk overlap
// risk between the primary and optional independent backup directories.
type PathInspectionReport struct {
	StorageMode      string        `json:"storage_mode"` // "single" | "dual"
	Primary          PathDiskInfo  `json:"primary"`
	Independent      *PathDiskInfo `json:"independent,omitempty"`
	SamePhysicalDisk string        `json:"same_physical_disk"` // "yes" | "no" | "unknown" | "n/a"
	Warnings         []string      `json:"warnings"`
}

// InspectBackupPaths inspects the primary and optional independent backup
// directories without mutating the filesystem. Non-overlapping paths on the
// same physical disk emit a performance warning instead of an error.
func InspectBackupPaths(primary, independent string) PathInspectionReport {
	primary = strings.TrimSpace(primary)
	independent = strings.TrimSpace(independent)
	report := PathInspectionReport{
		StorageMode:      "single",
		Primary:          inspectPathInfo(primary),
		SamePhysicalDisk: "n/a",
		Warnings:         []string{},
	}
	if independent == "" {
		return report
	}
	report.StorageMode = "dual"
	indInfo := inspectPathInfo(independent)
	report.Independent = &indInfo
	if report.Primary.Error != "" || indInfo.Error != "" {
		report.SamePhysicalDisk = "unknown"
		return report
	}
	pDisk := report.Primary.PhysicalDisk
	iDisk := indInfo.PhysicalDisk
	if pDisk == "" || pDisk == "unknown" || iDisk == "" || iDisk == "unknown" {
		report.SamePhysicalDisk = "unknown"
		return report
	}
	if pDisk == iDisk {
		report.SamePhysicalDisk = "yes"
		report.Warnings = append(report.Warnings, "same_physical_disk")
		return report
	}
	report.SamePhysicalDisk = "no"
	return report
}

func inspectPathInfo(raw string) PathDiskInfo {
	info := PathDiskInfo{
		Path:         raw,
		PhysicalDisk: "unknown",
	}
	if raw == "" || !filepath.IsAbs(raw) {
		info.Error = "invalid_path"
		return info
	}
	cleaned := filepath.Clean(raw)
	info.Path = cleaned
	target := cleaned
	if _, err := os.Stat(cleaned); err == nil {
		info.Exists = true
	} else if !os.IsNotExist(err) {
		info.Error = err.Error()
		return info
	} else {
		// Walk up to the nearest existing parent to report its mount and space.
		for dir := filepath.Dir(cleaned); ; dir = filepath.Dir(dir) {
			if _, stErr := os.Stat(dir); stErr == nil {
				target = dir
				break
			}
			if filepath.Dir(dir) == dir {
				info.Error = err.Error()
				return info
			}
		}
	}
	filled, err := inspectDiskPlatform(target)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	info.MountPoint = filled.MountPoint
	info.Device = filled.Device
	info.Filesystem = filled.Filesystem
	info.FilesystemType = filled.FilesystemType
	info.FreeBytes = filled.FreeBytes
	info.TotalBytes = filled.TotalBytes
	if filled.PhysicalDisk != "" {
		info.PhysicalDisk = filled.PhysicalDisk
	}
	return info
}
