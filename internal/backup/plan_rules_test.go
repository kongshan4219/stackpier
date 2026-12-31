package backup

import (
	"context"
	"testing"
	"time"
)

func samplePlan() Plan {
	return Plan{Name: "nightly", Schedule: Timing{Cron: "0 2 * * *"}, Groups: []Group{
		{Mode: "serial", Members: []Member{{ID: "db", WorkloadID: "w1"}}},
		{Mode: "parallel", Members: []Member{{ID: "files", WorkloadID: "w2", Requires: []string{"db"}}}},
	}}
}

func TestPlanDefaultsAndReferences(t *testing.T) {
	p := samplePlan()
	if err := p.normalize(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	first := p.Groups[0].Members[0].ID
	if first == "db" || p.Groups[1].Members[0].Requires[0] != first || len(p.Rules) != 1 || p.Rules[0].MemberIDs[0] != first || p.Rules[0].Compression != "gzip" || p.Retention.Count != 7 || !*p.Schedule.CatchUp {
		t.Fatalf("%+v", p)
	}
	p.Rules = []Rule{}
	old := p
	if err := p.normalize(&old, time.Now()); err != nil || p.Groups[0].Members[0].ID != first || len(p.Rules) != 0 {
		t.Fatalf("%+v %v", p, err)
	}
	for _, bad := range []func(*Plan){
		func(p *Plan) { p.Groups[0].Members[0].Requires = []string{"files"} },
		func(p *Plan) { p.Groups[1].Members[0].WorkloadID = "w1" },
		func(p *Plan) { p.Schedule.Cron = "0 0 31 feb *" },
		func(p *Plan) { p.Retry.MaxRetries = 6 },
		func(p *Plan) { p.Rules = []Rule{{MemberIDs: []string{"x"}}} },
	} {
		p = samplePlan()
		bad(&p)
		if p.normalize(nil, time.Now()) == nil {
			t.Error("accepted invalid plan")
		}
	}
}

func TestConfirmationScope(t *testing.T) {
	p := Preview("enable", []string{"v1"}, nil, nil)
	tok := p["confirm_token"].(string)
	if Confirm("enable", []string{"v1"}, tok) != nil || Confirm("run", []string{"v1"}, tok) == nil || Confirm("enable", []string{"v2"}, tok) == nil {
		t.Fatal("invalid binding")
	}
	if Confirm("enable", []string{"v1"}, signScope("enable", []string{"v1"}, "1")) == nil {
		t.Fatal("expired confirmation accepted")
	}
}

type testRunner struct {
	sources map[string]Source
	queued  []Run
}

func (r *testRunner) PlannedSource(ctx context.Context, id string) (Source, error) {
	return r.BackupSource(ctx, id)
}

func (r *testRunner) BackupSource(_ context.Context, id string) (Source, error) {
	return r.sources[id], nil
}

func (r *testRunner) EnqueueBackup(_ context.Context, run Run) (string, error) {
	r.queued = append(r.queued, run)
	return "task" + run.AttemptID, nil
}

func (r *testRunner) ReconcileBackup(_ context.Context, run Run) (string, error) {
	panic("no new execution")
}

func TestPlanScopeIgnoresScriptVersionButRejectsSourceChange(t *testing.T) {
	r := &testRunner{sources: map[string]Source{"w1": {WorkloadID: "w1", ServerID: "s", ApprovalDigest: "a"}, "w2": {WorkloadID: "w2", ServerID: "s2", ApprovalDigest: "b"}}}
	c := &Controller{runner: r}
	p := samplePlan()
	p.Rules = []Rule{}
	if err := p.normalize(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.inspect(t.Context(), &p, true)
	r.sources["w1"] = Source{WorkloadID: "w1", ServerID: "s", ApprovalDigest: "a-changed"}
	c.inspect(t.Context(), &p, false)
	if p.Groups[0].Members[0].Reason != "" || p.Groups[1].Members[0].Reason != "" {
		t.Fatal(p)
	}
}

func TestLegacyPlanScopeMigratesWithoutReapproval(t *testing.T) {
	r := &testRunner{sources: map[string]Source{"w1": {WorkloadID: "w1", ServerID: "s", TemplateID: "t", ApprovalDigest: "old"}, "w2": {WorkloadID: "w2", ServerID: "s2", ApprovalDigest: "b"}}}
	c := &Controller{runner: r}
	p := samplePlan()
	p.Rules = []Rule{}
	if err := p.normalize(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.inspect(t.Context(), &p, true)
	for _, m := range p.members() {
		m.Approved = c.planScope(&p, m, true)
	}
	r.sources["w1"] = Source{WorkloadID: "w1", ServerID: "s", TemplateID: "t", ApprovalDigest: "new"}
	c.inspect(t.Context(), &p, false)
	if p.Groups[0].Members[0].Reason != "" {
		t.Fatal(p)
	}
	r.sources["w1"] = Source{WorkloadID: "w1", ServerID: "other", TemplateID: "t", ApprovalDigest: "new"}
	c.inspect(t.Context(), &p, false)
	if p.Groups[0].Members[0].Reason != "plan_scope_changed" {
		t.Fatal(p)
	}
}
