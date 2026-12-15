package config_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
)

var lowerHex64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestTemplateStoragePaths(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.json")
	for _, tc := range []struct {
		root, db string
		ok       bool
	}{
		{"projects", "data/app.db", true}, {"data/nested/projects", "data/app.db", true}, {"data", "data/app.db", false},
		{"projects", "projects/service/app.db", false}, {".", "app.db", false}, {"data/.stackpier-restored", "data/app.db", false},
	} {
		raw, _ := json.Marshal(map[string]string{"master_key": "test", "artifact_dir": tc.root, "db_path": tc.db})
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := config.LoadOrCreate(file)
		if tc.ok != (err == nil) || tc.ok && cfg.ArtifactDir != filepath.Join(dir, tc.root) {
			t.Fatalf("root=%s db=%s err=%v", tc.root, tc.db, err)
		}
	}
}

func TestConcurrentFirstLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	type result struct {
		cfg     config.Config
		created bool
		err     error
	}
	const clients = 32
	results := make(chan result, clients)
	start := make(chan struct{})
	for range clients {
		go func() { <-start; c, created, err := config.LoadOrCreate(path); results <- result{c, created, err} }()
	}
	close(start)
	var keys []string
	creators := 0
	for range clients {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
		}
		keys = append(keys, r.cfg.MasterKey)
		if r.created {
			creators++
		}
	}
	winner, _, err := config.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if key != winner.MasterKey {
			t.Error("caller received superseded key")
			break
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("config directory contains %d entries, err=%v", len(entries), err)
	}
	if creators != 1 {
		t.Fatalf("creators=%d", creators)
	}
}

