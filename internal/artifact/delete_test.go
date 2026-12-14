package artifact

import (
	"os"
	"path/filepath"
	"testing"
)

func restartProjects(t *testing.T, p *Projects) *Projects {
	t.Helper()
	requireProjectOK(t, p.Shutdown())
	next := NewProjects(p.db, p.root, 1024)
	t.Cleanup(next.Close)
	requireProjectOK(t, next.Start(t.Context()))
	return next
}

func TestInterruptedTemplateDeletion(t *testing.T) {
	for _, phase := range []string{"prepared", "moved", "committed", "partial", "collision", "swapped", "unexpected", "modified", "bad receipt"} {
		t.Run(phase, func(t *testing.T) {
			p, versions := cleanupFixture(t)
			ctx := t.Context()
			preview, err := p.PreviewDelete(ctx, "demo")
			requireProjectOK(t, err)
			record, err := p.prepareDelete(ctx, preview)
			requireProjectOK(t, err)
			trash, source := record.path(p), preview.Path
			if phase != "prepared" {
				requireProjectOK(t, durableMove(source, trash))
			}
			if phase != "prepared" && phase != "moved" && phase != "collision" {
				_, err := p.db.Exec("DELETE FROM project_templates WHERE template_name='demo'")
				requireProjectOK(t, err)
				if phase == "bad receipt" {
					record.Checksum = "foreign"
				}
				_, err = p.db.Exec("INSERT INTO system_settings VALUES(?,?,'')", record.key(), record.Checksum)
				requireProjectOK(t, err)
			}
			switch phase {
			case "partial":
				requireProjectOK(t, os.Remove(filepath.Join(trash, "app")))
			case "swapped":
				requireProjectOK(t, os.Rename(trash, trash+"-old"))
				requireProjectOK(t, os.Mkdir(trash, 0700))
			case "unexpected":
				requireProjectOK(t, createMarker(filepath.Join(trash, lockFile)))
			case "modified":
				requireProjectOK(t, os.WriteFile(filepath.Join(trash, "app"), []byte("foreign contents"), 0644))
			case "collision", "committed":
				requireProjectOK(t, os.Mkdir(source, 0700))
				requireProjectOK(t, createMarker(filepath.Join(source, "keep")))
			}
			q := restartProjects(t, p)
			if phase == "collision" || phase == "committed" {
				_, err := os.Stat(filepath.Join(source, "keep"))
				requireProjectOK(t, err)
			}
			switch phase {
			case "prepared", "moved":
				h, err := q.history(ctx, "demo")
				requireProjectOK(t, err)
				if len(h.Versions) != len(versions) || h.latest().Digest != versions[3].Digest {
					t.Fatal(h)
				}
				check, err := q.PreviewDelete(ctx, "demo")
				requireProjectOK(t, err)
				requireProjectOK(t, q.DeleteTemplate(ctx, "demo", "demo", check.Token))
			case "collision", "swapped", "unexpected", "modified", "bad receipt":
				if _, err := q.PreviewDelete(ctx, "demo"); reasonOf(err) != "recovery_required" {
					t.Fatal(err)
				}
				_, err := os.Stat(trash)
				requireProjectOK(t, err)
				_, err = q.PreviewUpload(ctx, "other")
				requireProjectOK(t, err)
				return
			}
			paths, err := filepath.Glob(filepath.Join(q.private, "delete-*"))
			requireProjectOK(t, err)
			if len(paths) > 0 {
				t.Fatal("hidden deletion residue", paths)
			}
			var receipts int
			requireProjectOK(t, q.db.QueryRow("SELECT count(*) FROM system_settings WHERE key LIKE 'template-delete:%'").Scan(&receipts))
			if receipts != 0 {
				t.Fatal(receipts)
			}
		})
	}
}

func TestDeleteRollsBackWhenReceiptFails(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	preview, err := p.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	_, err = p.db.Exec(`CREATE TRIGGER reject_receipt BEFORE INSERT ON system_settings
 WHEN NEW.key LIKE 'template-delete:%' BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	requireProjectOK(t, err)
	if err = p.DeleteTemplate(ctx, "demo", "demo", preview.Token); err == nil {
		t.Fatal("missing receipt accepted")
	}
	after, err := p.PreviewDelete(ctx, "demo")
	requireProjectOK(t, err)
	if after.Missing || !after.indexed || after.Token != preview.Token {
		t.Fatal(after)
	}
}
