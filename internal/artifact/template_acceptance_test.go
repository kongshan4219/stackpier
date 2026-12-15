package artifact

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"mime/multipart"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

func runTemplateScan(t *testing.T, p *Projects, name string) Scan {
	t.Helper()
	id, err := p.Scan(t.Context(), name)
	requireProjectOK(t, err)
	for range 500 {
		op, err := p.Operation(t.Context(), id)
		requireProjectOK(t, err)
		if op.Status != "pending" && op.Status != "running" {
			if op.Status != "completed" || op.Total == nil || op.Processed != *op.Total {
				t.Fatal(op)
			}
			return op
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scan timed out")
	return Scan{}
}

func TestTemplateScanIsolation(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	other := p.dir("other")
	requireProjectOK(t, os.Mkdir(other, 0755))
	requireProjectOK(t, os.WriteFile(filepath.Join(other, "app"), []byte("other"), 0644))
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "app"), []byte("modified"), 0644))
	orig, _, err := p.project(ctx, "demo")
	requireProjectOK(t, err)
	if orig.Auto || orig.Updates || orig.Latest == nil {
		t.Fatal(orig)
	}
	item, err := p.SetAuto(ctx, "demo", true)
	requireProjectOK(t, err)
	marker := filepath.Join(p.dir("demo"), scanFile)
	if _, err = os.Stat(marker); err != nil || !item.Auto {
		t.Fatal(item, err)
	}
	p.checkUpdates(ctx)
	item, _, err = p.project(ctx, "demo")
	requireProjectOK(t, err)
	if !item.Updates || *item.Latest != *orig.Latest {
		t.Fatal(item)
	}
	if op := runTemplateScan(t, p, "other"); op.Counts["registered"] != 1 {
		t.Fatal(op)
	}
	item, _, err = p.project(ctx, "demo")
	requireProjectOK(t, err)
	if !item.Updates || *item.Latest != *orig.Latest {
		t.Fatal(item)
	}
	requireProjectOK(t, os.Remove(marker))
	item, _, err = p.project(ctx, "demo")
	requireProjectOK(t, err)
	if item.Auto {
		t.Fatal("removed marker ignored")
	}
	if op := runTemplateScan(t, p, ""); op.Counts["registered"] != 1 || op.Counts["unchanged"] != 1 {
		t.Fatal(op)
	}
	requireProjectOK(t, createMarker(marker))
	lock := filepath.Join(p.dir("demo"), lockFile)
	requireProjectOK(t, createMarker(lock))
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "app"), []byte("locked"), 0644))
	p.checkUpdates(ctx)
	item, _, err = p.project(ctx, "demo")
	requireProjectOK(t, err)
	if !item.Auto || !item.Locked || item.Updates {
		t.Fatal(item)
	}
	for _, scope := range []string{"demo", ""} {
		op := runTemplateScan(t, p, scope)
		if op.Items[0].Name != "demo" || op.Items[0].Result != "skipped" || op.Items[0].Reason != "locked" {
			t.Fatal(op)
		}
	}
	preview, err := p.PreviewUpload(ctx, "demo")
	requireProjectOK(t, err)
	if preview.Token != "" || len(preview.Blockers) == 0 || preview.Blockers[0].Reason != "locked" {
		t.Fatal(preview)
	}
	check, err := p.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	if check.Token != "" || len(check.Blockers) == 0 || check.Blockers[0].Reason != "locked" {
		t.Fatal(check)
	}
	if _, err = p.Chain(ctx, "demo", 0, 0); err != nil {
		t.Fatal(err)
	}
	requireProjectOK(t, os.Remove(lock))
	if op := runTemplateScan(t, p, "demo"); op.Counts["registered"] != 1 {
		t.Fatal(op)
	}
	_, err = p.SetAuto(ctx, "demo", false)
	requireProjectOK(t, err)
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestTemplateDiskReservedPositions(t *testing.T) {
	for _, name := range []string{scanFile, lockFile, historyDir, manifestFile, prunedFile} {
		for _, prefix := range []string{"", "config/"} {
			t.Run(prefix+name, func(t *testing.T) {
				p := exampleProject(t)
				ctx := t.Context()
				dir := p.dir("demo")
				path := filepath.Join(dir, prefix+name)
				requireProjectOK(t, os.MkdirAll(filepath.Dir(path), 0755))
				if name == historyDir {
					if prefix == "" { // Use a fresh template for the reserved root file.
						dir = p.dir("fresh")
						requireProjectOK(t, os.Mkdir(dir, 0755))
						requireProjectOK(t, os.WriteFile(filepath.Join(dir, "app"), []byte("app"), 0644))
						path = filepath.Join(dir, name)
						requireProjectOK(t, createMarker(path))
					} else {
						requireProjectOK(t, os.Mkdir(path, 0755))
					}
				} else if prefix == "" && (name == lockFile || name == scanFile) {
					requireProjectOK(t, os.Mkdir(path, 0755))
				} else {
					requireProjectOK(t, createMarker(path))
				}
				op := runTemplateScan(t, p, filepath.Base(dir))
				if op.Counts["registered"] != 0 || op.Items[0].Reason == "" {
					t.Fatal(op)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatal(err)
				}
				var count int
				requireProjectOK(t, p.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM template_versions").Scan(&count))
				if count != 1 {
					t.Fatal(count)
				}
			})
		}
	}
}

func TestTemplateCommittedScanRestart(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	done := runTemplateScan(t, p, "demo")
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "app"), []byte("next"), 0644))
	requireProjectOK(t, os.Mkdir(p.dir("later"), 0700))
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("later"), "app"), []byte("not begun"), 0644))
	op := Scan{ID: uuid.NewString(), Kind: "scan_all", Status: "running", Total: new(2), Counts: map[string]int{}, Items: []scanItem{{Name: "demo", Result: "running"}, {Name: "later", Result: "not_started"}}}
	requireProjectOK(t, op.save(ctx, p.db))
	requireProjectOK(t, p.register(ctx, "demo", op.ID, func(tx *sql.Tx, result string) error {
		op.Processed = 1
		op.Counts[result]++
		op.Items[0].Result = result
		return op.save(ctx, tx)
	}))
	for range 2 {
		p = restartProjects(t, p)
		got, err := p.Operation(ctx, op.ID)
		requireProjectOK(t, err)
		if got.Status != "interrupted" || got.Processed != 1 || got.Counts["registered"] != 1 || got.Items[0].Result != "registered" || got.Items[1].Result != "not_started" {
			t.Fatal(got)
		}
		previous, err := p.Operation(ctx, done.ID)
		requireProjectOK(t, err)
		if fingerprint(previous) != fingerprint(done) {
			t.Fatal(previous)
		}
		h, err := p.history(ctx, "demo")
		requireProjectOK(t, err)
		if len(h.Versions) != 2 {
			t.Fatal(h.Versions)
		}
		if later, _, e := p.project(ctx, "later"); e != nil || later.Latest != nil {
			t.Fatal(err)
		}
	}
	if next := runTemplateScan(t, p, ""); next.ID == op.ID || next.Counts["registered"] != 1 || next.Counts["unchanged"] != 1 {
		t.Fatal(next)
	}
}

