package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const MinMasterKeyLength = 16

// ValidationError carries a structured field and reason for API validation responses.
type ValidationError struct {
	Field   string
	Reason  string
	Message string
}

func (e *ValidationError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// EditableSettings holds the non-secret config.json fields editable through system settings.
type EditableSettings struct {
	ListenAddr                string              `json:"listen_addr"`
	ArtifactDir               string              `json:"artifact_dir"`
	MaxArtifactSizeBytes      int64               `json:"max_artifact_size_bytes"`
	MonitorDefaultIntervalSec int                 `json:"monitor_default_interval_sec"`
	MonitorRetentionDays      int                 `json:"monitor_retention_days"`
	DeployTimeoutSec          int                 `json:"deploy_timeout_sec"`
	ComposeWaitTimeoutSec     int                 `json:"compose_wait_timeout_sec"`
	ProbeTimeoutSec           int                 `json:"probe_timeout_sec"`
	TaskMaxConcurrency        int                 `json:"task_max_concurrency"`
	TaskOutputMaxBytes        int                 `json:"task_output_max_bytes"`
	WorkloadBackupDir               string              `json:"workload_backup_dir"`
	BackupIndependentDir            string              `json:"backup_independent_dir"`
	BackupIndependentMountPoint     string              `json:"backup_independent_mount_point"`
	BackupIndependentExpectedDevice string              `json:"backup_independent_expected_device"`
	BackupIndependentMinFreeBytes   int64               `json:"backup_independent_min_free_bytes"`
	BackupDestinations              []BackupDestination `json:"backup_destinations"`
	BackupWebhooks                  []BackupWebhook     `json:"backup_webhooks"`
	BackupLimits                    BackupLimits        `json:"backup_limits"`
}

// FileSnapshot represents a validated config.json snapshot from disk or memory.
type FileSnapshot struct {
	Raw      Config
	Resolved Config
	Revision string
}

// Editable extracts the editable non-secret view from Raw.
func (s FileSnapshot) Editable() EditableSettings {
	dests := make([]BackupDestination, len(s.Raw.BackupDestinations))
	copy(dests, s.Raw.BackupDestinations)
	hooks := make([]BackupWebhook, len(s.Raw.BackupWebhooks))
	for i, h := range s.Raw.BackupWebhooks {
		cidrs := make([]string, len(h.AllowedCIDRs))
		copy(cidrs, h.AllowedCIDRs)
		h.AllowedCIDRs = cidrs
		hooks[i] = h
	}
	return EditableSettings{
		ListenAddr:                s.Raw.ListenAddr,
		ArtifactDir:               s.Raw.ArtifactDir,
		MaxArtifactSizeBytes:      s.Raw.MaxArtifactSizeBytes,
		MonitorDefaultIntervalSec: s.Raw.MonitorDefaultIntervalSec,
		MonitorRetentionDays:      s.Raw.MonitorRetentionDays,
		DeployTimeoutSec:          s.Raw.DeployTimeoutSec,
		ComposeWaitTimeoutSec:     s.Raw.ComposeWaitTimeoutSec,
		ProbeTimeoutSec:           s.Raw.ProbeTimeoutSec,
		TaskMaxConcurrency:        s.Raw.TaskMaxConcurrency,
		TaskOutputMaxBytes:        s.Raw.TaskOutputMaxBytes,
		WorkloadBackupDir:               s.Raw.WorkloadBackupDir,
		BackupIndependentDir:            s.Raw.BackupIndependentDir,
		BackupIndependentMountPoint:     s.Raw.BackupIndependentMountPoint,
		BackupIndependentExpectedDevice: s.Raw.BackupIndependentExpectedDevice,
		BackupIndependentMinFreeBytes:   s.Raw.BackupIndependentMinFreeBytes,
		BackupDestinations:              dests,
		BackupWebhooks:                  hooks,
		BackupLimits:                    s.Raw.BackupLimits,
	}
}

// RevisionForBytes computes a 32-char lowercase hex digest of raw config bytes.
func RevisionForBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

// LoadSnapshot reads, decodes, and validates config.json from path.
func LoadSnapshot(path string) (FileSnapshot, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("resolve config path: %w", err)
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("read config file: %w", err)
	}
	return ParseAndValidateBytes(data, filepath.Dir(absPath), false)
}

