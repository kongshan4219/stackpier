package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultFileName = "config.json"

	DefaultListenAddr                  = ":8080"
	DefaultDataDir                     = "./data"
	DefaultDBFileName                  = "stackpier.db"
	DefaultDBPath                      = "./data/stackpier.db"
	DefaultMaxArtifactSizeBytes  int64 = 1 << 30 // 1 GiB of directory content
	DefaultMonitorIntervalSec          = 30
	DefaultMonitorRetentionDays        = 7
	DefaultDeployTimeoutSec            = 1800
	DefaultComposeWaitTimeoutSec       = 120
	DefaultProbeTimeoutSec             = 10
	DefaultTaskMaxConcurrency          = 4
	DefaultTaskOutputMaxBytes          = 512 * 1024 // 524288 (512 KiB)

	MinMaxArtifactSizeBytes = int64(1024)
	MinMonitorIntervalSec   = 5
	MinMonitorRetentionDays = 1
	MinProbeTimeoutSec      = 1
	MinTaskMaxConcurrency   = 1
	MinTaskOutputMaxBytes   = 4096

	masterKeyByteLength = 32
	configFilePerm      = 0o600
)

// Config holds the validated runtime configuration loaded from config.json.
type Config struct {
	ListenAddr                string              `json:"listen_addr"`
	DataDir                   string              `json:"data_dir"`
	DBPath                    string              `json:"db_path"`
	ArtifactDir               string              `json:"artifact_dir,omitempty"`
	MasterKey                 string              `json:"master_key"`
	MaxArtifactSizeBytes      int64               `json:"max_artifact_size_bytes"`
	MonitorDefaultIntervalSec int                 `json:"monitor_default_interval_sec"`
	MonitorRetentionDays      int                 `json:"monitor_retention_days"`
	DeployTimeoutSec          int                 `json:"deploy_timeout_sec"`
	ComposeWaitTimeoutSec     int                 `json:"compose_wait_timeout_sec"`
	ProbeTimeoutSec           int                 `json:"probe_timeout_sec"`
	TaskMaxConcurrency        int                 `json:"task_max_concurrency"`
	TaskOutputMaxBytes        int                 `json:"task_output_max_bytes"`
	WorkloadBackupDir               string              `json:"workload_backup_dir"`
	BackupIndependentDir            string              `json:"backup_independent_dir,omitempty"`
	BackupIndependentMountPoint     string              `json:"backup_independent_mount_point,omitempty"`
	BackupIndependentExpectedDevice string              `json:"backup_independent_expected_device,omitempty"`
	BackupIndependentMinFreeBytes   int64               `json:"backup_independent_min_free_bytes,omitempty"`
	BackupDestinations              []BackupDestination `json:"backup_destinations"`
	BackupWebhooks                  []BackupWebhook     `json:"backup_webhooks"`
	BackupLimits                    BackupLimits        `json:"backup_limits"`
}

type optionalField[T any] struct {
	Set   bool
	Value T
}

