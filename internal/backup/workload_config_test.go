package backup_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestWorkloadBackupConfigAndEffectiveResolution(t *testing.T) {
	dbPath := t.TempDir() + "/app.db"
	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tplID := uuid.NewString()
	srvID := uuid.NewString()
	wlID := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,use_sudo,status,created_at,updated_at,host_key_fingerprint)
		VALUES(?,'h','192.0.2.1','root','password','s',0,'online','t','t','SHA256:x')`, srvID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO project_templates(template_name,template_id) VALUES('seaweed',?)`, tplID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
		VALUES(?,?,?,'sw','seaweedfs','docker_compose','{}','running','t','t')`, wlID, srvID, tplID); err != nil {
		t.Fatal(err)
	}

	def, err := backup.LoadWorkloadBackupConfig(t.Context(), db, wlID)
	if err != nil || def.Compression != "gzip" || def.CacheEnabled || def.Revision != 1 {
		t.Fatalf("unexpected defaults: %+v err=%v", def, err)
	}

	// Override for a 300 GiB uncompressed cached workload.
	saved, err := backup.SaveWorkloadBackupConfig(t.Context(), db, wlID, backup.WorkloadBackupConfigInput{
		Revision:          1,
		Compression:       "none",
		CacheEnabled:      true,
		MaxBytes:          300 << 30,
		ExportTimeoutSec:  10800,
		ArchiveTimeoutSec: 21600,
	})
	if err != nil || saved.Revision != 2 || saved.Compression != "none" || !saved.CacheEnabled {
		t.Fatalf("save failed: %+v err=%v", saved, err)
	}
	// Stale revision must be rejected.
	if _, err := backup.SaveWorkloadBackupConfig(t.Context(), db, wlID, backup.WorkloadBackupConfigInput{
		Revision:    1,
		Compression: "gzip",
	}); err == nil {
		t.Fatal("expected revision conflict")
	}

	eff := backup.ResolveEffectiveWorkloadBackupConfig(saved, backup.TemplateBackupConfig{
		TimeoutSec: 600,
		MaxBytes:   1 << 30,
	}, config.DefaultBackupLimits())
	if eff.Compression != "none" || !eff.CacheEnabled || eff.MaxBytes != 300<<30 || eff.ExportTimeoutSec != 10800 || eff.ArchiveTimeoutSec != 21600 {
		t.Fatalf("unexpected effective config: %+v", eff)
	}
}