// ParseAndValidateBytes validates raw config.json bytes and returns both raw and resolved forms.
func ParseAndValidateBytes(data []byte, configDir string, managedMode bool) (FileSnapshot, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var raw *rawConfig
	if err := dec.Decode(&raw); err != nil {
		return FileSnapshot{}, fmt.Errorf("decode config JSON: %w", err)
	}
	if raw == nil {
		return FileSnapshot{}, errors.New("decode config JSON: top-level value must be a JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return FileSnapshot{}, errors.New("decode config JSON: unexpected trailing JSON value")
		}
		return FileSnapshot{}, fmt.Errorf("decode config JSON trailing data: %w", err)
	}

	resolved, err := validateAndResolve(raw, configDir)
	if err != nil {
		return FileSnapshot{}, err
	}
	if managedMode {
		if err := validateFixedPortListenAddr(resolved.ListenAddr); err != nil {
			return FileSnapshot{}, err
		}
	}
	if err := ValidateCertificateLayout(resolved); err != nil {
		return FileSnapshot{}, err
	}

	rawCfg := resolved
	if raw.DataDir.Set {
		rawCfg.DataDir = strings.TrimSpace(raw.DataDir.Value)
	} else {
		rawCfg.DataDir = DefaultDataDir
	}
	if raw.DBPath.Set {
		rawCfg.DBPath = strings.TrimSpace(raw.DBPath.Value)
	} else if raw.DataDir.Set {
		rawCfg.DBPath = filepath.ToSlash(filepath.Join(rawCfg.DataDir, DefaultDBFileName))
	} else {
		rawCfg.DBPath = DefaultDBPath
	}
	if raw.ArtifactDir.Set {
		rawCfg.ArtifactDir = strings.TrimSpace(raw.ArtifactDir.Value)
	} else {
		rawCfg.ArtifactDir = filepath.ToSlash(filepath.Join(rawCfg.DataDir, "artifacts"))
	}
	if rawCfg.BackupDestinations == nil {
		rawCfg.BackupDestinations = []BackupDestination{}
	}
	if rawCfg.BackupWebhooks == nil {
		rawCfg.BackupWebhooks = []BackupWebhook{}
	}

	return FileSnapshot{
		Raw:      rawCfg,
		Resolved: resolved,
		Revision: RevisionForBytes(data),
	}, nil
}

// ValidateCertificateLayout verifies that certificate private storage is isolated from
// templates, databases, backups, and webhook credential files.
func ValidateCertificateLayout(cfg Config) error {
	paths := []string{cfg.ArtifactDir, cfg.DBPath, cfg.WorkloadBackupDir}
	if cfg.BackupIndependentDir != "" {
		paths = append(paths, cfg.BackupIndependentDir)
	}
	for _, dest := range cfg.BackupDestinations {
		paths = append(paths, dest.Path)
	}
	for _, h := range cfg.BackupWebhooks {
		if h.CredentialFile != "" {
			paths = append(paths, h.CredentialFile)
		}
	}
	resolve := func(path string) string {
		for dir := path; ; dir = filepath.Dir(dir) {
			if real, e := filepath.EvalSymlinks(dir); e == nil {
				suffix, _ := filepath.Rel(dir, path)
				return filepath.Join(real, suffix)
			} else if filepath.Dir(dir) == dir || !os.IsNotExist(e) {
				return path
			}
		}
	}
	for _, resource := range paths {
		for _, name := range []string{"cert", ".certificate.key"} {
			protected := filepath.Join(cfg.DataDir, name)
			if containsPath(protected, resource) || containsPath(resource, protected) ||
				containsPath(resolve(protected), resolve(resource)) || containsPath(resolve(resource), resolve(protected)) {
				return errors.New("certificate storage must be isolated from templates, databases and backups")
			}
		}
	}
	return nil
}

func validateFixedPortListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return &ValidationError{Field: "listen_addr", Reason: "invalid_listen_addr", Message: "监听地址格式无效，请使用 host:port、:port 或 [IPv6]:port。"}
	}
	n, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || n == 0 || strings.ContainsAny(host, " \t\r\n/") {
		return &ValidationError{Field: "listen_addr", Reason: "invalid_listen_addr", Message: "托管安装模式下 listen_addr 必须指定 1–65535 的固定端口。"}
	}
	return nil
}

// BuildUpdatedConfig applies editable settings on top of current (preserving DataDir, DBPath,
// and MasterKey), validates every field with structured errors, and encodes formatted JSON.
func BuildUpdatedConfig(current FileSnapshot, edit EditableSettings, configDir string, managedMode bool) (FileSnapshot, []byte, error) {
	if err := validateEditableFields(&edit, managedMode); err != nil {
		return FileSnapshot{}, nil, err
	}

	next := current.Raw
	next.ListenAddr = edit.ListenAddr
	next.ArtifactDir = edit.ArtifactDir
	next.MaxArtifactSizeBytes = edit.MaxArtifactSizeBytes
	next.MonitorDefaultIntervalSec = edit.MonitorDefaultIntervalSec
	next.MonitorRetentionDays = edit.MonitorRetentionDays
	next.DeployTimeoutSec = edit.DeployTimeoutSec
	next.ComposeWaitTimeoutSec = edit.ComposeWaitTimeoutSec
	next.ProbeTimeoutSec = edit.ProbeTimeoutSec
	next.TaskMaxConcurrency = edit.TaskMaxConcurrency
	next.TaskOutputMaxBytes = edit.TaskOutputMaxBytes
	next.WorkloadBackupDir = edit.WorkloadBackupDir
	next.BackupIndependentDir = edit.BackupIndependentDir
	next.BackupIndependentMountPoint = edit.BackupIndependentMountPoint
	next.BackupIndependentExpectedDevice = edit.BackupIndependentExpectedDevice
	next.BackupIndependentMinFreeBytes = edit.BackupIndependentMinFreeBytes
	next.BackupDestinations = edit.BackupDestinations
	next.BackupWebhooks = edit.BackupWebhooks
	next.BackupLimits = edit.BackupLimits

	return encodeAndValidate(next, configDir, managedMode)
}

// MasterKeyTooShort counts Unicode code points, including non-BMP characters.
func MasterKeyTooShort(key string) bool {
	return utf8.RuneCountInString(strings.TrimSpace(key)) < MinMasterKeyLength
}

// BuildUpdatedMasterKey validates and applies a new master_key while preserving all other fields.
func BuildUpdatedMasterKey(current FileSnapshot, newKey string, configDir string, managedMode bool) (FileSnapshot, []byte, error) {
	trimmed := strings.TrimSpace(newKey)
	if MasterKeyTooShort(trimmed) {
		return FileSnapshot{}, nil, &ValidationError{
			Field:   "new_master_key",
			Reason:  "master_key_too_short",
			Message: fmt.Sprintf("新访问密钥至少需要 %d 个字符。", MinMasterKeyLength),
		}
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return FileSnapshot{}, nil, &ValidationError{
				Field:   "new_master_key",
				Reason:  "invalid_master_key",
				Message: "访问密钥不能包含空白或控制字符。",
			}
		}
	}
	next := current.Raw
	next.MasterKey = trimmed
	return encodeAndValidate(next, configDir, managedMode)
}