func (o *optionalField[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("must not be null")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(&o.Value)
}

type rawConfig struct {
	ListenAddr                optionalField[string]              `json:"listen_addr"`
	DataDir                   optionalField[string]              `json:"data_dir"`
	DBPath                    optionalField[string]              `json:"db_path"`
	ArtifactDir               optionalField[string]              `json:"artifact_dir,omitempty"`
	MasterKey                 optionalField[string]              `json:"master_key"`
	MaxArtifactSizeBytes      optionalField[int64]               `json:"max_artifact_size_bytes"`
	MonitorDefaultIntervalSec optionalField[int]                 `json:"monitor_default_interval_sec"`
	MonitorRetentionDays      optionalField[int]                 `json:"monitor_retention_days"`
	DeployTimeoutSec          optionalField[int]                 `json:"deploy_timeout_sec"`
	ComposeWaitTimeoutSec     optionalField[int]                 `json:"compose_wait_timeout_sec"`
	ProbeTimeoutSec           optionalField[int]                 `json:"probe_timeout_sec"`
	TaskMaxConcurrency        optionalField[int]                 `json:"task_max_concurrency"`
	TaskOutputMaxBytes        optionalField[int]                 `json:"task_output_max_bytes"`
	WorkloadBackupDir               optionalField[string]              `json:"workload_backup_dir"`
	BackupIndependentDir            optionalField[string]              `json:"backup_independent_dir,omitempty"`
	BackupIndependentMountPoint     optionalField[string]              `json:"backup_independent_mount_point,omitempty"`
	BackupIndependentExpectedDevice optionalField[string]              `json:"backup_independent_expected_device,omitempty"`
	BackupIndependentMinFreeBytes   optionalField[int64]               `json:"backup_independent_min_free_bytes,omitempty"`
	BackupDestinations              optionalField[[]BackupDestination] `json:"backup_destinations"`
	BackupWebhooks                  optionalField[[]BackupWebhook]     `json:"backup_webhooks"`
	BackupLimits                    optionalField[BackupLimits]        `json:"backup_limits"`
}

// DefaultPath returns the fixed config.json path alongside the running executable.
func DefaultPath() (string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	absExe, err := filepath.Abs(exePath)
	if err != nil {
		return "", fmt.Errorf("resolve absolute executable path: %w", err)
	}
	return filepath.Join(filepath.Dir(absExe), DefaultFileName), nil
}

// LoadOrCreate loads and validates config from path, atomically creating a default
// config.json (0600) with a random 32-byte hex master_key if the file does not exist.
func LoadOrCreate(path string) (Config, bool, error) {
	if strings.TrimSpace(path) == "" {
		return Config{}, false, errors.New("config path must not be empty")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return Config{}, false, fmt.Errorf("resolve config path: %w", err)
	}

	created := false
	info, err := os.Stat(absPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Config{}, false, fmt.Errorf("stat config file: %w", err)
		}
		err = createDefaultConfig(absPath)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return Config{}, false, err
		}
		created = err == nil
	} else if info.IsDir() {
		return Config{}, false, fmt.Errorf("config path %q is a directory", absPath)
	}

	cfg, err := loadAndValidate(absPath)
	if err != nil {
		return Config{}, false, err
	}
	return cfg, created, nil
}

// RedactedString returns a log-safe summary of the configuration with master_key masked.
func (c Config) RedactedString() string {
	return fmt.Sprintf(
		"listen_addr=%q data_dir=%q db_path=%q master_key=[REDACTED] max_artifact_size_bytes=%d monitor_default_interval_sec=%d monitor_retention_days=%d probe_timeout_sec=%d task_max_concurrency=%d task_output_max_bytes=%d",
		c.ListenAddr,
		c.DataDir,
		c.DBPath,
		c.MaxArtifactSizeBytes,
		c.MonitorDefaultIntervalSec,
		c.MonitorRetentionDays,
		c.ProbeTimeoutSec,
		c.TaskMaxConcurrency,
		c.TaskOutputMaxBytes,
	)
}

// String implements fmt.Stringer using RedactedString to prevent accidental secret leaks.
func (c Config) String() string {
	return c.RedactedString()
}

func createDefaultConfig(path string) error {
	masterKey, err := generateMasterKey()
	if err != nil {
		return err
	}

	defaultCfg := Config{
		WorkloadBackupDir:         defaultBackupDir(filepath.Dir(path)),
		BackupDestinations:        []BackupDestination{},
		BackupWebhooks:            []BackupWebhook{},
		BackupLimits:              DefaultBackupLimits(),
		ListenAddr:                DefaultListenAddr,
		DataDir:                   DefaultDataDir,
		DBPath:                    DefaultDBPath,
		MasterKey:                 masterKey,
		MaxArtifactSizeBytes:      DefaultMaxArtifactSizeBytes,
		MonitorDefaultIntervalSec: DefaultMonitorIntervalSec,
		MonitorRetentionDays:      DefaultMonitorRetentionDays,
		DeployTimeoutSec:          DefaultDeployTimeoutSec,
		ComposeWaitTimeoutSec:     DefaultComposeWaitTimeoutSec,
		ProbeTimeoutSec:           DefaultProbeTimeoutSec,
		TaskMaxConcurrency:        DefaultTaskMaxConcurrency,
		TaskOutputMaxBytes:        DefaultTaskOutputMaxBytes,
	}

	encoded, err := json.MarshalIndent(defaultCfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal default config: %w", err)
	}
	encoded = append(encoded, '\n')

	return writeFileAtomic(path, encoded, configFilePerm)
}

