package updater

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, p, s string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0700))
	must(t, os.WriteFile(p, []byte(s), 0600))
}

func TestEndpoints(t *testing.T) {
	for input, want := range map[string]string{":8080": "127.0.0.1:8080", "0.0.0.0:81": "127.0.0.1:81", "[::]:81": "[::1]:81", "[::1]:80": "[::1]:80", "bad": "", ":0": "", ":65536": ""} {
		got, err := endpoint(input)
		if got != want || (err == nil) != (want != "") {
			t.Fatal(input, got, err)
		}
	}
	a := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080}
	if procAddr(a, false) != "0100007F:1F90" || procAddr(a, true) != "0000000000000000FFFF00000100007F:1F90" {
		t.Fatal(a)
	}
}

func TestCopyPreservesProjectStorage(t *testing.T) {
	for _, art := range []string{"data/artifacts", "data/nested/projects", "separate"} {
		t.Run(art, func(t *testing.T) {
			i := installation(t.TempDir())
			put(t, i.path("config.json"), `{"artifact_dir":"`+art+`"}`)
			put(t, i.path("data", "db"), "old")
			cfg, err := i.config(i.path("config.json"))
			must(t, err)
			for _, p := range cfg.protected {
				put(t, p+"/entry", "old")
			}
			dst := i.path("backup", "data")
			must(t, os.Mkdir(i.path("backup"), 0700))
			must(t, copyData(i.path("data"), dst, cfg.protected, false))
			for _, p := range cfg.protected {
				if exists(i.path("backup", strings.TrimPrefix(p, string(i)+"/"))) {
					t.Fatal("copied live template store")
				}
				put(t, p+"/entry", "live")
			}
			put(t, i.path("data", "db"), "new")
			put(t, i.path("data", "extra"), "new")
			must(t, copyData(dst, i.path("data"), cfg.protected, true))
			for _, p := range cfg.protected {
				if textFile(p+"/entry") != "live" {
					t.Fatal("template overwritten")
				}
			}
			if textFile(i.path("data", "db")) != "old" || exists(i.path("data", "extra")) {
				t.Fatal("platform not restored")
			}
		})
	}
}

func TestUntrustedPathsAndCorruption(t *testing.T) {
	i := installation(t.TempDir())
	for _, n := range platform {
		put(t, i.path(n), "old")
	}
	must(t, os.Remove(i.path("data")))
	put(t, i.path("data", "db"), "db")
	sum, err := snapshotDigest(string(i))
	must(t, err)
	if err = verifyDigest(string(i), true); err == nil {
		t.Fatal("missing manifest")
	}
	if err = verifyDigest(string(i), false); err != nil {
		t.Fatal("legacy snapshots", err)
	}
	put(t, i.path("platform.sha256"), sum)
	put(t, i.path("data", "db"), "damaged")
	if verifyDigest(string(i), true) == nil {
		t.Fatal("corrupt")
	}
	must(t, os.Symlink(i.path("stackpier"), i.path("data", "link")))
	if _, err = snapshotDigest(string(i)); err == nil {
		t.Fatal("symlink in snapshot")
	}
	if _, err = resolve(string(i), "data/link"); err == nil {
		t.Fatal("symlink followed")
	}
	for _, cfg := range []string{`{"data_dir":"other"}`, `{"db_path":"outside"}`, `{"artifact_dir":"data"}`} {
		put(t, i.path("config.json"), cfg)
		if _, err = i.config(i.path("config.json")); err == nil {
			t.Fatal(cfg)
		}
	}
	if i.apply(string(i), "v0.3.4") == nil {
		t.Fatal("accepted arbitrary staging directory")
	}
}

func TestInstallerTimeout(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", "(sleep .4; touch late) & wait")
	cmd.Dir = dir
	if runInstaller(cmd) == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("installer not stopped")
	}
	time.Sleep(450 * time.Millisecond)
	if exists(dir + "/late") {
		t.Fatal("descendant survived rollback")
	}
}

