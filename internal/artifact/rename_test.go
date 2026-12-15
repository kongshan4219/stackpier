package artifact

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTemplateRenameHistory(t *testing.T) {
	ctx := t.Context()
	p := exampleProject(t)
	before, err := p.SetAuto(ctx, "demo", true)
	requireProjectOK(t, err)
	old := fileContents(t, p.dir("demo"))
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "draft"), []byte("pending"), 0600))
	item, err := p.Rename(ctx, "demo", "新版", before.ID)
	requireProjectOK(t, err)
	if !item.Auto || item.ID != before.ID || item.Name != "新版" || *item.Latest != *before.Latest {
		t.Fatal(item)
	}
	files := fileContents(t, p.dir("新版"))
	for path, value := range old {
		rel, e := filepath.Rel(p.dir(before.ID), path)
		if rel == filepath.Join(historyDir, bindingFile) {
			continue
		}
		requireProjectOK(t, e)
		if v, ok := files[filepath.Join(p.dir("新版"), rel)]; !ok || v != value {
			t.Fatal("changed", path)
		}
	}
	if op := runTemplateScan(t, p, "新版"); op.Counts["registered"] != 1 {
		t.Fatal(op)
	}
	_, err = p.Rename(ctx, "新版", "final", item.ID)
	requireProjectOK(t, err)
	q := restartProjects(t, p)
	check := func(q *Projects) {
		chain, e := q.Chain(ctx, "final", *before.Latest, 0)
		requireProjectOK(t, e)
		if len(chain) != 2 || chain[0].Name != "demo" || chain[1].Name != "新版" || chain[1].TemplateID != item.ID {
			t.Fatal(chain)
		}
		list, e := q.List(ctx)
		requireProjectOK(t, e)
		if len(list) != 1 || list[0].ID != item.ID {
			t.Fatal(list)
		}
	}
	check(q)
	requireProjectOK(t, q.Shutdown())
	check(projectFixture(t, p.root))
}

