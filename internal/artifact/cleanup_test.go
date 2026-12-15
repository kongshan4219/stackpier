package artifact

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func cleanupFixture(t *testing.T) (*Projects, []VersionInfo) {
	p := exampleProject(t)
	for _, v := range []string{"two", "three", "four"} {
		requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "app"), []byte(v), 0644))
		requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "other"), []byte(v), 0644))
		requireProjectOK(t, p.register(t.Context(), "demo", v, func(*sql.Tx, string) error { return nil }))
	}
	h, err := p.history(t.Context(), "demo")
	requireProjectOK(t, err)
	p.SetHistoryCheck(func(context.Context, string) (int64, string) { return h.latest().Number, "" })
	return p, h.Versions
}

func waitCleanup(t *testing.T, p *Projects) Scan {
	t.Helper()
	id, err := p.Cleanup(t.Context(), "demo")
	requireProjectOK(t, err)
	for range 300 {
		op, err := p.Operation(t.Context(), id)
		requireProjectOK(t, err)
		if op.Status != "pending" && op.Status != "running" {
			return op
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cleanup timeout")
	return Scan{}
}

func TestM6CleanupWhileLocked(t *testing.T) {
	p, vs := cleanupFixture(t)
	lock := filepath.Join(p.dir("demo"), lockFile)
	requireProjectOK(t, createMarker(lock))
	p.SetHistoryCheck(func(context.Context, string) (int64, string) { return vs[1].Number, "" })
	out := waitCleanup(t, p)
	if out.Status != "completed" || out.Processed != 1 || out.Before == nil || *out.Before != vs[1].Number {
		t.Fatal(out)
	}
	_, err := os.Stat(lock)
	requireProjectOK(t, err)
	h, err := p.history(t.Context(), "demo")
	requireProjectOK(t, err)
	for i, v := range h.Versions {
		if i == 0 && v.State != "pruned" || i > 0 && v.State != "complete" {
			t.Fatal(i, v)
		}
	}
	check, err := p.PreviewDelete(t.Context(), "demo")
	requireProjectOK(t, err)
	if check.Token != "" || len(check.Blockers) == 0 || check.Blockers[0].Reason != "locked" {
		t.Fatal(check)
	}
}

func TestM6CleanupRecovery(t *testing.T) {
	for _, point := range []string{"partial", "before-marker", "after-marker"} {
		t.Run(point, func(t *testing.T) {
			marker := point == "after-marker"
			p, vs := cleanupFixture(t)
			ctx := t.Context()
			// v1 has already been reclaimed. The crash only affects v2.
			p.SetHistoryCheck(func(context.Context, string) (int64, string) { return vs[1].Number, "" })
			if first := waitCleanup(t, p); first.Status != "completed" || first.Processed != 1 {
				t.Fatal(first)
			}
			base := filepath.Join(p.dir("demo"), historyDir, strconv.FormatInt(vs[1].Number, 10))
			_, err := p.db.Exec("UPDATE template_versions SET state='incomplete' WHERE version=?", vs[1].Number)
			requireProjectOK(t, err)
			requireProjectOK(t, os.Remove(filepath.Join(base, "app")))
			op := Scan{
				ID: "interrupted", Template: "demo", Kind: "cleanup", Status: "running",
				Before: &vs[3].Number, Total: new(3), Processed: 1,
				Items: []scanItem{{Version: vs[0].Number, Result: "cleaned"}, {Version: vs[1].Number, Result: "running"}, {Version: vs[2].Number, Result: "not_started"}},
			}
			requireProjectOK(t, op.save(ctx, p.db))
			expected := "incomplete"
			if point != "partial" {
				requireProjectOK(t, os.Remove(filepath.Join(base, "other")))
			}
			if marker {
				requireProjectOK(t, createMarker(filepath.Join(base, prunedFile)))
				expected = "cleaned"
			}
			q := restartProjects(t, p)
			recovered, err := q.Operation(ctx, op.ID)
			requireProjectOK(t, err)
			if recovered.Status != "interrupted" || recovered.Items[0].Result != "cleaned" || recovered.Items[1].Result != expected || recovered.Items[2].Result != "not_started" {
				t.Fatal(recovered)
			}
			if !marker {
				if _, err = os.Stat(filepath.Join(base, prunedFile)); !os.IsNotExist(err) {
					t.Fatal("marker added")
				}
				if point == "partial" {
					_, err = os.Stat(filepath.Join(base, "other"))
					requireProjectOK(t, err)
				}
			}
			q.SetHistoryCheck(func(context.Context, string) (int64, string) { return 0, "version_unverified" })
			if retry := waitCleanup(t, q); retry.Status != "deferred" || retry.Processed != 0 {
				t.Fatal(retry)
			}
			q.SetHistoryCheck(func(context.Context, string) (int64, string) { return vs[3].Number, "" })
			out := waitCleanup(t, q)
			want := 2
			if marker {
				want = 1
			}
			if out.Status != "completed" || out.Processed != want || len(out.Items) != want || out.Items[0].Version != vs[3-want].Number {
				t.Fatal(out)
			}
			after, err := q.history(ctx, "demo")
			requireProjectOK(t, err)
			for i, v := range after.Versions {
				if v.Digest != vs[i].Digest || i < 3 && v.State != "pruned" || i == 3 && v.State != "complete" {
					t.Fatal(i, v)
				}
			}
		})
	}
}

func TestM6CleanupStorageFailure(t *testing.T) {
	for _, state := range []string{"planned", "incomplete"} {
		p, _ := cleanupFixture(t)
		_, err := p.db.Exec(`CREATE TRIGGER stop_cleanup BEFORE UPDATE OF state ON template_versions WHEN NEW.state='` + state + `' BEGIN SELECT RAISE(ABORT,'injected'); END`)
		requireProjectOK(t, err)
		op := waitCleanup(t, p)
		if op.Status != "failed" || op.Processed != 0 {
			t.Fatal(op)
		}
		h, err := p.history(t.Context(), "demo")
		requireProjectOK(t, err)
		for _, v := range h.Versions {
			if v.State != "complete" {
				t.Fatal(v)
			}
		}
	}
}
func TestM6CleanupProtectsReferencesAndRechecksScope(t *testing.T) {
	p, vs := cleanupFixture(t)
	ctx := t.Context()
	_, err := p.db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('a','a','a','root','password','test','','');
 INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at) VALUES('w','a',(SELECT template_id FROM project_templates WHERE template_name='demo'),'app','demo','binary','{}','running','','');
 INSERT INTO tasks(id,server_id,workload_id,template_id,status,action,created_at) VALUES('t','a','w',(SELECT template_id FROM project_templates WHERE template_name='demo'),'pending','deploy','');
 INSERT INTO task_version_refs VALUES('t',(SELECT template_id FROM project_templates WHERE template_name='demo'),?)`, vs[1].Number)
	requireProjectOK(t, err)
	_, err = p.db.Exec(`INSERT INTO recovery_version_refs VALUES('w',(SELECT template_id FROM project_templates WHERE template_name='demo'),?)`, vs[2].Number)
	requireProjectOK(t, err)
	check := p.boundary
	p.SetHistoryCheck(func(ctx context.Context, name string) (int64, string) {
		_, err := p.db.ExecContext(ctx, "UPDATE servers SET port=23 WHERE id='a'")
		if err != nil {
			return 0, "storage_error"
		}
		return check(ctx, name)
	})
	if op := waitCleanup(t, p); op.Status != "deferred" || op.Reason != "scope_changed" || op.Before != nil {
		t.Fatal(op)
	}
	p.SetHistoryCheck(check)
	out := waitCleanup(t, p)
	if out.Status != "completed" || out.Processed != 1 || out.Items[0].Version != vs[0].Number {
		t.Fatal(out)
	}
	chain, err := p.Chain(ctx, "demo", vs[1].Number, vs[3].Number)
	requireProjectOK(t, err)
	if len(chain) != 3 {
		t.Fatal(chain)
	}
}
func TestM6CleanupPartialFailure(t *testing.T) {
	p, vs := cleanupFixture(t)
	_, err := p.db.Exec(`CREATE TRIGGER stop_second BEFORE UPDATE OF state ON template_versions WHEN NEW.state='incomplete' AND NEW.version=` + strconv.FormatInt(vs[1].Number, 10) + ` BEGIN SELECT RAISE(ABORT,'injected'); END`)
	requireProjectOK(t, err)
	out := waitCleanup(t, p)
	if out.Status != "failed" || out.Processed != 1 || *out.Total != 3 || out.Items[0].Result != "cleaned" || out.Items[1].Result != "failed" || out.Items[2].Result != "not_started" {
		t.Fatal(out)
	}
	_, err = p.db.Exec("DROP TRIGGER stop_second")
	requireProjectOK(t, err)
	out = waitCleanup(t, p)
	if out.Status != "completed" || out.Processed != 2 || out.Items[0].Version != vs[1].Number {
		t.Fatal(out)
	}
}

func TestM6CleanupRejectUnknownRemaining(t *testing.T) {
	p, vs := cleanupFixture(t)
	_, err := p.db.Exec("UPDATE template_versions SET state='incomplete' WHERE version=?", vs[0].Number)
	requireProjectOK(t, err)
	path := filepath.Join(p.dir("demo"), historyDir, strconv.FormatInt(vs[0].Number, 10), "foreign")
	requireProjectOK(t, os.WriteFile(path, []byte("unknown"), 0644))
	if op := waitCleanup(t, p); op.Status != "failed" || op.Processed != 0 {
		t.Fatal(op)
	}
	_, err = os.Stat(path)
	requireProjectOK(t, err)
}
