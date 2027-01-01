package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	DefaultWorkloadBackupDir = "/opt/stackpier-server/workload-backups"
	BackupUsageFile          = ".stackpier-backup-used"
)

type BackupDestination struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Path           string `json:"path"`
	ExpectedDevice string `json:"expected_device,omitempty"`
	MountPoint     string `json:"mount_point,omitempty"`
	MinFreeBytes   int64  `json:"min_free_bytes"`
}

type BackupWebhook struct {
	ID             string   `json:"id"`
	URL            string   `json:"url"`
	AllowedCIDRs   []string `json:"allowed_cidrs"`
	CredentialFile string   `json:"credential_file,omitempty"`
}

type BackupLimits struct {
	FetchConcurrency       int   `json:"fetch_concurrency"`
	DestinationConcurrency int   `json:"destination_concurrency"`
	MinFreeBytes           int64 `json:"min_free_bytes"`
	MaxItemBytes           int64 `json:"max_item_bytes"`
	MaxEntries             int   `json:"max_entries"`
	ExportTimeoutSec       int   `json:"export_timeout_sec"`
	ArchiveTimeoutSec      int   `json:"archive_timeout_sec"`
	NoProgressTimeoutSec   int   `json:"no_progress_timeout_sec"`
}

func DefaultBackupLimits() BackupLimits {
	return BackupLimits{
		FetchConcurrency: 2, DestinationConcurrency: 1, MinFreeBytes: 1 << 30, MaxItemBytes: 4 << 30,
		MaxEntries: 100000, ExportTimeoutSec: 3600, ArchiveTimeoutSec: 3600, NoProgressTimeoutSec: 120,
	}
}

func defaultBackupDir(configDir string) string {
	return filepath.VolumeName(configDir) + filepath.FromSlash(DefaultWorkloadBackupDir)
}

// Partial limit overrides inherit the remaining host limits. JSON null,
// including on an optional nested field, is never a request for a default.
func (limits *BackupLimits) UnmarshalJSON(data []byte) error {
	type plain BackupLimits
	v := plain(DefaultBackupLimits())
	if err := decodeBackupObject(data, &v); err != nil {
		return err
	}
	if v.FetchConcurrency < 1 || v.DestinationConcurrency < 1 || v.MinFreeBytes < 1 || v.MaxItemBytes < 1 ||
		v.MaxEntries < 1 || v.ExportTimeoutSec < 1 || int64(v.ExportTimeoutSec) > 9223372036 ||
		v.ArchiveTimeoutSec < 1 || int64(v.ArchiveTimeoutSec) > 9223372036 ||
		v.NoProgressTimeoutSec < 1 || int64(v.NoProgressTimeoutSec) > 9223372036 {
		return errors.New("invalid backup_limits")
	}
	*limits = BackupLimits(v)
	return nil
}

func (d *BackupDestination) UnmarshalJSON(data []byte) error {
	type plain BackupDestination
	return decodeBackupObject(data, (*plain)(d))
}

func (w *BackupWebhook) UnmarshalJSON(data []byte) error {
	type plain BackupWebhook
	return decodeBackupObject(data, (*plain)(w))
}

func decodeBackupObject(data []byte, into any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return errors.New("invalid backup configuration object")
	}
	for _, value := range fields {
		if string(value) == "null" {
			return errors.New("backup configuration must not contain null")
		}
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(into)
}