func TestDefaultPath_NextToExecutable(t *testing.T) {
	t.Parallel()

	got, err := config.DefaultPath()
	if err != nil {
		t.Fatalf("DefaultPath() returned error: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("DefaultPath() = %q, want absolute path", got)
	}
	if filepath.Base(got) != "config.json" {
		t.Fatalf("filepath.Base(DefaultPath()) = %q, want %q", filepath.Base(got), "config.json")
	}

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	absExe, err := filepath.Abs(exePath)
	if err != nil {
		t.Fatalf("filepath.Abs(%q) failed: %v", exePath, err)
	}
	want := filepath.Join(filepath.Dir(absExe), "config.json")
	if got != want {
		t.Fatalf("DefaultPath() = %q, want %q", got, want)
	}
}

func TestLoadOrCreate_CreatesDefaultConfigWhenMissing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	cfg, created, err := config.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate(%q) failed: %v", cfgPath, err)
	}
	if cfg.ComposeWaitTimeoutSec != 120 {
		t.Fatalf("compose wait default = %d", cfg.ComposeWaitTimeoutSec)
	}
	if !created {
		t.Fatalf("created = false, want true on first creation")
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", cfgPath, err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("created config file mode = %v, want regular file", info.Mode())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config file perm = %04o, want 0600", info.Mode().Perm())
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) failed: %v", dir, err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("unexpected files in config dir: %v", entries)
	}

	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", cfgPath, err)
	}
	var diskMap map[string]any
	if err := json.Unmarshal(rawBytes, &diskMap); err != nil {
		t.Fatalf("json.Unmarshal(generated config.json) failed: %v", err)
	}
	wantKeys := []string{
		"listen_addr",
		"data_dir",
		"db_path",
		"master_key",
		"max_artifact_size_bytes",
		"monitor_default_interval_sec",
		"monitor_retention_days",
		"deploy_timeout_sec", "compose_wait_timeout_sec",
		"probe_timeout_sec",
		"task_max_concurrency",
		"task_output_max_bytes",
		"workload_backup_dir", "backup_destinations", "backup_webhooks", "backup_limits",
	}
	if len(diskMap) != len(wantKeys) {
		t.Fatalf("generated config.json has %d keys, want %d: %v", len(diskMap), len(wantKeys), diskMap)
	}
	for _, key := range wantKeys {
		if _, ok := diskMap[key]; !ok {
			t.Fatalf("generated config.json missing key %q", key)
		}
	}
	if diskMap["data_dir"] != "./data" {
		t.Fatalf("on-disk data_dir = %v, want %q", diskMap["data_dir"], "./data")
	}
	if diskMap["db_path"] != "./data/stackpier.db" {
		t.Fatalf("on-disk db_path = %v, want %q", diskMap["db_path"], "./data/stackpier.db")
	}

	if !lowerHex64Pattern.MatchString(cfg.MasterKey) {
		t.Fatalf("MasterKey = %q, want 64 lowercase hex characters", cfg.MasterKey)
	}
	if cfg.ListenAddr != ":8080" {
		t.Fatalf("ListenAddr = %q, want %q", cfg.ListenAddr, ":8080")
	}

	wantDataDir := filepath.Join(dir, "data")
	wantDBPath := filepath.Join(wantDataDir, "stackpier.db")
	if !filepath.IsAbs(cfg.DataDir) || cfg.DataDir != wantDataDir {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, wantDataDir)
	}
	if !filepath.IsAbs(cfg.DBPath) || cfg.DBPath != wantDBPath {
		t.Fatalf("DBPath = %q, want %q", cfg.DBPath, wantDBPath)
	}
	if cfg.MaxArtifactSizeBytes != 1073741824 {
		t.Fatalf("MaxArtifactSizeBytes = %d, want 1073741824", cfg.MaxArtifactSizeBytes)
	}
	if cfg.MonitorDefaultIntervalSec != 30 {
		t.Fatalf("MonitorDefaultIntervalSec = %d, want 30", cfg.MonitorDefaultIntervalSec)
	}
	if cfg.MonitorRetentionDays != 7 {
		t.Fatalf("MonitorRetentionDays = %d, want 7", cfg.MonitorRetentionDays)
	}
	if cfg.ProbeTimeoutSec != 10 {
		t.Fatalf("ProbeTimeoutSec = %d, want 10", cfg.ProbeTimeoutSec)
	}
	if cfg.TaskMaxConcurrency != 4 {
		t.Fatalf("TaskMaxConcurrency = %d, want 4", cfg.TaskMaxConcurrency)
	}
	if cfg.TaskOutputMaxBytes != 524288 {
		t.Fatalf("TaskOutputMaxBytes = %d, want 524288", cfg.TaskOutputMaxBytes)
	}

	redacted := cfg.RedactedString()
	if !strings.Contains(redacted, "master_key=[REDACTED]") {
		t.Fatalf("RedactedString() = %q, want to contain master_key=[REDACTED]", redacted)
	}
	if strings.Contains(redacted, cfg.MasterKey) {
		t.Fatalf("RedactedString() leaked MasterKey")
	}
	formatted := fmt.Sprint(cfg)
	if !strings.Contains(formatted, "master_key=[REDACTED]") || strings.Contains(formatted, cfg.MasterKey) {
		t.Fatalf("fmt.Sprint(cfg) = %q, must redact MasterKey", formatted)
	}

	cfg2, created2, err := config.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("second LoadOrCreate(%q) failed: %v", cfgPath, err)
	}
	if created2 {
		t.Fatalf("second call created = true, want false")
	}
	if !reflect.DeepEqual(cfg2, cfg) {
		t.Fatalf("second LoadOrCreate returned %+v, want %+v", cfg2, cfg)
	}

	otherCfg, otherCreated, err := config.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("other LoadOrCreate failed: %v", err)
	}
	if !otherCreated {
		t.Fatalf("other call created = false, want true")
	}
	if otherCfg.MasterKey == cfg.MasterKey {
		t.Fatalf("two generated configs produced identical MasterKey")
	}
}

