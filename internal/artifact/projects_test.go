package artifact

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/store"
)

func requireProjectOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func projectFixture(t *testing.T, root string) *Projects {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "m6.db"))
	requireProjectOK(t, err)
	t.Cleanup(func() { db.Close() })
	p := NewProjects(db, root, 1024)
	t.Cleanup(p.Close)
	requireProjectOK(t, p.Start(t.Context()))
	return p
}

func exampleProject(t *testing.T) *Projects {
	t.Helper()
	p := projectFixture(t, filepath.Join(t.TempDir(), "templates"))
	requireProjectOK(t, os.Mkdir(p.dir("demo"), 0700))
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "app"), []byte("original"), 0644))
	requireProjectOK(t, p.register(t.Context(), "demo", uuid.NewString(), func(*sql.Tx, string) error { return nil }))
	return p
}

func TestDeploymentChainLocatesDamagedIntermediateVersion(t *testing.T) {
	for _, fault := range []string{"history_missing", "snapshot_damaged", "wrong_predecessor", "wrong_template"} {
		t.Run(fault, func(t *testing.T) {
			reason := fault
			p, vs := cleanupFixture(t)
			rel := historyDir + "/" + strconv.FormatInt(vs[2].Number, 10)
			dir := filepath.Join(p.dir("demo"), rel)
			switch reason {
			case "history_missing":
				requireProjectOK(t, os.Rename(dir, filepath.Join(t.TempDir(), "missing")))
			case "snapshot_damaged":
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, "app"), []byte("wrong"), 0644))
			case "wrong_predecessor", "wrong_template":
				reason = "history_conflict"
				v := vs[2].manifest
				if fault == "wrong_template" {
					v.Name = "other"
				} else {
					v.Previous = &vs[0].Number
				}
				b, err := json.Marshal(v)
				requireProjectOK(t, err)
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, manifestFile), b, 0644))
			}
			_, err := p.Chain(t.Context(), "demo", vs[0].Number, 0)
			var app *apperr.AppError
			if !errors.As(err, &app) {
				t.Fatalf("expected a conflict, got %v", err)
			}
			details, ok := app.Details.(map[string]string)
			if !ok || details["reason"] != reason || details["path"] != rel {
				t.Fatalf("expected %s for %s, got %v", reason, rel, app.Details)
			}
		})
	}
}

func TestDamagedTemplateDoesNotReplaceKnownSnapshot(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	state, err := p.inspect(ctx, "demo")
	requireProjectOK(t, err)
	n := state.History.latest().Number
	path := filepath.Join(p.dir("demo"), historyDir, strconv.FormatInt(n, 10), manifestFile)
	requireProjectOK(t, os.WriteFile(path, []byte("{}"), 0644))
	versions, err := p.Versions(ctx, "demo", 0)
	requireProjectOK(t, err)
	if list := versions.([]VersionInfo); len(list) != 1 || list[0].State != "damaged" || list[0].Number != n {
		t.Fatal(versions)
	}
	if _, err = p.Versions(ctx, "demo", n); reasonOf(err) != "history_conflict" {
		t.Fatal(err)
	}
	preview, err := p.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	if preview.Token != "" || len(preview.Blockers) == 0 {
		t.Fatal(preview)
	}
}

func TestInvalidUploadPaths(t *testing.T) {
	i := 0
	for _, path := range []string{"/app", "../../app", "sub/./app", "sub//app", "sub/", "sub\\app", "C:/app", "no-parent/app", "sub/.history/app", "version.json/child", "dir/.pruned", "."} {
		_, err := (uploadManifest{Entries: []uploadEntry{{Path: path, Type: "file", Index: &i}}}).validate()
		if err == nil {
			t.Errorf("accepted path %q", path)
		}
	}
}