var backupConfigID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func containsPath(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func absoluteBackupPath(path string) bool {
	return filepath.IsAbs(path) && !strings.ContainsAny(path, "\x00\r\n") && strings.TrimSpace(path) == path
}

func (cfg *Config) validateBackups(raw *rawConfig, configDir string) error {
	cfg.WorkloadBackupDir = defaultBackupDir(configDir)
	cfg.BackupLimits = DefaultBackupLimits()
	if raw.WorkloadBackupDir.Set {
		cfg.WorkloadBackupDir = raw.WorkloadBackupDir.Value
	}
	if raw.BackupIndependentDir.Set {
		cfg.BackupIndependentDir = raw.BackupIndependentDir.Value
	}
	if raw.BackupIndependentMountPoint.Set {
		cfg.BackupIndependentMountPoint = raw.BackupIndependentMountPoint.Value
	}
	if raw.BackupIndependentExpectedDevice.Set {
		cfg.BackupIndependentExpectedDevice = raw.BackupIndependentExpectedDevice.Value
	}
	if raw.BackupIndependentMinFreeBytes.Set {
		cfg.BackupIndependentMinFreeBytes = raw.BackupIndependentMinFreeBytes.Value
	}
	if raw.BackupLimits.Set {
		cfg.BackupLimits = raw.BackupLimits.Value
	}
	cfg.BackupDestinations = append([]BackupDestination{}, raw.BackupDestinations.Value...)
	cfg.BackupWebhooks = append([]BackupWebhook{}, raw.BackupWebhooks.Value...)
	private := []string{cfg.DataDir, cfg.ArtifactDir, cfg.DBPath, cfg.DBPath + "-wal", cfg.DBPath + "-shm", cfg.DBPath + "-journal", cfg.DBPath + ".lock",
		filepath.Join(filepath.Dir(cfg.ArtifactDir), "."+filepath.Base(cfg.ArtifactDir)+".stackpier"),
		filepath.Join(configDir, DefaultFileName), filepath.Join(configDir, "backups"), filepath.Join(configDir, "cache"), filepath.Join(configDir, ".cache")}
	seen := map[string]bool{}
	for j, w := range cfg.BackupWebhooks {
		u, err := url.Parse(w.URL)
		if !backupConfigID.MatchString(w.ID) || seen[w.ID] || err != nil || u.Scheme != "https" || u.Hostname() == "" ||
			u.User != nil || u.Fragment != "" || len(w.AllowedCIDRs) == 0 {
			return fmt.Errorf("invalid backup_webhooks[%d]", j)
		}
		seen[w.ID] = true
		for _, cidr := range w.AllowedCIDRs {
			if _, err := netip.ParsePrefix(cidr); err != nil {
				return fmt.Errorf("invalid backup_webhooks[%d].allowed_cidrs", j)
			}
		}
		if w.CredentialFile != "" {
			if !absoluteBackupPath(w.CredentialFile) {
				return fmt.Errorf("invalid backup_webhooks[%d].credential_file", j)
			}
			private = append(private, filepath.Dir(w.CredentialFile))
		}
	}
	checkRoot := func(path string) bool {
		if !absoluteBackupPath(path) || filepath.Dir(filepath.Clean(path)) == filepath.Clean(path) {
			return false
		}
		for _, other := range private {
			if containsPath(path, other) || containsPath(other, path) {
				return false
			}
		}
		private = append(private, path)
		return true
	}
	if !checkRoot(cfg.WorkloadBackupDir) {
		return errors.New("invalid or overlapping workload_backup_dir")
	}
	cfg.WorkloadBackupDir = filepath.Clean(cfg.WorkloadBackupDir)
	if cfg.BackupIndependentMinFreeBytes < 0 {
		return errors.New("invalid backup_independent_min_free_bytes")
	}
	if cfg.BackupIndependentDir != "" {
		if !checkRoot(cfg.BackupIndependentDir) {
			return errors.New("invalid or overlapping backup_independent_dir")
		}
		cfg.BackupIndependentDir = filepath.Clean(cfg.BackupIndependentDir)
		if cfg.BackupIndependentMountPoint != "" || cfg.BackupIndependentExpectedDevice != "" {
			if strings.TrimSpace(cfg.BackupIndependentExpectedDevice) == "" ||
				!absoluteBackupPath(cfg.BackupIndependentMountPoint) ||
				!containsPath(cfg.BackupIndependentMountPoint, cfg.BackupIndependentDir) {
				return errors.New("invalid backup_independent_dir mount identity")
			}
			cfg.BackupIndependentMountPoint = filepath.Clean(cfg.BackupIndependentMountPoint)
		}
	} else if cfg.BackupIndependentMountPoint != "" || cfg.BackupIndependentExpectedDevice != "" {
		return errors.New("backup_independent_mount_point/expected_device requires backup_independent_dir")
	}
	clear(seen)
	for j := range cfg.BackupDestinations {
		d := &cfg.BackupDestinations[j]
		if !backupConfigID.MatchString(d.ID) || seen[d.ID] || d.MinFreeBytes < 1 || !checkRoot(d.Path) ||
			(d.Kind != "mount" && d.Kind != "directory" && d.Kind != "sync") {
			return fmt.Errorf("invalid or overlapping backup_destinations[%d]", j)
		}
		d.Path = filepath.Clean(d.Path)
		if d.Kind == "mount" || d.MountPoint != "" || d.ExpectedDevice != "" {
			if strings.TrimSpace(d.ExpectedDevice) == "" || !absoluteBackupPath(d.MountPoint) || !containsPath(d.MountPoint, d.Path) {
				return fmt.Errorf("invalid backup_destinations[%d] mount identity", j)
			}
			d.MountPoint = filepath.Clean(d.MountPoint)
		}
		seen[d.ID] = true
	}
	return nil
}