func TestLoadOrCreate_RejectsInvalidConfigsWithoutOverwriting(t *testing.T) {
	t.Parallel()

	const sentinelSecret = "super-secret-master-key-do-not-leak"

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "missing master_key",
			raw:  `{}`,
		},
		{
			name: "empty master_key",
			raw:  `{"master_key": ""}`,
		},
		{
			name: "whitespace master_key",
			raw:  `{"master_key": "   \t\n  "}`,
		},
		{
			name: "null master_key",
			raw:  `{"master_key": null}`,
		},
		{
			name: "broken json syntax",
			raw:  `{`,
		},
		{
			name: "empty file",
			raw:  ``,
		},
		{
			name: "top-level null",
			raw:  `null`,
		},
		{
			name: "top-level array",
			raw:  `[]`,
		},
		{
			name: "unknown json field",
			raw:  `{"master_key": "` + sentinelSecret + `", "unexpected_field": 1}`,
		},
		{
			name: "trailing json value",
			raw:  `{"master_key": "` + sentinelSecret + `"} {"extra": true}`,
		},
		{
			name: "trailing garbage",
			raw:  `{"master_key": "` + sentinelSecret + `"} garbage`,
		},
		{
			name: "explicit empty listen_addr",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": ""}`,
		},
		{
			name: "explicit whitespace listen_addr",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": "   "}`,
		},
		{
			name: "invalid listen_addr without port",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": "127.0.0.1"}`,
		},
		{
			name: "invalid listen_addr empty port",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": ":"}`,
		},
		{
			name: "invalid listen_addr non-numeric port",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": ":abc"}`,
		},
		{
			name: "invalid listen_addr port above 65535",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": ":65536"}`,
		},
		{
			name: "invalid listen_addr negative port",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": ":-1"}`,
		},
		{
			name: "invalid listen_addr host whitespace",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": "127.0.0.1 :8080"}`,
		},
		{
			name: "invalid listen_addr url scheme",
			raw:  `{"master_key": "` + sentinelSecret + `", "listen_addr": "http://127.0.0.1:8080"}`,
		},
		{
			name: "explicit empty data_dir",
			raw:  `{"master_key": "` + sentinelSecret + `", "data_dir": ""}`,
		},
		{
			name: "explicit whitespace data_dir",
			raw:  `{"master_key": "` + sentinelSecret + `", "data_dir": "  \t "}`,
		},
		{
			name: "explicit empty db_path",
			raw:  `{"master_key": "` + sentinelSecret + `", "db_path": ""}`,
		},
		{
			name: "explicit whitespace db_path",
			raw:  `{"master_key": "` + sentinelSecret + `", "db_path": "   "}`,
		},
		{
			name: "explicit null optional field",
			raw:  `{"master_key": "` + sentinelSecret + `", "probe_timeout_sec": null}`,
		},
		{
			name: "invalid compose readiness timeout", raw: `{"master_key": "` + sentinelSecret + `", "compose_wait_timeout_sec": 0}`,
		}, {
			name: "deploy_timeout_sec zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "deploy_timeout_sec": 0}`,
		}, {
			name: "deploy_timeout_sec overflow",
			raw:  `{"master_key": "` + sentinelSecret + `", "deploy_timeout_sec": 9223372037}`,
		}, {
			name: "probe_timeout_sec zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "probe_timeout_sec": 0}`,
		},
		{
			name: "probe_timeout_sec negative",
			raw:  `{"master_key": "` + sentinelSecret + `", "probe_timeout_sec": -1}`,
		},
		{
			name: "monitor_default_interval_sec below min 1",
			raw:  `{"master_key": "` + sentinelSecret + `", "monitor_default_interval_sec": 1}`,
		},
		{
			name: "monitor_default_interval_sec below min 4",
			raw:  `{"master_key": "` + sentinelSecret + `", "monitor_default_interval_sec": 4}`,
		},
		{
			name: "monitor_default_interval_sec zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "monitor_default_interval_sec": 0}`,
		},
		{
			name: "monitor_retention_days zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "monitor_retention_days": 0}`,
		},
		{
			name: "monitor_retention_days negative",
			raw:  `{"master_key": "` + sentinelSecret + `", "monitor_retention_days": -3}`,
		},
		{
			name: "max_artifact_size_bytes below min 100",
			raw:  `{"master_key": "` + sentinelSecret + `", "max_artifact_size_bytes": 100}`,
		},
		{
			name: "max_artifact_size_bytes below min 1023",
			raw:  `{"master_key": "` + sentinelSecret + `", "max_artifact_size_bytes": 1023}`,
		},
		{
			name: "max_artifact_size_bytes zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "max_artifact_size_bytes": 0}`,
		},
		{
			name: "task_max_concurrency zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "task_max_concurrency": 0}`,
		},
		{
			name: "task_max_concurrency negative",
			raw:  `{"master_key": "` + sentinelSecret + `", "task_max_concurrency": -2}`,
		},
		{
			name: "task_output_max_bytes below min 100",
			raw:  `{"master_key": "` + sentinelSecret + `", "task_output_max_bytes": 100}`,
		},
		{
			name: "task_output_max_bytes below min 4095",
			raw:  `{"master_key": "` + sentinelSecret + `", "task_output_max_bytes": 4095}`,
		},
		{
			name: "task_output_max_bytes zero",
			raw:  `{"master_key": "` + sentinelSecret + `", "task_output_max_bytes": 0}`,
		},
		{
			name: "wrong type for integer field",
			raw:  `{"master_key": "` + sentinelSecret + `", "probe_timeout_sec": "10"}`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfgPath := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(cfgPath, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", cfgPath, err)
			}

			_, created, err := config.LoadOrCreate(cfgPath)
			if err == nil {
				t.Fatalf("LoadOrCreate(%q) succeeded, want error for %s", cfgPath, tc.name)
			}
			if created {
				t.Fatalf("created = true on error, want false")
			}
			if strings.Contains(err.Error(), sentinelSecret) {
				t.Fatalf("error message leaked master_key: %v", err)
			}

			after, readErr := os.ReadFile(cfgPath)
			if readErr != nil {
				t.Fatalf("os.ReadFile(%q) failed: %v", cfgPath, readErr)
			}
			if string(after) != tc.raw {
				t.Fatalf("invalid config file was modified: got %q, want %q", string(after), tc.raw)
			}
		})
	}
}