func TestLockAndRecoveryProtection(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs private root-owned fixture")
	}
	i := installation(t.TempDir())
	must(t, os.Chmod(string(i), 0700))
	lock, err := i.lock()
	must(t, err)
	defer lock.Close()
	if second, err := i.lock(); err == nil {
		second.Close()
		t.Fatal("parallel lock")
	}
	put(t, i.path("VERSION"), "v0.3.0")
	ack := func(any) { t.Fatal("unexpected acknowledgement") }
	for _, v := range []string{"v0.3.0", "v0.2.0", "v1.0.0-pre", "../v1.0.0"} {
		if i.perform(v, "", ack) == nil {
			t.Fatal("accepted", v)
		}
	}
	put(t, i.path(statusFile), `{"status":"recovery_required"}`)
	if i.perform("v0.3.1", "", ack) == nil {
		t.Fatal("accepted while blocked")
	}
	put(t, i.path(pending), "../outside\n")
	if i.recover() == nil || !exists(i.path(pending)) {
		t.Fatal("recovery marker cleared")
	}
	if i.request(`{"action":"list"}`, ack) == nil {
		t.Fatal("lock bypassed")
	}
}

func TestSnapshotScope(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs private root-owned fixture")
	}
	i := installation(t.TempDir())
	for _, n := range append(append([]string{}, platform...), workers...) {
		if n != "data" {
			put(t, i.path(n), "old")
		}
	}
	put(t, i.path("config.json"), "{}")
	put(t, i.path("VERSION"), "v0.3.3")
	put(t, i.path("data", "marker"), "old")
	put(t, i.path("data", ".stackpier-backup-used"), "live-store")
	put(t, i.path("workload-backups", "payload"), "business")
	put(t, i.path("data", "artifacts", "file"), "template")
	dir := i.path("backups", "backup-v0.3.3-abcdef12")
	put(t, dir+"/incomplete", "")
	must(t, i.snapshot(dir, "updater", true))
	if exists(dir+"/data/.stackpier-backup-used") || exists(dir+"/workload-backups") {
		t.Fatal("private backup data copied into platform snapshot")
	}
	must(t, verifyDigest(dir, true))
	list, err := i.backups(true, "")
	must(t, err)
	if len(list) != 1 || list[0].Delete || list[0].Restore || !list[0].Templates {
		t.Fatal(list)
	}
	put(t, i.path("data", "marker"), "new")
	put(t, i.path("data", "artifacts", "file"), "new template")
	put(t, i.path("config.json"), `{"master_key":"current"}`)
	put(t, i.path(runner), "current")
	must(t, i.manual(dir))
	if textFile(i.path("data", ".stackpier-backup-used")) != "live-store" || textFile(i.path("workload-backups", "payload")) != "business" {
		t.Fatal("rollback erased business data or downgraded marker")
	}
	if textFile(i.path("data", "marker")) != "old" || textFile(i.path("data", "artifacts", "file")) != "new template" ||
		textFile(i.path(runner)) != "current" || !strings.Contains(textFile(i.path("config.json")), "current") ||
		!exists(i.path("data", ".stackpier-restored")) {
		t.Fatal("manual restore scope")
	}
	put(t, dir+"/updater/"+runner, "tampered")
	if i.recover() == nil || !i.blocked() {
		t.Fatal("unsafe recovery")
	}
	if err := os.RemoveAll(dir + "/updater"); err != nil {
		t.Fatal(err)
	}
	if i.recover() == nil || !i.blocked() {
		t.Fatal("ignored missing updater")
	}
}

func TestCertificateSnapshotRequiresManifestWithoutUpdater(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs private root-owned fixture")
	}
	i := installation(t.TempDir())
	put(t, i.path("config.json"), "{}")
	put(t, i.path("VERSION"), "v0.7.1")
	put(t, i.path(unit), "fixture")
	put(t, i.path("stackpier"), "\x7fELF\x02\x01")
	must(t, os.Chmod(i.path("stackpier"), 0700))
	db, err := store.Open(t.Context(), i.path("data", "stackpier.db"))
	must(t, err)
	must(t, material.New(db, i.path("data")).Initialize())
	must(t, db.Close())
	dir := i.path("backups", "backup-v0.7.1-12345678")
	put(t, dir+"/incomplete", "")
	must(t, i.snapshot(dir, "", false))
	if reason := i.compatibility(dir, "v0.7.1", false); reason != "" {
		t.Fatal("valid snapshot rejected", reason)
	}
	// Recompute the digest after injecting a future schema version, so rejection
	// must come from the schema contract rather than a missing or stale digest.
	bad := i.path("backups", "backup-v0.7.1-87654321")
	put(t, bad+"/incomplete", "")
	must(t, i.snapshot(bad, "", false))
	badDB, openErr := sql.Open("sqlite", bad+"/data/stackpier.db")
	must(t, openErr)
	_, updateErr := badDB.Exec("UPDATE stackpier_metadata SET schema_version=999 WHERE id=1")
	must(t, updateErr)
	must(t, badDB.Close())
	digest, digestErr := snapshotDigest(bad)
	must(t, digestErr)
	put(t, bad+"/platform.sha256", digest)
	if reason := i.compatibility(bad, "v0.7.1", false); reason != CertificateSnapshotInvalid {
		t.Fatalf("future schema with valid digest not rejected: %q", reason)
	}
	must(t, os.Remove(dir+"/platform.sha256"))
	for _, verify := range []bool{false, true} {
		if reason := i.compatibility(dir, "v0.7.1", verify); reason == "" {
			t.Fatal("missing digest allowed", verify)
		}
	}
	if err = i.checkRecoveryDigest(dir, ""); err == nil || err.Error() != "备份校验失败" || !exists(i.path(pending)) {
		t.Fatal("missing manifest did not block automatic recovery", err)
	}
}