func TestTemplateVerifiedStageRestart(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			ctx := t.Context()
			p := projectFixture(t, filepath.Join(t.TempDir(), "templates"))
			dir := p.dir("demo")
			requireProjectOK(t, os.Mkdir(dir, 0755))
			requireProjectOK(t, p.recoverIndex(ctx, "demo"))
			dir = p.dir("demo")
			app := filepath.Join(dir, "app")
			requireProjectOK(t, os.WriteFile(app, []byte("v1"), 0644))
			if !first {
				runTemplateScan(t, p, "demo")
			}
			requireProjectOK(t, os.WriteFile(app, []byte("v2"), 0644))
			before, err := p.inspect(ctx, "demo")
			requireProjectOK(t, err)
			op := Scan{ID: uuid.NewString(), Kind: "scan", Status: "running", Total: new(1), Items: []scanItem{{Name: "demo", Result: "running"}}}
			requireProjectOK(t, op.save(ctx, p.db))
			stage, err := p.prepareSnapshot("demo", op.ID, before.Work.Entries)
			requireProjectOK(t, err)
			copied, err := p.readTree(ctx, dir, working, stage.path(p))
			requireProjectOK(t, err)
			v := Version{Name: "demo", Number: time.Now().UnixMilli(), Entries: copied.Entries}
			if last := before.History.latest(); last != nil {
				v.Previous = &last.Number
				v.Number = max(v.Number, last.Number+1)
			}
			requireProjectOK(t, atomicJSON(filepath.Join(stage.path(p), manifestFile), v))
			checked, err := p.readTree(ctx, stage.path(p), snapshot, "")
			requireProjectOK(t, err)
			if !slices.Equal(checked.Entries, v.Entries) {
				t.Fatal(checked)
			}
			q := restartProjects(t, p)
			after, err := q.inspect(ctx, "demo")
			requireProjectOK(t, err)
			if fingerprint(before) != fingerprint(after) {
				t.Fatal("stage published")
			}
			if _, err = os.Stat(stage.path(q)); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			chain, err := q.Chain(ctx, "demo", 0, 0)
			if first && err == nil || !first && (err != nil || len(chain) != 1 || chain[0].Number != *v.Previous) {
				t.Fatal(chain, err)
			}
		})
	}
}