func TestLoadOrCreate_RejectsPathAndDirectoryErrors(t *testing.T) {
	t.Parallel()

	t.Run("empty path", func(t *testing.T) {
		t.Parallel()
		_, created, err := config.LoadOrCreate("   ")
		if err == nil {
			t.Fatal("LoadOrCreate with blank path succeeded, want error")
		}
		if created {
			t.Fatal("created = true, want false")
		}
	})

	t.Run("path is a directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, created, err := config.LoadOrCreate(dir)
		if err == nil {
			t.Fatalf("LoadOrCreate(%q) succeeded for directory, want error", dir)
		}
		if created {
			t.Fatal("created = true, want false")
		}
	})

	t.Run("missing parent directory", func(t *testing.T) {
		t.Parallel()
		missingParent := filepath.Join(t.TempDir(), "does-not-exist")
		cfgPath := filepath.Join(missingParent, "config.json")
		_, created, err := config.LoadOrCreate(cfgPath)
		if err == nil {
			t.Fatalf("LoadOrCreate(%q) succeeded with missing parent dir, want error", cfgPath)
		}
		if created {
			t.Fatal("created = true, want false")
		}
		if _, statErr := os.Stat(missingParent); !os.IsNotExist(statErr) {
			t.Fatalf("missing parent dir should not have been created: statErr=%v", statErr)
		}
	})

	t.Run("parent path is a regular file", func(t *testing.T) {
		t.Parallel()
		parentFile := filepath.Join(t.TempDir(), "not-a-dir")
		const content = "keep-untouched"
		if err := os.WriteFile(parentFile, []byte(content), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", parentFile, err)
		}

		_, created, err := config.LoadOrCreate(filepath.Join(parentFile, "config.json"))
		if err == nil {
			t.Fatal("LoadOrCreate succeeded when parent is a regular file, want error")
		}
		if created {
			t.Fatal("created = true, want false")
		}

		got, readErr := os.ReadFile(parentFile)
		if readErr != nil {
			t.Fatalf("os.ReadFile(%q) failed: %v", parentFile, readErr)
		}
		if string(got) != content {
			t.Fatalf("parent file modified: got %q, want %q", string(got), content)
		}
	})

	t.Run("unreadable config file permission error", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("POSIX chmod 0000 read restriction not applicable on Windows or root")
		}
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		const content = `{"master_key": "secret"}`
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", cfgPath, err)
		}
		if err := os.Chmod(cfgPath, 0o000); err != nil {
			t.Fatalf("os.Chmod(%q, 0000) failed: %v", cfgPath, err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(cfgPath, 0o600)
		})

		_, created, err := config.LoadOrCreate(cfgPath)
		if err == nil {
			t.Fatal("LoadOrCreate succeeded on unreadable file, want error")
		}
		if created {
			t.Fatal("created = true, want false")
		}
	})
}