func TestDefaultBackupDirectory(t *testing.T) {
	i := installation(t.TempDir())
	uid, gid := os.Geteuid(), os.Getegid()
	path := i.path("workload-backups")
	put(t, i.path("config.json"), `{"workload_backup_dir":"/mnt/private"}`)
	must(t, i.prepareBackupStorage(uid, gid))
	if exists(path) {
		t.Fatal("created unrelated default for custom path")
	}
	put(t, i.path("config.json"), "{}")
	must(t, i.prepareBackupStorage(uid, gid))
	info, err := os.Stat(path)
	must(t, err)
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatal(info.Mode())
	}
	must(t, os.Chmod(path, 0750))
	put(t, path+"/existing", "unowned")
	must(t, i.prepareBackupStorage(uid, gid))
	info, err = os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0750 || textFile(path+"/existing") != "unowned" {
		t.Fatal("changed existing directory")
	}
	must(t, os.Rename(path, path+"-missing"))
	put(t, i.path("data", ".stackpier-backup-used"), "existing")
	must(t, i.prepareBackupStorage(uid, gid))
	if exists(path) {
		t.Fatal("initialized missing bound store")
	}
	if err = i.perform("v0.6.1", i.path("backups", "old"), func(any) { t.Fatal("acknowledged old snapshot") }); err == nil {
		t.Fatal("unsafe downgrade")
	}
}

func TestValidateCandidateConfig(t *testing.T) {
	i := installation(t.TempDir())
	oldRaw := []byte(`{"listen_addr":"127.0.0.1:8080","data_dir":"./data","db_path":"./data/stackpier.db","artifact_dir":"./data/artifacts","master_key":"0123456789abcdef0123456789abcdef"}` + "\n")
	validNew := []byte(`{"listen_addr":"127.0.0.1:8081","data_dir":"./data","db_path":"./data/stackpier.db","artifact_dir":"./data/artifacts","master_key":"0123456789abcdef0123456789abcdef","monitor_retention_days":14}` + "\n")
	if err := i.validateCandidateConfig(oldRaw, validNew); err != nil {
		t.Fatalf("expected valid candidate config, got %v", err)
	}
	for name, bad := range map[string]string{
		"change_data_dir": `{"listen_addr":"127.0.0.1:8080","data_dir":"./other","db_path":"./data/stackpier.db","artifact_dir":"./data/artifacts","master_key":"0123456789abcdef0123456789abcdef"}`,
		"change_db_path":  `{"listen_addr":"127.0.0.1:8080","data_dir":"./data","db_path":"./data/other.db","artifact_dir":"./data/artifacts","master_key":"0123456789abcdef0123456789abcdef"}`,
		"ephemeral_port":  `{"listen_addr":"127.0.0.1:0","data_dir":"./data","db_path":"./data/stackpier.db","artifact_dir":"./data/artifacts","master_key":"0123456789abcdef0123456789abcdef"}`,
		"cert_overlap":    `{"listen_addr":"127.0.0.1:8080","data_dir":"./data","db_path":"./data/stackpier.db","artifact_dir":"./data/cert/sub","master_key":"0123456789abcdef0123456789abcdef"}`,
	} {
		if err := i.validateCandidateConfig(oldRaw, []byte(bad)); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
}