func generateMasterKey() (string, error) {
	buf := make([]byte, masterKeyByteLength)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate master_key: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, ".config.json.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(data); err != nil {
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
	if err := os.Link(tmpPath, path); err != nil {
		return fmt.Errorf("publish default config: %w", err)
	}

	return nil
}

func loadAndValidate(absPath string) (Config, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return Config{}, fmt.Errorf("read config file: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var raw *rawConfig
	if err := dec.Decode(&raw); err != nil {
		return Config{}, fmt.Errorf("decode config JSON: %w", err)
	}
	if raw == nil {
		return Config{}, errors.New("decode config JSON: top-level value must be a JSON object")
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return Config{}, errors.New("decode config JSON: unexpected trailing JSON value")
		}
		return Config{}, fmt.Errorf("decode config JSON trailing data: %w", err)
	}

	return validateAndResolve(raw, filepath.Dir(absPath))
}

func validateAndResolve(raw *rawConfig, configDir string) (Config, error) {
	cfg := Config{
		ListenAddr:                DefaultListenAddr,
		MaxArtifactSizeBytes:      DefaultMaxArtifactSizeBytes,
		MonitorDefaultIntervalSec: DefaultMonitorIntervalSec,
		MonitorRetentionDays:      DefaultMonitorRetentionDays,
		DeployTimeoutSec:          DefaultDeployTimeoutSec,
		ComposeWaitTimeoutSec:     DefaultComposeWaitTimeoutSec,
		ProbeTimeoutSec:           DefaultProbeTimeoutSec,
		TaskMaxConcurrency:        DefaultTaskMaxConcurrency,
		TaskOutputMaxBytes:        DefaultTaskOutputMaxBytes,
	}

	if raw.ListenAddr.Set {
		v := strings.TrimSpace(raw.ListenAddr.Value)
		if v == "" {
			return Config{}, errors.New("invalid listen_addr: must not be empty")
		}
		if err := validateListenAddr(v); err != nil {
			return Config{}, err
		}
		cfg.ListenAddr = v
	}

	dataDirRaw := DefaultDataDir
	if raw.DataDir.Set {
		v := strings.TrimSpace(raw.DataDir.Value)
		if v == "" {
			return Config{}, errors.New("invalid data_dir: must not be empty")
		}
		dataDirRaw = v
	}
	cfg.DataDir = resolvePath(configDir, dataDirRaw)

	if raw.DBPath.Set {
		v := strings.TrimSpace(raw.DBPath.Value)
		if v == "" {
			return Config{}, errors.New("invalid db_path: must not be empty")
		}
		cfg.DBPath = resolvePath(configDir, v)
	} else {
		cfg.DBPath = filepath.Join(cfg.DataDir, DefaultDBFileName)
	}

	cfg.ArtifactDir = filepath.Join(cfg.DataDir, "artifacts")
	if raw.ArtifactDir.Set {
		v := strings.TrimSpace(raw.ArtifactDir.Value)
		if v == "" {
			return Config{}, errors.New("invalid artifact_dir: must not be empty")
		}
		cfg.ArtifactDir = resolvePath(configDir, v)
	}
	for _, protected := range []string{cfg.DataDir, cfg.DBPath, cfg.DBPath + "-wal", cfg.DBPath + "-journal", cfg.DBPath + "-shm", cfg.DBPath + ".lock", filepath.Join(configDir, DefaultFileName),
		filepath.Join(cfg.DataDir, ".stackpier-restored"), filepath.Join(cfg.DataDir, ".stackpier.lock"), filepath.Join(cfg.DataDir, ".env-history.key"), filepath.Join(cfg.DataDir, BackupUsageFile)} {
		if rel, err := filepath.Rel(cfg.ArtifactDir, protected); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return Config{}, errors.New("artifact_dir must not contain configuration or storage")
		}
	}
	if !raw.MasterKey.Set {
		return Config{}, errors.New("invalid master_key: required")
	}
	masterKey := strings.TrimSpace(raw.MasterKey.Value)
	if masterKey == "" {
		return Config{}, errors.New("invalid master_key: must not be empty")
	}
	cfg.MasterKey = masterKey

	if raw.MaxArtifactSizeBytes.Set {
		if raw.MaxArtifactSizeBytes.Value < MinMaxArtifactSizeBytes {
			return Config{}, fmt.Errorf("invalid max_artifact_size_bytes: must be >= %d", MinMaxArtifactSizeBytes)
		}
		cfg.MaxArtifactSizeBytes = raw.MaxArtifactSizeBytes.Value
	}

	if raw.MonitorDefaultIntervalSec.Set {
		if raw.MonitorDefaultIntervalSec.Value < MinMonitorIntervalSec {
			return Config{}, fmt.Errorf("invalid monitor_default_interval_sec: must be >= %d", MinMonitorIntervalSec)
		}
		cfg.MonitorDefaultIntervalSec = raw.MonitorDefaultIntervalSec.Value
	}

	if raw.MonitorRetentionDays.Set {
		if raw.MonitorRetentionDays.Value < MinMonitorRetentionDays {
			return Config{}, fmt.Errorf("invalid monitor_retention_days: must be >= %d", MinMonitorRetentionDays)
		}
		cfg.MonitorRetentionDays = raw.MonitorRetentionDays.Value
	}

	if raw.DeployTimeoutSec.Set {
		if raw.DeployTimeoutSec.Value < 1 || int64(raw.DeployTimeoutSec.Value) > 9223372036 {
			return Config{}, errors.New("invalid deploy_timeout_sec")
		}
		cfg.DeployTimeoutSec = raw.DeployTimeoutSec.Value
	}
	if raw.ComposeWaitTimeoutSec.Set {
		if raw.ComposeWaitTimeoutSec.Value < 1 {
			return Config{}, errors.New("invalid compose_wait_timeout_sec")
		}
		cfg.ComposeWaitTimeoutSec = raw.ComposeWaitTimeoutSec.Value
	}
	if int64(cfg.ComposeWaitTimeoutSec) > 9223372036-int64(cfg.DeployTimeoutSec) {
		return Config{}, errors.New("invalid combined deployment timeout")
	}
	if raw.ProbeTimeoutSec.Set {
		if raw.ProbeTimeoutSec.Value < MinProbeTimeoutSec {
			return Config{}, fmt.Errorf("invalid probe_timeout_sec: must be >= %d", MinProbeTimeoutSec)
		}
		cfg.ProbeTimeoutSec = raw.ProbeTimeoutSec.Value
	}

	if raw.TaskMaxConcurrency.Set {
		if raw.TaskMaxConcurrency.Value < MinTaskMaxConcurrency {
			return Config{}, fmt.Errorf("invalid task_max_concurrency: must be >= %d", MinTaskMaxConcurrency)
		}
		cfg.TaskMaxConcurrency = raw.TaskMaxConcurrency.Value
	}

	if raw.TaskOutputMaxBytes.Set {
		if raw.TaskOutputMaxBytes.Value < MinTaskOutputMaxBytes {
			return Config{}, fmt.Errorf("invalid task_output_max_bytes: must be >= %d", MinTaskOutputMaxBytes)
		}
		cfg.TaskOutputMaxBytes = raw.TaskOutputMaxBytes.Value
	}

	if err := cfg.validateBackups(raw, configDir); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validateListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen_addr %q: %w", addr, err)
	}
	if strings.ContainsAny(host, " \t\r\n") {
		return fmt.Errorf("invalid listen_addr %q: host must not contain whitespace", addr)
	}
	if portStr == "" {
		return fmt.Errorf("invalid listen_addr %q: port must not be empty", addr)
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return fmt.Errorf("invalid listen_addr %q: port must be a valid integer between 0 and 65535", addr)
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("invalid listen_addr %q: port must be between 0 and 65535", addr)
	}
	return nil
}

func resolvePath(baseDir, rawPath string) string {
	normalized := filepath.FromSlash(rawPath)
	if filepath.IsAbs(normalized) {
		return filepath.Clean(normalized)
	}
	return filepath.Join(baseDir, normalized)
}
