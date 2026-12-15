package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/store"
)

type testRemover struct {
	repo                  *Repository
	failCheck, failRemove string
	calls                 []string
	entered, release      chan struct{}
}

func (m *testRemover) RemoveForServer(ctx context.Context, id string, check bool, previousScope string) error {
	if m.entered != nil {
		close(m.entered)
		m.entered = nil
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.release:
		}
	}
	action := "remove"
	if check {
		action = "inspect"
	}
	if previousScope == "scope-"+id {
		action += "?"
	}
	m.calls = append(m.calls, action+id)
	if !check {
		if err := m.repo.RecordRemovalScope(ctx, "a", id, "scope-"+id); err != nil {
			return err
		}
	}
	if check && id == m.failCheck || !check && id == m.failRemove {
		return errors.New("sensitive test error")
	}
	return nil
}
func deletionFixture(t *testing.T) (*Service, *testRemover) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('a','Alpha','a','root','password','secret','',''),('b','Beta','b','root','password','secret','','');
 INSERT INTO project_templates(template_name,template_id) VALUES('demo','c6572176-649e-498a-887f-59eaaef6ef5d');
 INSERT INTO tasks(id,server_id,action,status,created_at) VALUES('task','a','stop','succeeded','');
 INSERT INTO docker_volumes(id,server_id,endpoint,engine_id,name,first_seen_at,last_seen_at,state,state_at) VALUES('v','a','e','engine','volume','','','unknown','');`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 6; i++ {
		id := fmt.Sprint(i)
		_, err = db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at,remote_touched)
 VALUES(?,'a','c6572176-649e-498a-887f-59eaaef6ef5d',?,?,'binary','{}','stopped','','',?)`, id, "app"+id, id, i <= 5)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := NewRepository(db)
	m := &testRemover{repo: r}
	d := r.EnableDeletions(m)
	t.Cleanup(d.Close)
	return NewService(r, nil, 30, 5, nil), m
}
func confirmed(t *testing.T, s *Service, destroyed bool) DeleteConfirmation {
	t.Helper()
	p, err := s.Deletions().Preview(t.Context(), "a")
	if err != nil || p.Token == "" {
		t.Fatal(err, p)
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "secret") {
		t.Fatal("credential in preview")
	}
	return DeleteConfirmation{Name: p.Name, Token: p.Token, Destroyed: &destroyed}
}
func submit(t *testing.T, s *Service, destroyed bool) string {
	t.Helper()
	id, err := s.StartDeletion(t.Context(), "a", confirmed(t, s, destroyed))
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func completed(t *testing.T, s *Service, id string) any {
	t.Helper()
	s.Deletions().wg.Wait()
	result, err := s.Deletions().Result(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), "sensitive") {
		t.Fatal("leaked remote error")
	}
	return result
}
func TestM6ServerRemovalRetry(t *testing.T) {
	s, m := deletionFixture(t)
	m.failCheck = "3"
	p := completed(t, s, submit(t, s, false)).(*DeletionProgress)
	if p.Phase != "precheck" || p.Completed != 0 || p.Total != 5 || p.Items[2].Result != "failed" || len(m.calls) != 3 {
		t.Fatal(p, m.calls)
	}
	m.failCheck = ""
	m.failRemove = "3"
	m.calls = nil
	p = completed(t, s, submit(t, s, false)).(*DeletionProgress)
	if p.Status != "failed" || p.Completed != 2 || p.Items[2].Result != "unknown" || p.Items[3].Result != "not_started" || len(m.calls) != 8 {
		t.Fatal(p, m.calls)
	}
	if err := s.Deletions().Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.failRemove = ""
	m.calls = nil
	db := s.repo.db
	_, err := db.Exec(`CREATE TRIGGER refuse BEFORE DELETE ON servers BEGIN SELECT RAISE(ABORT,'injected'); END`)
	if err != nil {
		t.Fatal(err)
	}
	p = completed(t, s, submit(t, s, false)).(*DeletionProgress)
	if p.Phase != "cleanup" || p.Status != "failed" || p.Completed != 3 || !slices.Equal(m.calls, []string{"inspect?3", "inspect4", "inspect5", "remove?3", "remove4", "remove5"}) {
		t.Fatal(p, m.calls)
	}
	if _, err = db.Exec("DROP TRIGGER refuse"); err != nil {
		t.Fatal(err)
	}
	id := submit(t, s, false)
	r := completed(t, s, id).(receipt)
	if r.Result != "uninstalled" || len(m.calls) != 6 {
		t.Fatal(r, m.calls)
	}
	for _, table := range []string{"server_deletions", "workloads", "tasks", "docker_volumes"} {
		var n int
		if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatal(table, n, err)
		}
	}
	if _, err = s.Get(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	d := s.Deletions()
	if time.Until(r.expires) > 10*time.Minute || time.Until(r.expires) < 9*time.Minute {
		t.Fatal("receipt lifetime")
	}
	if again := completed(t, s, id).(receipt); again != r {
		t.Fatal("receipt extended")
	}
	r.expires = time.Now()
	d.receipts[id] = r
	if _, err = d.Result(t.Context(), id); err == nil {
		t.Fatal("expired receipt returned")
	}
}