func encodeAndValidate(next Config, configDir string, managedMode bool) (FileSnapshot, []byte, error) {
	if next.BackupDestinations == nil {
		next.BackupDestinations = []BackupDestination{}
	}
	if next.BackupWebhooks == nil {
		next.BackupWebhooks = []BackupWebhook{}
	}
	encoded, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return FileSnapshot{}, nil, fmt.Errorf("marshal config: %w", err)
	}
	encoded = append(encoded, '\n')

	snap, err := ParseAndValidateBytes(encoded, configDir, managedMode)
	if err != nil {
		return FileSnapshot{}, nil, classifyValidationError(err)
	}
	return snap, encoded, nil
}

func validateEditableFields(edit *EditableSettings, managedMode bool) error {
	edit.ListenAddr = strings.TrimSpace(edit.ListenAddr)
	if edit.ListenAddr == "" {
		return &ValidationError{Field: "listen_addr", Reason: "required", Message: "监听地址不能为空。"}
	}
	if err := validateListenAddr(edit.ListenAddr); err != nil {
		return &ValidationError{Field: "listen_addr", Reason: "invalid_listen_addr", Message: "监听地址格式无效，请使用 host:port、:port 或 [IPv6]:port。"}
	}
	if managedMode {
		if err := validateFixedPortListenAddr(edit.ListenAddr); err != nil {
			return err
		}
	}

	edit.ArtifactDir = strings.TrimSpace(edit.ArtifactDir)
	if edit.ArtifactDir == "" {
		return &ValidationError{Field: "artifact_dir", Reason: "required", Message: "项目模板存储目录不能为空。"}
	}
	if strings.ContainsAny(edit.ArtifactDir, "\x00\r\n") {
		return &ValidationError{Field: "artifact_dir", Reason: "invalid_path", Message: "项目模板存储目录包含非法字符。"}
	}

	if edit.MaxArtifactSizeBytes < MinMaxArtifactSizeBytes {
		return &ValidationError{Field: "max_artifact_size_bytes", Reason: "below_minimum", Message: fmt.Sprintf("单次模板上传大小上限不能小于 %d 字节。", MinMaxArtifactSizeBytes)}
	}
	if edit.MonitorDefaultIntervalSec < MinMonitorIntervalSec {
		return &ValidationError{Field: "monitor_default_interval_sec", Reason: "below_minimum", Message: fmt.Sprintf("默认监控采样间隔不能小于 %d 秒。", MinMonitorIntervalSec)}
	}
	if edit.MonitorRetentionDays < MinMonitorRetentionDays {
		return &ValidationError{Field: "monitor_retention_days", Reason: "below_minimum", Message: fmt.Sprintf("监控数据保留天数不能小于 %d 天。", MinMonitorRetentionDays)}
	}
	if edit.ProbeTimeoutSec < MinProbeTimeoutSec {
		return &ValidationError{Field: "probe_timeout_sec", Reason: "below_minimum", Message: fmt.Sprintf("SSH 探测超时不能小于 %d 秒。", MinProbeTimeoutSec)}
	}
	if edit.DeployTimeoutSec < 1 || int64(edit.DeployTimeoutSec) > 9223372036 {
		return &ValidationError{Field: "deploy_timeout_sec", Reason: "out_of_range", Message: "全局部署超时必须为大于等于 1 的有效秒数。"}
	}
	if edit.ComposeWaitTimeoutSec < 1 || int64(edit.ComposeWaitTimeoutSec) > 9223372036-int64(edit.DeployTimeoutSec) {
		return &ValidationError{Field: "compose_wait_timeout_sec", Reason: "out_of_range", Message: "Compose 就绪等待超时必须为大于等于 1 的有效秒数，且与部署超时之和不能溢出。"}
	}
	if edit.TaskMaxConcurrency < MinTaskMaxConcurrency {
		return &ValidationError{Field: "task_max_concurrency", Reason: "below_minimum", Message: fmt.Sprintf("任务最大并发数不能小于 %d。", MinTaskMaxConcurrency)}
	}
	if edit.TaskOutputMaxBytes < MinTaskOutputMaxBytes {
		return &ValidationError{Field: "task_output_max_bytes", Reason: "below_minimum", Message: fmt.Sprintf("任务输出尾部保留字节上限不能小于 %d 字节。", MinTaskOutputMaxBytes)}
	}

	edit.WorkloadBackupDir = strings.TrimSpace(edit.WorkloadBackupDir)
	if !absoluteBackupPath(edit.WorkloadBackupDir) || filepath.Dir(filepath.Clean(edit.WorkloadBackupDir)) == filepath.Clean(edit.WorkloadBackupDir) {
		return &ValidationError{Field: "workload_backup_dir", Reason: "invalid_path", Message: "业务备份目录必须为非根目录的绝对路径。"}
	}
	edit.BackupIndependentDir = strings.TrimSpace(edit.BackupIndependentDir)
	edit.BackupIndependentMountPoint = strings.TrimSpace(edit.BackupIndependentMountPoint)
	edit.BackupIndependentExpectedDevice = strings.TrimSpace(edit.BackupIndependentExpectedDevice)
	if edit.BackupIndependentMinFreeBytes < 0 {
		return &ValidationError{Field: "backup_independent_min_free_bytes", Reason: "below_minimum", Message: "独立备份目录最低保留空间不能为负数。"}
	}
	if edit.BackupIndependentDir != "" {
		if !absoluteBackupPath(edit.BackupIndependentDir) || filepath.Dir(filepath.Clean(edit.BackupIndependentDir)) == filepath.Clean(edit.BackupIndependentDir) {
			return &ValidationError{Field: "backup_independent_dir", Reason: "invalid_path", Message: "独立备份目录必须为非根目录的绝对路径。"}
		}
		if edit.BackupIndependentMountPoint != "" || edit.BackupIndependentExpectedDevice != "" {
			if edit.BackupIndependentExpectedDevice == "" {
				return &ValidationError{Field: "backup_independent_expected_device", Reason: "required", Message: "配置独立备份挂载点时必须填写预期设备标识。"}
			}
			if !absoluteBackupPath(edit.BackupIndependentMountPoint) || !containsPath(edit.BackupIndependentMountPoint, edit.BackupIndependentDir) {
				return &ValidationError{Field: "backup_independent_mount_point", Reason: "invalid_mount_point", Message: "独立备份挂载点必须为包含目标路径的绝对路径。"}
			}
		}
	} else if edit.BackupIndependentMountPoint != "" || edit.BackupIndependentExpectedDevice != "" {
		return &ValidationError{Field: "backup_independent_dir", Reason: "required", Message: "配置挂载点或预期设备前必须填写独立备份目录。"}
	}

	lim := edit.BackupLimits
	if lim.ArchiveTimeoutSec == 0 {
		edit.BackupLimits.ArchiveTimeoutSec = DefaultBackupLimits().ArchiveTimeoutSec
		lim.ArchiveTimeoutSec = edit.BackupLimits.ArchiveTimeoutSec
	}
	if lim.FetchConcurrency < 1 {
		return &ValidationError{Field: "backup_limits.fetch_concurrency", Reason: "below_minimum", Message: "备份并发拉取数不能小于 1。"}
	}
	if lim.DestinationConcurrency < 1 {
		return &ValidationError{Field: "backup_limits.destination_concurrency", Reason: "below_minimum", Message: "目的地并发复制数不能小于 1。"}
	}
	if lim.MinFreeBytes < 1 {
		return &ValidationError{Field: "backup_limits.min_free_bytes", Reason: "below_minimum", Message: "主库最低保留空间必须大于 0。"}
	}
	if lim.MaxItemBytes < 1 {
		return &ValidationError{Field: "backup_limits.max_item_bytes", Reason: "below_minimum", Message: "单项归档大小上限必须大于 0。"}
	}
	if lim.MaxEntries < 1 {
		return &ValidationError{Field: "backup_limits.max_entries", Reason: "below_minimum", Message: "归档最大条目数不能小于 1。"}
	}
	if lim.ExportTimeoutSec < 1 || int64(lim.ExportTimeoutSec) > 9223372036 {
		return &ValidationError{Field: "backup_limits.export_timeout_sec", Reason: "out_of_range", Message: "备份导出超时必须为大于等于 1 的有效秒数。"}
	}
	if lim.ArchiveTimeoutSec < 1 || int64(lim.ArchiveTimeoutSec) > 9223372036 {
		return &ValidationError{Field: "backup_limits.archive_timeout_sec", Reason: "out_of_range", Message: "备份归档与复制超时必须为大于等于 1 的有效秒数。"}
	}
	if lim.NoProgressTimeoutSec < 1 || int64(lim.NoProgressTimeoutSec) > 9223372036 {
		return &ValidationError{Field: "backup_limits.no_progress_timeout_sec", Reason: "out_of_range", Message: "备份无进度超时必须为大于等于 1 的有效秒数。"}
	}

	seenDest := map[string]bool{}
	for i := range edit.BackupDestinations {
		d := &edit.BackupDestinations[i]
		d.ID = strings.TrimSpace(d.ID)
		d.Kind = strings.TrimSpace(d.Kind)
		d.Path = strings.TrimSpace(d.Path)
		d.ExpectedDevice = strings.TrimSpace(d.ExpectedDevice)
		d.MountPoint = strings.TrimSpace(d.MountPoint)
		prefix := fmt.Sprintf("backup_destinations[%d]", i)
		if !backupConfigID.MatchString(d.ID) {
			return &ValidationError{Field: prefix + ".id", Reason: "invalid_id", Message: fmt.Sprintf("第 %d 个副本目的地 ID 只能包含字母、数字、下划线或连字符（1–64 字符）。", i+1)}
		}
		if seenDest[d.ID] {
			return &ValidationError{Field: prefix + ".id", Reason: "duplicate_id", Message: fmt.Sprintf("副本目的地 ID %q 重复。", d.ID)}
		}
		seenDest[d.ID] = true
		if d.Kind != "mount" && d.Kind != "directory" && d.Kind != "sync" {
			return &ValidationError{Field: prefix + ".kind", Reason: "invalid_kind", Message: fmt.Sprintf("副本目的地 %q 的类型只能为 mount、directory 或 sync。", d.ID)}
		}
		if !absoluteBackupPath(d.Path) || filepath.Dir(filepath.Clean(d.Path)) == filepath.Clean(d.Path) {
			return &ValidationError{Field: prefix + ".path", Reason: "invalid_path", Message: fmt.Sprintf("副本目的地 %q 的路径必须为非根目录的绝对路径。", d.ID)}
		}
		if d.MinFreeBytes < 1 {
			return &ValidationError{Field: prefix + ".min_free_bytes", Reason: "below_minimum", Message: fmt.Sprintf("副本目的地 %q 的最低保留空间必须大于 0。", d.ID)}
		}
		if d.Kind == "mount" || d.MountPoint != "" || d.ExpectedDevice != "" {
			if d.ExpectedDevice == "" {
				return &ValidationError{Field: prefix + ".expected_device", Reason: "required", Message: fmt.Sprintf("挂载盘目的地 %q 必须填写预期设备标识。", d.ID)}
			}
			if !absoluteBackupPath(d.MountPoint) || !containsPath(d.MountPoint, d.Path) {
				return &ValidationError{Field: prefix + ".mount_point", Reason: "invalid_mount_point", Message: fmt.Sprintf("挂载盘目的地 %q 的挂载点必须为包含目标路径的绝对路径。", d.ID)}
			}
		}
	}

	seenHook := map[string]bool{}
	for i := range edit.BackupWebhooks {
		h := &edit.BackupWebhooks[i]
		h.ID = strings.TrimSpace(h.ID)
		h.URL = strings.TrimSpace(h.URL)
		h.CredentialFile = strings.TrimSpace(h.CredentialFile)
		prefix := fmt.Sprintf("backup_webhooks[%d]", i)
		if !backupConfigID.MatchString(h.ID) {
			return &ValidationError{Field: prefix + ".id", Reason: "invalid_id", Message: fmt.Sprintf("第 %d 个 Webhook ID 只能包含字母、数字、下划线或连字符（1–64 字符）。", i+1)}
		}
		if seenHook[h.ID] {
			return &ValidationError{Field: prefix + ".id", Reason: "duplicate_id", Message: fmt.Sprintf("Webhook ID %q 重复。", h.ID)}
		}
		seenHook[h.ID] = true
		u, err := url.Parse(h.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return &ValidationError{Field: prefix + ".url", Reason: "invalid_url", Message: fmt.Sprintf("Webhook %q 必须为不含内嵌凭据和片段的合法 HTTPS 地址。", h.ID)}
		}
		if len(h.AllowedCIDRs) == 0 {
			return &ValidationError{Field: prefix + ".allowed_cidrs", Reason: "required", Message: fmt.Sprintf("Webhook %q 至少需要配置一个允许的目标网段（CIDR）。", h.ID)}
		}
		cleanedCIDRs := make([]string, 0, len(h.AllowedCIDRs))
		for _, rawCIDR := range h.AllowedCIDRs {
			cidr := strings.TrimSpace(rawCIDR)
			if _, err := netip.ParsePrefix(cidr); err != nil {
				return &ValidationError{Field: prefix + ".allowed_cidrs", Reason: "invalid_cidr", Message: fmt.Sprintf("Webhook %q 包含无效的 CIDR 网段 %q。", h.ID, cidr)}
			}
			cleanedCIDRs = append(cleanedCIDRs, cidr)
		}
		h.AllowedCIDRs = cleanedCIDRs
		if h.CredentialFile != "" && !absoluteBackupPath(h.CredentialFile) {
			return &ValidationError{Field: prefix + ".credential_file", Reason: "invalid_path", Message: fmt.Sprintf("Webhook %q 的凭据文件必须为绝对路径。", h.ID)}
		}
	}

	return nil
}

