package artifact

import (
	"context"
	"os"
	"testing"
)

func addRelation(t *testing.T, p *Projects, id string, v int64) {
	t.Helper()
	_, err := p.db.Exec(`INSERT OR IGNORE INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at)
 VALUES(?,?,?,'u','password','test','','')`, id, id, id)
	requireProjectOK(t, err)
	_, err = p.db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at,
 remote_touched,deployed_version,synced_version,deployed_revision)
 VALUES(?,?,(SELECT template_id FROM project_templates WHERE template_name='demo'),'app','app','binary','{}','running','','',1,?,?,1)`, id, id, v, v)
	requireProjectOK(t, err)
}

func restoreRelations(t *testing.T, p *Projects, check func(context.Context, string, string) bool) *Projects {
	t.Helper()
	requireProjectOK(t, p.Shutdown())
	q := NewProjects(p.db, p.root, 1024)
	t.Cleanup(q.Close)
	q.SetRestoreCheck(check)
	requireProjectOK(t, q.Start(t.Context()))
	return q
}

func checkRelations(t *testing.T, p *Projects, want bool) {
	t.Helper()
	item, known, err := p.project(t.Context(), "demo")
	requireProjectOK(t, err)
	if !known || item.Verified != want {
		t.Fatalf("want verified=%t: %+v", want, item)
	}
}

func TestRestoreDeploymentRelations(t *testing.T) {
	for _, scenario := range []string{"complete", "missing B", "wrong origin", "offline A", "scope changed", "active", "commit failed", "unclean", "bad checkpoint"} {
		t.Run(scenario, func(t *testing.T) {
			p, vs := cleanupFixture(t)
			addRelation(t, p, "A", vs[1].Number)
			addRelation(t, p, "B", vs[3].Number)
			if scenario == "unclean" {
				p.relations = nil // Process died before publishing a clean checkpoint.
			}
			requireProjectOK(t, p.Shutdown())
			exec := func(query string) {
				_, err := p.db.Exec(query)
				requireProjectOK(t, err)
			}
			switch scenario {
			case "missing B":
				exec("DELETE FROM workloads WHERE id='B'")
			case "wrong origin":
				exec("UPDATE system_settings SET value='other' WHERE key='relations-source'")
			case "bad checkpoint":
				requireProjectOK(t, os.WriteFile(p.relationFile(), []byte("{}"), 0600))
			case "active":
				exec("INSERT INTO tasks(id,server_id,workload_id,template_id,action,status,created_at) VALUES('task','A','A',(SELECT template_id FROM project_templates WHERE template_name='demo'),'deploy','running','')")
			case "commit failed":
				exec(`CREATE TRIGGER reject_verified BEFORE UPDATE OF deployment_relations_verified ON project_templates
 WHEN NEW.deployment_relations_verified=1 BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
			}
			seen := map[string]bool{}
			q := restoreRelations(t, p, func(ctx context.Context, name, id string) bool {
				if !isID(name) || id != "A" && id != "B" || seen[id] {
					t.Fatal(name, id)
				}
				seen[id] = true
				if scenario == "scope changed" && id == "B" {
					exec("UPDATE workloads SET config_revision=config_revision+1 WHERE id='A'")
				}
				return scenario != "offline A" || id != "A"
			})
			ok := scenario == "complete"
			checkRelations(t, q, ok)
			if ok && len(seen) != 2 || (scenario == "missing B" || scenario == "wrong origin" || scenario == "unclean" || scenario == "bad checkpoint") && len(seen) != 0 {
				t.Fatal(seen)
			}
			q = restartProjects(t, q)
			checkRelations(t, q, ok)
			check, err := q.PreviewDelete(t.Context(), "demo")
			requireProjectOK(t, err)
			if check.Token != "" || ok && len(check.Workloads) != 2 {
				t.Fatal(check)
			}
			h, err := q.history(t.Context(), "demo")
			requireProjectOK(t, err)
			for _, v := range h.Versions {
				if v.State != "complete" {
					t.Fatal("automatic cleanup", v)
				}
			}
			q.SetHistoryCheck(func(context.Context, string) (int64, string) { return vs[1].Number, "" })
			op := waitCleanup(t, q)
			if ok && (op.Status != "completed" || op.Processed != 1 || op.Items[0].Version != vs[0].Number) ||
				!ok && (op.Status != "deferred" || op.Before != nil || op.Reason != "relations_unverified") {
				t.Fatal(op)
			}
		})
	}
}

func TestPendingRestoreTracksInterveningDeployments(t *testing.T) {
	p, vs := cleanupFixture(t)
	addRelation(t, p, "A", vs[1].Number)
	requireProjectOK(t, p.Shutdown())
	// A fresh database knows only B. Losing it cannot erase the need to
	// recover both A and B in the database of the original source.
	q := projectFixture(t, p.root)
	checkRelations(t, q, false)
	addRelation(t, q, "B", vs[3].Number)
	requireProjectOK(t, q.Shutdown())
	check := func(context.Context, string, string) bool { return true }
	old := restoreRelations(t, p, check)
	checkRelations(t, old, false)
	requireProjectOK(t, old.Shutdown())
	addRelation(t, old, "B", vs[3].Number)
	reopened := restartProjects(t, old)
	checkRelations(t, reopened, false)
	full := restoreRelations(t, reopened, check)
	checkRelations(t, full, true)
}