func TestTemplateCleanupDamage(t *testing.T) {
	for _, mode := range []string{"planned", "manifest", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			p, vs := cleanupFixture(t)
			state := "incomplete"
			if mode == "planned" {
				state = "planned"
			}
			_, err := p.db.Exec("UPDATE template_versions SET state=? WHERE version=?", state, vs[2].Number)
			requireProjectOK(t, err)
			dir := filepath.Join(p.dir("demo"), historyDir, strconv.FormatInt(vs[2].Number, 10))
			requireProjectOK(t, os.Remove(filepath.Join(dir, "app")))
			if mode == "manifest" {
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, manifestFile), []byte("{}"), 0644))
			}
			if mode == "foreign" {
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, "unrelated"), []byte("keep"), 0644))
			}
			original := fileContents(t, dir)
			op := waitCleanup(t, p)
			if op.Status != "failed" || op.Processed != 0 || op.Reason == "" || !maps.Equal(original, fileContents(t, dir)) {
				t.Fatal(op)
			}
		})
	}
}

func fileContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	result := map[string]string{}
	requireProjectOK(t, filepath.WalkDir(dir, func(name string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			b, e := os.ReadFile(name)
			if e != nil {
				return e
			}
			result[name] = string(b)
		}
		return nil
	}))
	return result
}

func TestTemplatePOSIXScan(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("non-root POSIX filesystem required")
	}
	p := exampleProject(t)
	d := p.dir("demo")
	requireProjectOK(t, os.MkdirAll(filepath.Join(d, "config", "empty"), 0755))
	for path, mode := range map[string]os.FileMode{"config": 0751, "config/empty": 0710, ".env": 0640, ".dockerignore": 0600, "app": 0750} {
		name := filepath.Join(d, path)
		if path == ".env" || path == ".dockerignore" {
			requireProjectOK(t, os.WriteFile(name, []byte(path), 0600))
		}
		requireProjectOK(t, os.Chmod(name, mode))
	}
	op := runTemplateScan(t, p, "demo")
	if op.Counts["registered"] != 1 {
		t.Fatal(op)
	}
	chain, err := p.Chain(t.Context(), "demo", 0, 0)
	requireProjectOK(t, err)
	v := chain[0]
	for _, e := range v.Entries {
		source, err := os.Stat(filepath.Join(d, e.Path))
		requireProjectOK(t, err)
		snapshot, err := os.Stat(filepath.Join(d, historyDir, strconv.FormatInt(v.Number, 10), e.Path))
		requireProjectOK(t, err)
		if e.Mode != uint32(source.Mode().Perm()) || source.Mode() != snapshot.Mode() {
			t.Fatal(e, source.Mode(), snapshot.Mode())
		}
	}
	requireProjectOK(t, os.Chmod(filepath.Join(d, "app"), 0644))
	if op = runTemplateScan(t, p, "demo"); op.Counts["unchanged"] != 1 {
		t.Fatal(op)
	}
	for _, n := range []string{"a-read", "b-lock", "c-copy", "z-new"} {
		dir := p.dir(n)
		requireProjectOK(t, os.Mkdir(dir, 0700))
		requireProjectOK(t, os.WriteFile(filepath.Join(dir, "app"), []byte(n), 0600))
	}
	requireProjectOK(t, os.Chmod(filepath.Join(p.dir("a-read"), "app"), 0))
	requireProjectOK(t, createMarker(filepath.Join(p.dir("b-lock"), lockFile)))
	release, err := p.Reserve("c-copy")
	requireProjectOK(t, err)
	defer release()
	op = runTemplateScan(t, p, "")
	if !maps.Equal(op.Counts, map[string]int{"failed": 1, "skipped": 2, "unchanged": 1, "registered": 1}) || op.Processed != 5 || op.Items[0].Reason == "" || op.Items[1].Reason != "locked" || op.Items[2].Reason != "template_busy" || op.Items[4].Result != "registered" {
		t.Fatal(op)
	}
}