func classifyValidationError(err error) error {
	var vErr *ValidationError
	if errors.As(err, &vErr) {
		return vErr
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "artifact_dir"):
		return &ValidationError{Field: "artifact_dir", Reason: "path_overlap", Message: "项目模板存储目录不能包含配置、数据库或数据目录。"}
	case strings.Contains(msg, "workload_backup_dir"):
		return &ValidationError{Field: "workload_backup_dir", Reason: "path_overlap", Message: "业务备份目录必须为独立绝对路径，且不能与数据、模板、配置或证书目录重叠。"}
	case strings.Contains(msg, "backup_independent"):
		return &ValidationError{Field: "backup_independent_dir", Reason: "path_overlap", Message: "独立备份目录必须为非重叠的绝对路径，挂载点与设备信息须完整匹配。"}
	case strings.Contains(msg, "backup_destinations"):
		return &ValidationError{Field: "backup_destinations", Reason: "path_overlap", Message: "副本目的地路径重叠或配置无效，请确保与数据、模板、主库及其他目的地隔离。"}
	case strings.Contains(msg, "backup_webhooks"):
		return &ValidationError{Field: "backup_webhooks", Reason: "invalid_webhook", Message: "Webhook 配置无效或凭据文件目录与备份路径重叠。"}
	case strings.Contains(msg, "certificate storage"):
		return &ValidationError{Field: "artifact_dir", Reason: "certificate_overlap", Message: "模板、数据库、备份及凭据路径不能与证书私密目录重叠。"}
	default:
		return &ValidationError{Field: "", Reason: "invalid_config", Message: msg}
	}
}

