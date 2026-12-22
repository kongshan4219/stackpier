package api_test

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// The primary backup directory is offline, while a replica in a separate directory
// still has the v2 archive bytes. Opening the record and querying restore-options
// must transparently fall back to the surviving replica.
func TestLibraryRestoreFromReplicaWithDeletedSource(t *testing.T) {
	ctx := t.Context()
	host := &deadlineHost{site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{}}
	b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1})
	root := filepath.Dir(b.root)
	cfg := config.Config{
		DataDir: root, WorkloadBackupDir: filepath.Join(root, "primary"), BackupLimits: config.DefaultBackupLimits(),
		BackupDestinations: []config.BackupDestination{{ID: "other", Kind: "directory", Path: filepath.Join(root, "other"), MinFreeBytes: 1}},
	}
	cfg.BackupLimits.MinFreeBytes = 1
	for _, path := range []string{cfg.WorkloadBackupDir, cfg.BackupDestinations[0].Path} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	l, err := backup.OpenLibrary(ctx, b.db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.SetTemplates(b.rt.Projects)
	b.rt.Operations.SetBackupLibrary(l)
	b.handler = api.NewRouter("key", nil, func(m *http.ServeMux) {
		api.RegisterSystemdRoutes(m, b.rt)
		api.RegisterBackupWorkloadRoutes(m, b.rt, l)
		api.RegisterBackupLibraryRoutes(m, l)
	})

	writeV2Scripts(t, b.templatePath("one"), true)
	b.add("one", "v2")
	var templateID string
	var version int64
	if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&templateID, &version); err != nil {
		t.Fatal(err)
	}

	payload := "fixture"
	entry := backup.Entry{Type: "file", Path: "data/value", Size: int64(len(payload)), Mode: 0644, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))}
	data := []backup.Entry{{Type: "directory", Path: "data", Mode: 0700}, entry}
	record := backup.Record{
		AttemptID: uuid.NewString(), BatchID: uuid.NewString(), PlanID: uuid.NewString(),
		ServerID: uuid.NewString(), WorkloadID: uuid.NewString(), TemplateID: templateID,
		TemplateName: "one", Version: version, DeployedRevision: 1,
	}
	saved, err := l.Save(ctx, record, data, func(_ string, _ int, w io.Writer) error {
		_, e := io.WriteString(w, payload)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := l.Archive(ctx, record.PlanID, record.BatchID, backup.Rule{ID: uuid.NewString(), MemberIDs: []string{"old"}, Compression: "gzip"}, map[string]string{"old": saved.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, a.ID, "other")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{saved.Objects[0].Path, a.Path} {
		dir := filepath.Join(cfg.WorkloadBackupDir, path)
		if err = os.Rename(dir, dir+"-offline"); err != nil {
			t.Fatal(err)
		}
	}
	await := func(id, status string) backup.Operation {
		t.Helper()
		for until := time.Now().Add(12 * time.Second); time.Now().Before(until); {
			result, e := l.Operation(ctx, id)
			if e != nil {
				t.Fatal(e)
			}
			if result.Status == status {
				return result
			}
			if result.Status != "queued" && result.Status != "running" {
				t.Fatal(result)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for operation")
		return backup.Operation{}
	}
	op, err := l.Verify(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	await(op, "failed")
	reader, err := l.Open(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reader.Object.ID != replica.ID || reader.Record.Status != "available" {
		t.Fatal("did not select surviving replica")
	}
	if err = reader.Close(); err != nil {
		t.Fatal(err)
	}

	opts := b.call("GET", "workload-backups/"+saved.ID+"/restore-options", "", 200)
	if opts["snapshot_available"] != true || len(opts["candidates"].([]any)) == 0 {
		t.Fatalf("unexpected restore-options: %v", opts)
	}
	// Approve version and confirm candidate reports supports_script_restore=true.
	b.enableAndApproveTemplate(t, templateID, version, "root", false, nil)
	opts = b.call("GET", "workload-backups/"+saved.ID+"/restore-options", "", 200)
	found := false
	for _, c := range opts["candidates"].([]any) {
		m := c.(map[string]any)
		if int64(m["target_version"].(float64)) == version && m["supports_script_restore"] == true && m["supports_extract_restore"] == true {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected approved candidate with script+extract restore: %v", opts)
	}
}