func TestTemplateRestrictedIndexAndIndependentRepair(t *testing.T) {
	p, vs := cleanupFixture(t)
	ctx := t.Context()
	addRelation(t, p, "A", vs[1].Number)
	p.Close()
	// New database on the same template root cannot infer deployment relations.
	q := projectFixture(t, p.root)
	checkRelations(t, q, false)
	dir := q.dir("normal")
	requireProjectOK(t, os.Mkdir(dir, 0700))
	for _, body := range []string{"one", "two"} {
		requireProjectOK(t, os.WriteFile(filepath.Join(q.dir("normal"), "app"), []byte(body), 0600))
		if op := runTemplateScan(t, q, "normal"); op.Counts["registered"] != 1 {
			t.Fatal(op)
		}
	}
	h, err := q.history(ctx, "normal")
	requireProjectOK(t, err)
	_, err = q.db.Exec("UPDATE project_templates SET latest_version=? WHERE template_name='normal'", h.Versions[0].Number)
	requireProjectOK(t, err)
	_, err = q.db.Exec("DELETE FROM template_versions WHERE template_id=(SELECT template_id FROM project_templates WHERE template_name='normal') AND version=?", h.Versions[1].Number)
	requireProjectOK(t, err)
	q = restartProjects(t, q)
	item, _, err := q.project(ctx, "normal")
	requireProjectOK(t, err)
	if !item.Verified || *item.Latest != h.Versions[1].Number {
		t.Fatal(item)
	}
	d, err := q.PreviewDelete(ctx, "normal")
	requireProjectOK(t, err)
	if d.Token == "" || *d.Count != 2 {
		t.Fatal(d)
	}
	checkRelations(t, q, false)
	q.SetHistoryCheck(func(context.Context, string) (int64, string) { return vs[3].Number, "" })
	if op := waitCleanup(t, q); op.Status != "deferred" || op.Before != nil || op.Reason != "relations_unverified" {
		t.Fatal(op)
	}
	requireProjectOK(t, os.Rename(q.dir("demo"), filepath.Join(t.TempDir(), "moved")))
	check, err := q.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	if !check.Missing || check.Token != "" || len(check.Blockers) == 0 || check.Blockers[0].Reason != "relations_unverified" {
		t.Fatal(check)
	}
}

func TestTemplateUnverifiableRollback(t *testing.T) {
	for _, problem := range []string{"missing_backup", "swapped_root", "external_file", "changed_backup", "lock", "corrupt_record"} {
		t.Run(problem, func(t *testing.T) {
			ctx := t.Context()
			p := exampleProject(t)
			_, err := p.SetAuto(ctx, "demo", true)
			requireProjectOK(t, err)
			old, err := p.inspect(ctx, "demo")
			requireProjectOK(t, err)
			id := uuid.NewString()
			dir := filepath.Join(p.private, "upload-"+id)
			stage := filepath.Join(dir, "new")
			requireProjectOK(t, os.MkdirAll(stage, 0700))
			for _, name := range []string{"app", "second"} {
				requireProjectOK(t, os.WriteFile(filepath.Join(stage, name), []byte("replacement"), 0644))
			}
			next, err := p.readTree(ctx, stage, working, "")
			requireProjectOK(t, err)
			op := uploadRecord{ID: id, Name: "demo", dir: dir, Old: old.Work, New: next, History: fingerprint(old.History)}
			requireProjectOK(t, p.replace(ctx, &op))
			requireProjectOK(t, op.save("replacing"))
			root := p.dir("demo")
			backup := filepath.Join(dir, "old", "app")
			switch problem {
			case "missing_backup":
				requireProjectOK(t, os.Remove(backup))
			case "changed_backup":
				requireProjectOK(t, os.WriteFile(backup, []byte("other"), 0644))
			case "external_file":
				requireProjectOK(t, os.WriteFile(filepath.Join(root, "outside"), []byte("addition"), 0644))
			case "swapped_root":
				requireProjectOK(t, os.Rename(root, filepath.Join(t.TempDir(), "original")))
				requireProjectOK(t, os.Mkdir(root, 0700))
				requireProjectOK(t, os.WriteFile(filepath.Join(root, "app"), []byte("other"), 0644))
			case "lock":
				requireProjectOK(t, createMarker(filepath.Join(root, lockFile)))
			case "corrupt_record":
				requireProjectOK(t, os.WriteFile(filepath.Join(dir, "record.json"), []byte("{"), 0600))
			}
			original, journal := fileContents(t, root), fileContents(t, dir)
			for i := range 2 {
				p = restartProjects(t, p)
				p.checkUpdates(ctx)
				if _, err = p.Scan(ctx, "demo"); reasonOf(err) != "recovery_required" {
					t.Fatal(err)
				}
				if _, err = p.PreviewUpload(ctx, "demo"); reasonOf(err) != "recovery_required" {
					t.Fatal(err)
				}
				other := p.dir(fmt.Sprintf("other%d", i))
				requireProjectOK(t, os.Mkdir(other, 0755))
				requireProjectOK(t, os.WriteFile(filepath.Join(other, "app"), []byte("other"), 0644))
				all := runTemplateScan(t, p, "")
				if all.Items[0].Reason != "recovery_required" || all.Counts["skipped"] != 1 || all.Counts["registered"] != 1 {
					t.Fatal(all)
				}
				if !maps.Equal(original, fileContents(t, root)) || !maps.Equal(journal, fileContents(t, dir)) {
					t.Fatal("recovery moved files or rewrote an unverifiable journal")
				}
			}
		})
	}
}

