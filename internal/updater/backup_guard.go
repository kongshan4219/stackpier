package updater

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	spconfig "github.com/kongshan4219/stackpier/internal/config"
)

const BackupGenerationUnsupported = "backup_generation_unsupported"

// BackupImpact is recomputed by both processes. A backup disk is never
// consulted for permission to restore a platform snapshot.
type BackupImpact struct {
	Used                   bool `json:"used"`
	RequiresReconciliation bool `json:"requires_reconciliation"`
	LegacyConfigCompatible bool `json:"legacy_config_compatible"`
}

func InspectBackupImpact(root string) BackupImpact {
	_, err := os.Lstat(filepath.Join(root, "data", spconfig.BackupUsageFile))
	used := !errors.Is(err, os.ErrNotExist)
	impact := BackupImpact{Used: used, RequiresReconciliation: used}
	// A manual restore keeps the live config. Even before first use,
	// M6 cannot start if that file contains fields its strict decoder rejects.
	data, err := os.ReadFile(filepath.Join(root, spconfig.DefaultFileName))
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &fields) != nil || fields == nil {
		return impact
	}
	for k := range fields {
		switch strings.ToLower(k) {
		case "listen_addr", "data_dir", "db_path", "artifact_dir", "master_key", "max_artifact_size_bytes",
			"monitor_default_interval_sec", "monitor_retention_days", "deploy_timeout_sec", "compose_wait_timeout_sec",
			"probe_timeout_sec", "task_max_concurrency", "task_output_max_bytes":
		default:
			return impact
		}
	}
	impact.LegacyConfigCompatible = true
	return impact
}

func supportsBackups(version string) bool {
	return versionPattern.MatchString(version) && !Newer(version, "v0.7.0")
}

func (impact BackupImpact) Restriction(version string) string {
	if impact.Used && !supportsBackups(version) {
		return BackupGenerationUnsupported
	}
	if !CompatibleRestore(version) {
		return RollbackRestriction
	}
	if !supportsBackups(version) && !impact.LegacyConfigCompatible {
		return "回滚目标无法读取当前配置，请先检查备份配置项。"
	}
	return ""
}