func TestM6ServerRemovalMutualExclusion(t *testing.T) {
	s, m := deletionFixture(t)
	confirmation := confirmed(t, s, false)
	ctx := t.Context()
	if _, err := s.StartDeletion(ctx, "b", confirmation); err == nil {
		t.Fatal("token reused")
	}
	entered := make(chan struct{})
	m.entered = entered
	m.release = make(chan struct{})
	defer func() {
		if m.release != nil {
			close(m.release)
		}
	}()
	id := submit(t, s, false)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("precheck did not start")
	}
	if _, err := s.StartDeletion(ctx, "a", confirmation); err == nil {
		t.Fatal("duplicate deletion")
	}
	if _, err := s.repo.AcquireOperation(ctx, "a"); err == nil {
		t.Fatal("mutation allowed")
	}
	if _, err := s.Probe(ctx, "a"); err == nil {
		t.Fatal("probe allowed")
	}
	if p, err := s.Deletions().Preview(ctx, "a"); err != nil || p.Token != "" || len(p.Blockers) == 0 {
		t.Fatal(p, err)
	}
	if srv, err := s.Get(ctx, "a"); err != nil || srv.Deletion == nil || srv.Deletion.ID != id {
		t.Fatal(srv.Deletion, err)
	}
	close(m.release)
	if r := completed(t, s, id).(receipt); r.Result != "uninstalled" {
		t.Fatal(r)
	}
	m.release = nil
}
func TestM6ServerDestroyedAndRecovery(t *testing.T) {
	s, m := deletionFixture(t)
	d := s.Deletions()
	ctx := t.Context()
	p := DeletionProgress{ID: "old", Phase: "uninstall", Status: "running", Items: []DeletionItem{{ID: "1", Result: "running"}, {ID: "2", Result: "not_started"}}}
	if err := p.save(ctx, d.repo.db, "a"); err != nil {
		t.Fatal(err)
	}
	if err := d.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	old := completed(t, s, "old").(*DeletionProgress)
	if old.Status != "interrupted" || old.Items[0].Result != "unknown" || old.Items[1].Result != "not_started" {
		t.Fatal(old)
	}
	c := confirmed(t, s, true)
	if _, err := d.repo.db.Exec("UPDATE tasks SET status='pending'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartDeletion(ctx, "a", c); err == nil {
		t.Fatal("ignored queue")
	}
	if _, err := d.repo.db.Exec("UPDATE tasks SET status='succeeded'"); err != nil {
		t.Fatal(err)
	}
	id := submit(t, s, true)
	r := completed(t, s, id).(receipt)
	if r.Result != "records_only" || len(m.calls) != 0 {
		t.Fatal(r, m.calls)
	}
	if _, err := d.Result(ctx, "old"); err == nil {
		t.Fatal("retained deletion history")
	}
	next := s.repo.EnableDeletions(m)
	defer next.Close()
	if _, err := next.Result(ctx, id); err == nil {
		t.Fatal("receipt survived restart")
	}
}