func TestTemplatePrivateStorageUnavailable(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	root := p.dir("demo")
	before := fileContents(t, root)
	preview, err := p.PreviewUpload(ctx, "demo")
	requireProjectOK(t, err)
	var wire bytes.Buffer
	w := multipart.NewWriter(&wire)
	meta, err := json.Marshal(uploadManifest{Name: "demo", Token: preview.Token, Entries: []uploadEntry{{Path: "app", Type: "file", Index: new(0)}}})
	requireProjectOK(t, err)
	requireProjectOK(t, w.WriteField("manifest", string(meta)))
	f, err := w.CreateFormFile("file_0", "app")
	requireProjectOK(t, err)
	_, err = f.Write([]byte("new"))
	requireProjectOK(t, err)
	requireProjectOK(t, w.Close())
	p.private = filepath.Join(t.TempDir(), "unrelated")
	requireProjectOK(t, os.WriteFile(p.private, []byte("keep"), 0600))
	if _, err = p.Upload(ctx, multipart.NewReader(&wire, w.Boundary())); err == nil {
		t.Fatal("uploaded without staging")
	}
	b, err := os.ReadFile(p.private)
	requireProjectOK(t, err)
	if string(b) != "keep" || !maps.Equal(before, fileContents(t, root)) {
		t.Fatal("template or unrelated file changed")
	}
}

func TestTemplateReferenceAndPreview(t *testing.T) {
	p, vs := cleanupFixture(t)
	ctx := t.Context()
	dir := p.dir("demo")
	requireProjectOK(t, os.WriteFile(filepath.Join(dir, "app"), []byte("edited"), 0644))
	addRelation(t, p, "A", vs[1].Number)
	addRelation(t, p, "B", vs[3].Number)
	for _, state := range []string{"running", "stopped", "uninstalled", "unknown"} {
		_, err := p.db.Exec("UPDATE workloads SET observed_state=? WHERE id='A'", state)
		requireProjectOK(t, err)
		if _, err = p.db.Exec("DELETE FROM project_templates WHERE template_name='demo'"); err == nil {
			t.Fatal(state)
		}
		d, err := p.PreviewDelete(ctx, "demo")
		requireProjectOK(t, err)
		if d.Token != "" || len(d.Workloads) != 2 || d.Workloads[0].State != state || d.Workloads[1].Server != "B" || d.Blockers[0].Reason != "template_in_use" {
			t.Fatal(d)
		}
	}
	requireProjectOK(t, createMarker(filepath.Join(dir, lockFile)))
	_, err := p.db.Exec("INSERT INTO tasks(id,server_id,workload_id,template_id,action,status,created_at) VALUES('t','A','A',(SELECT template_id FROM project_templates WHERE template_name='demo'),'deploy','running','')")
	requireProjectOK(t, err)
	d, err := p.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	var size int64
	for _, data := range fileContents(t, dir) {
		size += int64(len(data))
	}
	if d.Name != "demo" || d.Path != dir || *d.Count != 4 || *d.Size != size || !*d.Changed || d.Token != "" || len(d.Workloads) != 2 {
		t.Fatal(d)
	}
	for _, reason := range []string{"locked", "template_in_use", "task_active"} {
		if !slices.ContainsFunc(d.Blockers, func(b Blocker) bool { return b.Reason == reason && b.Message != "" }) {
			t.Fatal(d.Blockers)
		}
	}
}