func TestTemplateRenameRefusals(t *testing.T) {
	ctx := t.Context()
	p := exampleProject(t)
	item, _, err := p.project(ctx, "demo")
	requireProjectOK(t, err)
	refuse := func(reason string) {
		t.Helper()
		_, err := p.Rename(ctx, "demo", "other", item.ID)
		if reasonOf(err) != reason {
			t.Fatalf("want %s, got %v", reason, err)
		}
	}
	release, err := p.acquire("other")
	requireProjectOK(t, err)
	refuse("template_busy")
	release()
	lock := filepath.Join(p.dir("demo"), lockFile)
	requireProjectOK(t, createMarker(lock))
	refuse("locked")
	requireProjectOK(t, os.Remove(lock))
	requireProjectOK(t, os.Mkdir(p.dir("other"), 0700))
	refuse("name_taken")
	requireProjectOK(t, os.Remove(p.dir("other")))
	_, err = p.db.Exec("CREATE TRIGGER reject_rename BEFORE UPDATE OF template_name ON project_templates BEGIN SELECT RAISE(ABORT,'fail'); END")
	requireProjectOK(t, err)
	if _, err := p.Rename(ctx, "demo", "other", item.ID); err == nil {
		t.Fatal("missing rollback")
	}
	if _, err := os.Stat(p.dir("other")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_, err = p.Chain(ctx, "demo", 0, 0)
	requireProjectOK(t, err)
}

func TestRenameUnindexedTemplate(t *testing.T) {
	p := projectFixture(t, filepath.Join(t.TempDir(), "templates"))
	requireProjectOK(t, os.Mkdir(p.dir("empty"), 0700))
	item, err := p.Rename(t.Context(), "empty", "another", "")
	requireProjectOK(t, err)
	if item.ID == "" || item.Latest != nil || item.Name != "another" {
		t.Fatal(item)
	}
}

func TestTemplatePreviewsBindIdentity(t *testing.T) {
	ctx := t.Context()
	p := projectFixture(t, filepath.Join(t.TempDir(), "templates"))
	requireProjectOK(t, os.Mkdir(p.dir("draft"), 0700))
	requireProjectOK(t, p.recoverIndex(ctx, "draft"))
	before, err := p.PreviewUpload(ctx, "draft")
	requireProjectOK(t, err)
	remove, err := p.PreviewDelete(ctx, "draft")
	requireProjectOK(t, err)
	// Model reuse of the same name with identical content.
	requireProjectOK(t, os.Rename(p.dir("draft"), filepath.Join(t.TempDir(), "old")))
	requireProjectOK(t, os.Mkdir(filepath.Join(p.root, "draft"), 0700))
	_, err = p.db.Exec("DELETE FROM project_templates WHERE template_name='draft'")
	requireProjectOK(t, err)
	requireProjectOK(t, p.recoverIndex(ctx, "draft"))
	after, err := p.PreviewUpload(ctx, "draft")
	requireProjectOK(t, err)
	fresh, err := p.PreviewDelete(ctx, "draft")
	requireProjectOK(t, err)
	if before.Token == "" || before.Token == after.Token || remove.Token == "" || remove.Token == fresh.Token {
		t.Fatal("preview must be specific to the template ID")
	}
}

func TestRenameRecovery(t *testing.T) {
	for _, phase := range []string{"prepared", "moved", "collision", "committed"} {
		t.Run(phase, func(t *testing.T) {
			p := exampleProject(t)
			// Recreate the layout seen by a v0.5.0 journal.
			original := p.dir("demo")
			_, err := p.db.Exec("UPDATE project_templates SET legacy_directory=1")
			requireProjectOK(t, err)
			requireProjectOK(t, os.Remove(filepath.Join(original, historyDir, bindingFile)))
			requireProjectOK(t, os.Rename(original, p.dir("demo")))
			state, err := p.inspect(t.Context(), "demo")
			requireProjectOK(t, err)
			r := renameRecord{Old: "demo", Directory: state.Work.ID, Next: templateBinding{ID: state.History.templateID, Name: "new", LegacyName: "demo", Through: state.History.latest().Number}}
			r.Checksum = r.digest()
			requireProjectOK(t, atomicJSON(r.path(p), r))
			if phase != "prepared" {
				requireProjectOK(t, durableMove(p.dir("demo"), p.dir("new")))
			}
			want := "demo"
			if phase == "committed" {
				_, err = p.db.Exec(`BEGIN; PRAGMA defer_foreign_keys=ON;
UPDATE project_templates SET template_name='new';COMMIT;`)
				requireProjectOK(t, err)
				want = "new"
			}
			if phase == "collision" {
				requireProjectOK(t, os.Mkdir(p.dir("demo"), 0700))
			}
			q := restartProjects(t, p)
			if phase == "collision" {
				for _, n := range []string{"demo", "new"} {
					if _, err := q.acquire(n); reasonOf(err) != "recovery_required" {
						t.Fatal(err)
					}
				}
				if _, err = os.Stat(filepath.Join(p.dir("new"), "app")); err != nil {
					t.Fatal(err)
				}
				return
			}
			_, err = q.Chain(t.Context(), want, 0, 0)
			requireProjectOK(t, err)
			if _, err = os.Stat(r.path(p)); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestDirectoryMigrationRecovery(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	item, _, err := p.project(ctx, "demo")
	requireProjectOK(t, err)
	dir := p.dir(item.ID)
	if _, err = p.PreviewUpload(ctx, item.ID); err == nil {
		t.Fatal("UUID cannot be a display name")
	}
	_, err = p.db.Exec("UPDATE project_templates SET legacy_directory=1")
	requireProjectOK(t, err)
	original := filepath.Join(p.root, "demo")
	requireProjectOK(t, os.Mkdir(original, 0700))
	if err = p.reconcileNames(ctx); err == nil {
		t.Fatal("adopted a conflicting UUID directory")
	}
	requireProjectOK(t, os.Remove(original))
	requireProjectOK(t, p.reconcileNames(ctx))
	if p.dir("demo") != dir {
		t.Fatal("did not finish interrupted move")
	}
	_, err = p.db.Exec("UPDATE project_templates SET legacy_directory=1")
	requireProjectOK(t, err)
	requireProjectOK(t, os.Rename(dir, original))
	requireProjectOK(t, p.recoverIndex(ctx, "demo"))
	if p.dir("demo") != dir {
		t.Fatal("did not resume after writing binding")
	}
	_, err = p.Chain(ctx, item.ID, 0, 0)
	requireProjectOK(t, err)
}

func TestImportHoldsReservationAcrossDirectoryMove(t *testing.T) {
	p := projectFixture(t, filepath.Join(t.TempDir(), "templates"))
	ctx := t.Context()
	requireProjectOK(t, os.Mkdir(p.dir("orders"), 0700))
	release, err := p.Reserve("orders")
	requireProjectOK(t, err)
	defer release()
	requireProjectOK(t, p.recoverIndex(ctx, "orders"))
	item, _, err := p.project(ctx, "orders")
	requireProjectOK(t, err)
	if unlock, err := p.Reserve(item.ID); reasonOf(err) != "template_busy" {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("lost reservation during import: %v", err)
	}
}

func TestMissingUUIDBindingBlocksDeployment(t *testing.T) {
	p := exampleProject(t)
	item, _, err := p.project(t.Context(), "demo")
	requireProjectOK(t, err)
	requireProjectOK(t, os.Remove(filepath.Join(p.dir(item.ID), historyDir, bindingFile)))
	for _, ref := range []string{item.ID, item.Name} {
		if _, err = p.Chain(t.Context(), ref, 0, 0); reasonOf(err) != "history_conflict" {
			t.Fatalf("unexpected chain: %v", err)
		}
	}
}