// PendingFields returns the list of config field names whose on-disk resolved values differ
// from the currently running configuration, plus whether master_key changed.
func PendingFields(running, disk Config) ([]string, bool) {
	fields := []string{}
	if running.ListenAddr != disk.ListenAddr {
		fields = append(fields, "listen_addr")
	}
	if running.DataDir != disk.DataDir {
		fields = append(fields, "data_dir")
	}
	if running.DBPath != disk.DBPath {
		fields = append(fields, "db_path")
	}
	if running.ArtifactDir != disk.ArtifactDir {
		fields = append(fields, "artifact_dir")
	}
	masterKeyChanged := running.MasterKey != disk.MasterKey
	if masterKeyChanged {
		fields = append(fields, "master_key")
	}
	if running.MaxArtifactSizeBytes != disk.MaxArtifactSizeBytes {
		fields = append(fields, "max_artifact_size_bytes")
	}
	if running.MonitorDefaultIntervalSec != disk.MonitorDefaultIntervalSec {
		fields = append(fields, "monitor_default_interval_sec")
	}
	if running.MonitorRetentionDays != disk.MonitorRetentionDays {
		fields = append(fields, "monitor_retention_days")
	}
	if running.DeployTimeoutSec != disk.DeployTimeoutSec {
		fields = append(fields, "deploy_timeout_sec")
	}
	if running.ComposeWaitTimeoutSec != disk.ComposeWaitTimeoutSec {
		fields = append(fields, "compose_wait_timeout_sec")
	}
	if running.ProbeTimeoutSec != disk.ProbeTimeoutSec {
		fields = append(fields, "probe_timeout_sec")
	}
	if running.TaskMaxConcurrency != disk.TaskMaxConcurrency {
		fields = append(fields, "task_max_concurrency")
	}
	if running.TaskOutputMaxBytes != disk.TaskOutputMaxBytes {
		fields = append(fields, "task_output_max_bytes")
	}
	if running.WorkloadBackupDir != disk.WorkloadBackupDir {
		fields = append(fields, "workload_backup_dir")
	}
	if running.BackupIndependentDir != disk.BackupIndependentDir {
		fields = append(fields, "backup_independent_dir")
	}
	if running.BackupIndependentMountPoint != disk.BackupIndependentMountPoint {
		fields = append(fields, "backup_independent_mount_point")
	}
	if running.BackupIndependentExpectedDevice != disk.BackupIndependentExpectedDevice {
		fields = append(fields, "backup_independent_expected_device")
	}
	if running.BackupIndependentMinFreeBytes != disk.BackupIndependentMinFreeBytes {
		fields = append(fields, "backup_independent_min_free_bytes")
	}
	if !reflect.DeepEqual(running.BackupLimits, disk.BackupLimits) {
		fields = append(fields, "backup_limits")
	}
	if !equalDestinations(running.BackupDestinations, disk.BackupDestinations) {
		fields = append(fields, "backup_destinations")
	}
	if !equalWebhooks(running.BackupWebhooks, disk.BackupWebhooks) {
		fields = append(fields, "backup_webhooks")
	}
	return fields, masterKeyChanged
}

func equalDestinations(a, b []BackupDestination) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func equalWebhooks(a, b []BackupWebhook) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// ReplaceConfigAtomic writes encoded config bytes to a temporary file in the same directory,
// fsyncs it, preserves the existing file mode (or 0600), and atomically replaces path.
func ReplaceConfigAtomic(path string, encoded []byte) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve config path: %w", err)
	}
	perm := os.FileMode(configFilePerm)
	if st, statErr := os.Stat(absPath); statErr == nil {
		perm = st.Mode().Perm()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat config file: %w", statErr)
	}
	dir := filepath.Dir(absPath)
	tmpFile, err := os.CreateTemp(dir, ".config.json.edit-*")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(encoded); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		return fmt.Errorf("replace config file: %w", err)
	}
	cleanup = false
	return nil
}

// CheckWritable verifies that the current process can create temporary files in config.json's
// directory and open config.json for writing.
func CheckWritable(path string) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(absPath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	_ = f.Close()
	tmp, err := os.CreateTemp(filepath.Dir(absPath), ".config.probe-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(name)
	return nil
}