func TestLoadOrCreate_ResolvesRelativePathsAgainstConfigDir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	otherCWD := filepath.Join(root, "other-cwd")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", sub, err)
	}
	if err := os.MkdirAll(otherCWD, 0o755); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", otherCWD, err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd() failed: %v", err)
	}
	if err := os.Chdir(otherCWD); err != nil {
		t.Fatalf("os.Chdir(%q) failed: %v", otherCWD, err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	t.Run("omitted db_path derives from relative data_dir against config dir", func(t *testing.T) {
		cfgPath := filepath.Join(sub, "config.json")
		raw := `{"master_key": "test-master-key", "data_dir": "./data"}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", cfgPath, err)
		}

		wantDataDir := filepath.Join(sub, "data")
		wantDBPath := filepath.Join(sub, "data", "stackpier.db")

		for _, inputPath := range []string{cfgPath, filepath.Join("..", "sub", "config.json")} {
			cfg, created, err := config.LoadOrCreate(inputPath)
			if err != nil {
				t.Fatalf("LoadOrCreate(%q) failed: %v", inputPath, err)
			}
			if created {
				t.Fatalf("LoadOrCreate(%q) created = true, want false", inputPath)
			}
			if cfg.DataDir != wantDataDir {
				t.Fatalf("LoadOrCreate(%q) DataDir = %q, want %q", inputPath, cfg.DataDir, wantDataDir)
			}
			if cfg.DBPath != wantDBPath {
				t.Fatalf("LoadOrCreate(%q) DBPath = %q, want %q", inputPath, cfg.DBPath, wantDBPath)
			}
		}
	})

	t.Run("explicit relative db_path resolves against config dir", func(t *testing.T) {
		nested := filepath.Join(root, "nested")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", nested, err)
		}
		cfgPath := filepath.Join(nested, "config.json")
		raw := `{"master_key": "test-master-key", "data_dir": "./var/data", "db_path": "./sqlite/custom.db"}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", cfgPath, err)
		}

		cfg, created, err := config.LoadOrCreate(cfgPath)
		if err != nil {
			t.Fatalf("LoadOrCreate(%q) failed: %v", cfgPath, err)
		}
		if created {
			t.Fatal("created = true, want false")
		}
		if cfg.DataDir != filepath.Join(nested, "var", "data") {
			t.Fatalf("DataDir = %q, want %q", cfg.DataDir, filepath.Join(nested, "var", "data"))
		}
		if cfg.DBPath != filepath.Join(nested, "sqlite", "custom.db") {
			t.Fatalf("DBPath = %q, want %q", cfg.DBPath, filepath.Join(nested, "sqlite", "custom.db"))
		}
	})

	t.Run("absolute data_dir and db_path remain unchanged", func(t *testing.T) {
		absTargetDir := filepath.Join(root, "abs-data")
		absTargetDB := filepath.Join(root, "abs-db", "custom.db")
		cfgPath := filepath.Join(root, "abs-config.json")
		raw := `{"master_key": "test-master-key", "data_dir": "` + filepath.ToSlash(absTargetDir) + `", "db_path": "` + filepath.ToSlash(absTargetDB) + `"}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", cfgPath, err)
		}

		cfg, created, err := config.LoadOrCreate(cfgPath)
		if err != nil {
			t.Fatalf("LoadOrCreate(%q) failed: %v", cfgPath, err)
		}
		if created {
			t.Fatal("created = true, want false")
		}
		if cfg.DataDir != absTargetDir {
			t.Fatalf("DataDir = %q, want %q", cfg.DataDir, absTargetDir)
		}
		if cfg.DBPath != absTargetDB {
			t.Fatalf("DBPath = %q, want %q", cfg.DBPath, absTargetDB)
		}
	})
}

func TestLoadOrCreate_AcceptsBoundaryMinimumsAndValidListenAddrs(t *testing.T) {
	t.Parallel()

	t.Run("minimum boundary values and trimmed master_key", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		raw := `{
			"listen_addr": "  127.0.0.1:9090  ",
			"master_key": "  custom-secret-key  ",
			"max_artifact_size_bytes": 1024,
			"monitor_default_interval_sec": 5,
			"monitor_retention_days": 1,
			"probe_timeout_sec": 1,
			"task_max_concurrency": 1,
			"task_output_max_bytes": 4096
		}   `
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", cfgPath, err)
		}

		cfg, created, err := config.LoadOrCreate(cfgPath)
		if err != nil {
			t.Fatalf("LoadOrCreate(%q) failed: %v", cfgPath, err)
		}
		if created {
			t.Fatal("created = true, want false")
		}
		if cfg.ListenAddr != "127.0.0.1:9090" {
			t.Fatalf("ListenAddr = %q, want %q", cfg.ListenAddr, "127.0.0.1:9090")
		}
		if cfg.MasterKey != "custom-secret-key" {
			t.Fatalf("MasterKey = %q, want %q", cfg.MasterKey, "custom-secret-key")
		}
		if cfg.DataDir != filepath.Join(dir, "data") {
			t.Fatalf("DataDir = %q, want %q", cfg.DataDir, filepath.Join(dir, "data"))
		}
		if cfg.DBPath != filepath.Join(dir, "data", "stackpier.db") {
			t.Fatalf("DBPath = %q, want %q", cfg.DBPath, filepath.Join(dir, "data", "stackpier.db"))
		}
		if cfg.MaxArtifactSizeBytes != 1024 {
			t.Fatalf("MaxArtifactSizeBytes = %d, want 1024", cfg.MaxArtifactSizeBytes)
		}
		if cfg.MonitorDefaultIntervalSec != 5 {
			t.Fatalf("MonitorDefaultIntervalSec = %d, want 5", cfg.MonitorDefaultIntervalSec)
		}
		if cfg.MonitorRetentionDays != 1 {
			t.Fatalf("MonitorRetentionDays = %d, want 1", cfg.MonitorRetentionDays)
		}
		if cfg.ProbeTimeoutSec != 1 {
			t.Fatalf("ProbeTimeoutSec = %d, want 1", cfg.ProbeTimeoutSec)
		}
		if cfg.TaskMaxConcurrency != 1 {
			t.Fatalf("TaskMaxConcurrency = %d, want 1", cfg.TaskMaxConcurrency)
		}
		if cfg.TaskOutputMaxBytes != 4096 {
			t.Fatalf("TaskOutputMaxBytes = %d, want 4096", cfg.TaskOutputMaxBytes)
		}
	})

	t.Run("valid listen_addr forms", func(t *testing.T) {
		t.Parallel()
		validAddrs := []string{
			":8080",
			"127.0.0.1:0",
			"0.0.0.0:65535",
			"[::1]:8080",
			"localhost:8080",
		}
		for _, addr := range validAddrs {
			addr := addr
			t.Run(addr, func(t *testing.T) {
				t.Parallel()
				cfgPath := filepath.Join(t.TempDir(), "config.json")
				raw := `{"master_key": "secret", "listen_addr": "` + addr + `"}`
				if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
					t.Fatalf("os.WriteFile failed: %v", err)
				}
				cfg, _, err := config.LoadOrCreate(cfgPath)
				if err != nil {
					t.Fatalf("LoadOrCreate rejected valid listen_addr %q: %v", addr, err)
				}
				if cfg.ListenAddr != addr {
					t.Fatalf("ListenAddr = %q, want %q", cfg.ListenAddr, addr)
				}
			})
		}
	})
}