func TestTemplateReferenceBlocksEvenDraftOrUninstalled(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	preview, err := p.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	if preview.Token == "" {
		t.Fatal(preview)
	}
	_, err = p.db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s','s','localhost','u','password','test','','');
 INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at) VALUES('w','s',(SELECT template_id FROM project_templates WHERE template_name='demo'),'api','api','binary','{}','stopped','','')`)
	requireProjectOK(t, err)
	for _, state := range []string{"unknown", "stopped", "uninstalled"} {
		_, err = p.db.Exec("UPDATE workloads SET observed_state=?", state)
		requireProjectOK(t, err)
		check, err := p.PreviewDelete(ctx, "demo")
		requireProjectOK(t, err)
		if check.Token != "" || len(check.Workloads) != 1 || check.Workloads[0].State != state {
			t.Fatal(check)
		}
		if err = p.DeleteTemplate(ctx, "demo", "demo", preview.Token); err == nil {
			t.Fatal("deleted referenced template")
		}
		if _, err = p.db.Exec("DELETE FROM project_templates WHERE template_name='demo'"); err == nil {
			t.Fatal("direct delete bypassed reference protection", state)
		}
		if data, err := os.ReadFile(filepath.Join(p.dir("demo"), "app")); err != nil || string(data) != "original" {
			t.Fatal("referenced files changed", state, err)
		}
	}
}

func TestReopenTemplateHistoryWithoutDeploymentEvidence(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	before, _, err := p.project(ctx, "demo")
	requireProjectOK(t, err)
	_, err = p.SetAuto(ctx, "demo", true)
	requireProjectOK(t, err)
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "app"), []byte("changed"), 0644))
	p.checkUpdates(ctx)
	after, _, err := p.project(ctx, "demo")
	requireProjectOK(t, err)
	if !after.Updates || *before.Latest != *after.Latest {
		t.Fatal(after)
	}
	p.Close()
	q := projectFixture(t, p.root)
	current, _, err := q.project(ctx, "demo")
	requireProjectOK(t, err)
	if current.Verified || *current.Latest != *before.Latest {
		t.Fatal(current)
	}
	requireProjectOK(t, q.register(ctx, "demo", uuid.NewString(), func(*sql.Tx, string) error { return nil }))
	for i := 0; i < 2; i++ {
		check, err := q.PreviewDelete(ctx, "demo")
		requireProjectOK(t, err)
		if check.Token != "" || len(check.Blockers) == 0 || check.Blockers[0].Reason != "relations_unverified" {
			t.Fatal(check)
		}
		if i == 0 {
			requireProjectOK(t, os.Rename(q.dir("demo"), q.dir("away")))
		}
	}
}

func TestMissingKnownHistoryWithoutIndexIsNotANewProject(t *testing.T) {
	p := exampleProject(t)
	_, err := p.db.Exec("DELETE FROM template_versions")
	requireProjectOK(t, err)
	requireProjectOK(t, os.Rename(filepath.Join(p.dir("demo"), historyDir), filepath.Join(p.private, "detached")))
	preview, err := p.PreviewUpload(t.Context(), "demo")
	requireProjectOK(t, err)
	if preview.Token != "" || len(preview.Blockers) == 0 {
		t.Fatal("allowed replacement of missing history")
	}
}

func TestTemplateUploadRecovery(t *testing.T) {
	for _, phase := range []string{"replacing", "restoring", "committed", "locked", "unknown-backup", "corrupt", "external"} {
		t.Run(phase, func(t *testing.T) {
			p := exampleProject(t)
			ctx := t.Context()
			orig, err := p.inspect(ctx, "demo")
			requireProjectOK(t, err)
			id := uuid.NewString()
			dir := filepath.Join(p.private, "upload-"+id)
			stage := filepath.Join(dir, "new")
			requireProjectOK(t, os.MkdirAll(stage, 0700))
			requireProjectOK(t, os.WriteFile(filepath.Join(stage, "app"), []byte("replacement"), 0644))
			newer, err := p.readTree(ctx, stage, working, "")
			requireProjectOK(t, err)
			op := uploadRecord{ID: id, Name: "demo", dir: dir, Old: orig.Work, New: newer, History: fingerprint(orig.History)}
			requireProjectOK(t, p.replace(ctx, &op))
			want := "replacement"
			switch phase {
			case "replacing", "restoring":
				op.Moves[len(op.Moves)-1].State = "moving"
				requireProjectOK(t, op.save(phase))
				want = "original"
			case "locked":
				requireProjectOK(t, op.save("replacing"))
				requireProjectOK(t, createMarker(filepath.Join(p.dir("demo"), lockFile)))
			case "external":
				requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "other"), []byte("external"), 0644))
			case "corrupt":
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, "record.json"), []byte("{"), 0600))
			case "unknown-backup":
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, "old", "unrelated"), []byte("preserve me"), 0600))
			}
			requireProjectOK(t, p.restoreUploads())
			requireProjectOK(t, p.restoreUploads())
			data, err := os.ReadFile(filepath.Join(p.dir("demo"), "app"))
			requireProjectOK(t, err)
			if string(data) != want {
				t.Fatalf("got %q, want %q", data, want)
			}
			_, err = os.Stat(filepath.Join(dir, "record.json"))
			if phase == "locked" || phase == "unknown-backup" || phase == "corrupt" || phase == "external" {
				if err != nil || p.blocked["demo"] == "" {
					t.Fatal("recovery lost unexplained changes or lock")
				}
				if _, err = p.PreviewUpload(ctx, "other"); err != nil {
					t.Fatal(err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("journal retained after successful recovery")
			}
		})
	}
}

func TestInterruptedSnapshotIsNotPublished(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	initial, err := p.inspect(ctx, "demo")
	requireProjectOK(t, err)
	op := Scan{ID: uuid.NewString(), Kind: "scan_all", Status: "running", Total: new(3), Processed: 1, Counts: map[string]int{"unchanged": 1},
		Items: []scanItem{{Name: "first", Result: "unchanged"}, {Name: "demo", Result: "running"}, {Name: "last", Result: "not_started"}}}
	requireProjectOK(t, op.save(ctx, p.db))
	stage, err := p.prepareSnapshot("demo", op.ID, initial.Work.Entries)
	requireProjectOK(t, err)
	requireProjectOK(t, os.WriteFile(filepath.Join(stage.path(p), "app"), []byte("partial"), 0600))
	unknown := filepath.Join(p.private, "snapshot-"+uuid.NewString())
	requireProjectOK(t, os.Mkdir(unknown, 0700))
	p.Close()
	q := NewProjects(p.db, p.root, 1024)
	t.Cleanup(q.Close)
	requireProjectOK(t, q.Start(ctx))
	if _, err = os.Lstat(stage.path(p)); !os.IsNotExist(err) {
		t.Fatal("staged data retained")
	}
	if _, err = os.Stat(unknown); err != nil {
		t.Fatal("unknown data removed")
	}
	current, err := q.inspect(ctx, "demo")
	requireProjectOK(t, err)
	if fingerprint(current) != fingerprint(initial) {
		t.Fatal("published partial snapshot")
	}
	result, err := q.Operation(ctx, op.ID)
	requireProjectOK(t, err)
	if result.Status != "interrupted" || result.Processed != 1 || result.Items[0].Result != "unchanged" || result.Items[1].Result != "interrupted" || result.Items[2].Result != "not_started" {
		t.Fatal(result)
	}
}

func TestConcurrentTemplateOperations(t *testing.T) {
	p := exampleProject(t)
	release, err := p.acquire("demo")
	requireProjectOK(t, err)
	defer release()
	if _, err = p.SetAuto(t.Context(), "demo", true); reasonOf(err) != "template_busy" {
		t.Fatal(err)
	}
	if _, err = p.Scan(t.Context(), "demo"); reasonOf(err) != "template_busy" {
		t.Fatal(err)
	}
	if _, err = p.PreviewDelete(t.Context(), "demo"); reasonOf(err) != "template_busy" {
		t.Fatal(err)
	}
	if _, err = p.PreviewUpload(t.Context(), "other"); err != nil {
		t.Fatal(err)
	}
}
