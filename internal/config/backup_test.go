package config_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/config"
)

func TestBackupUsageIsMonotonic(t *testing.T) {
	marker := config.Config{DataDir: t.TempDir()}
	if previous, err := marker.BackupStoreID(); err != nil || previous != "" || marker.MarkBackupUsed("") == nil {
		t.Fatal("empty store admitted")
	}
	if _, err := os.Stat(filepath.Join(marker.DataDir, config.BackupUsageFile)); !os.IsNotExist(err) {
		t.Fatal("read or failed registration left a usage marker")
	}
	id := uuid.NewString()
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- marker.MarkBackupUsed(id) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if marker.MarkBackupUsed(uuid.NewString()) == nil {
		t.Fatal("overwrote prior store identity")
	}
	if previous, err := marker.BackupStoreID(); err != nil || previous != id {
		t.Fatalf("store identity %q, err %v", previous, err)
	}
	if err := os.WriteFile(filepath.Join(marker.DataDir, config.BackupUsageFile), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := marker.BackupStoreID(); err == nil || marker.MarkBackupUsed(id) == nil {
		t.Fatal("damaged marker accepted as unused")
	}
}

func TestBackupConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	root := filepath.ToSlash(filepath.Join(dir, "business"))
	load := func(fields string, valid bool) config.Config {
		t.Helper()
		raw := strings.ReplaceAll(`{"master_key":"key",`+fields+`}`, "$root", root)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := config.LoadOrCreate(path)
		if (err == nil) != valid || err != nil && strings.Contains(err.Error(), "TOKEN") {
			t.Fatalf("accept=%v config=%q: %v", valid, fields, err)
		}
		return cfg
	}
	cfg := load(`"workload_backup_dir":"$root","backup_independent_dir":"$root-indep","backup_independent_mount_point":"$root-indep","backup_independent_expected_device":"dev-indep","backup_independent_min_free_bytes":2048,"backup_limits":{"max_item_bytes":5368709120,"archive_timeout_sec":7200},
 "backup_destinations":[{"id":"remote","kind":"mount","path":"$root-disk/a","expected_device":"dev","mount_point":"$root-disk","min_free_bytes":1024}],
 "backup_webhooks":[{"id":"ops","url":"https://host.example/TOKEN","credential_file":"$root-keys/token","allowed_cidrs":["192.0.2.0/24"]}]`, true)
	b, err := json.Marshal(cfg)
	if err != nil || !strings.Contains(string(b), `"max_item_bytes":5368709120`) || !strings.Contains(string(b), `"max_entries":100000`) ||
		!strings.Contains(string(b), `"archive_timeout_sec":7200`) || !strings.Contains(string(b), `"backup_independent_dir"`) ||
		strings.Contains(fmt.Sprint(cfg), "TOKEN") {
		t.Fatalf("missing limits or credential not redacted: %v", err)
	}
	singleCfg := load(`"workload_backup_dir":"$root","backup_independent_dir":""`, true)
	if singleCfg.BackupIndependentDir != "" || singleCfg.BackupLimits.ArchiveTimeoutSec != 3600 {
		t.Fatalf("unexpected single disk defaults: %+v", singleCfg)
	}
	for _, invalid := range []string{
		`"workload_backup_dir":"relative"`, `"workload_backup_dir":"$root/../data/backups"`, `"workload_backup_dir":"$root/../backups/nested"`,
		`"workload_backup_dir":"$root","db_path":"$root/app.db"`, `"workload_backup_dir":"$root","artifact_dir":"$root/templates"`,
		`"workload_backup_dir":"$root","backup_independent_dir":"relative"`,
		`"workload_backup_dir":"$root","backup_independent_dir":"$root"`,
		`"workload_backup_dir":"$root","backup_independent_dir":"$root/nested"`,
		`"workload_backup_dir":"$root/nested","backup_independent_dir":"$root"`,
		`"workload_backup_dir":"$root","backup_independent_dir":"$root-indep","backup_independent_mount_point":"$root-indep"`,
		`"workload_backup_dir":"$root","backup_independent_dir":"$root-indep","backup_independent_expected_device":"dev","backup_independent_mount_point":"$root-other"`,
		`"workload_backup_dir":"$root","backup_independent_dir":"$root-indep","backup_independent_min_free_bytes":-1`,
		`"workload_backup_dir":"$root","backup_destinations":[{"id":"d","kind":"sync","path":"$root/nested","min_free_bytes":1}]`,
		`"backup_destinations":[{"id":"d","kind":"mount","path":"$root","min_free_bytes":1}]`,
		`"backup_destinations":[{"id":"d","kind":"bad","path":"$root","min_free_bytes":1}]`,
		`"backup_destinations":[{"id":"d","kind":"sync","path":"$root","min_free_bytes":1},{"id":"d","kind":"sync","path":"$root2","min_free_bytes":1}]`,
		`"backup_limits":{"bad":1}`, `"backup_limits":{"min_free_bytes":null}`, `"backup_limits":{"export_timeout_sec":9223372037}`,
		`"backup_limits":{"archive_timeout_sec":0}`, `"backup_limits":{"archive_timeout_sec":9223372037}`,
		`"backup_limits":{"fetch_concurrency":0}`, `"backup_limits":{"max_entries":-1}`, `"backup_destinations":null`,
		`"backup_webhooks":[{"id":"ops","url":"http://host.example/TOKEN","allowed_cidrs":["192.0.2.0/24"]}]`,
		`"backup_webhooks":[{"id":"ops","url":"https://host.example/TOKEN","allowed_cidrs":["bad"]}]`,
		`"backup_webhooks":[{"id":"ops","url":"https://host.example/TOKEN","allowed_cidrs":[]}]`,
		`"workload_backup_dir":"$root","backup_webhooks":[{"id":"ops","url":"https://host.example/TOKEN","credential_file":"$root/token","allowed_cidrs":["192.0.2.0/24"]}]`,
	} {
		load(invalid, false)
	}
}
