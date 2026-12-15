package workload

import (
	"maps"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestRestoreScopeTracksProbedEngineAcrossFirstBinding(t *testing.T) {
	ref := driver.WorkloadRef{ComposeEngine: &driver.ComposeEngine{}}
	site := &driver.ComposeSite{Engine: driver.ComposeEngine{ID: "prod", Endpoint: "unix:///run/docker.sock"}}
	scope := func() map[string]string {
		p := newPlan(Workload{})
		p.Preview.Restore = &restorePreview{}
		p.Compose = &driver.ComposePlan{}
		if err := p.destinationScope(ref, site); err != nil {
			t.Fatal(err)
		}
		return p.Scope
	}
	preview := scope()
	*ref.ComposeEngine = site.Engine
	if !maps.Equal(preview, scope()) {
		t.Fatal("first Engine binding invalidated the restore preview")
	}
	site.Engine.ID = "different"
	if maps.Equal(preview, scope()) {
		t.Fatal("Engine replacement did not invalidate the restore preview")
	}
}

func TestUnconfirmedEstablishmentDoesNotReplayOnEmptyHost(t *testing.T) {
	w := Workload{ID: "w", ProjectStatus: ProjectStatus{Touched: 1, Runtime: runtimeState{Intent: "attempt"}}}
	p := newPlan(w)
	p.simulate(w, driver.Site{}, []artifact.Version{{Number: 1}})
	if len(p.Steps) != 0 || len(p.Preview.Conflicts) != 1 {
		t.Fatal(p.Preview)
	}
	issue := p.Preview.Conflicts[0]
	if issue.Reason != "identity_mismatch" || !strings.Contains(issue.Message, "首次建立") {
		t.Fatal(issue)
	}
}

func TestM6PlanRequiresIntermediateVersionAndConfirmedScope(t *testing.T) {
	old := []artifact.Entry{{Path: "bin", Type: "directory"}, {Path: "bin/app", Type: "file", SHA: "1"}}
	mid := artifact.Version{Number: 12, Entries: append(append([]artifact.Entry{}, old...), artifact.Entry{Path: "cache", Type: "directory"})}
	end := artifact.Version{Number: 13, Entries: old}
	chain := []artifact.Version{{Number: 11, Entries: old}, mid, end}
	n := int64(11)
	w := Workload{ID: "w", ProjectStatus: ProjectStatus{TemplateName: "renamed", LegacyTemplateName: "x", TemplateIdentity: "legacy", Synced: &n, Deployed: &n, Touched: 1, Runtime: runtimeState{SyncTask: "t"}}}
	s := driver.Site{Exists: true, Manifest: &driver.RemoteVersion{ID: "w", Task: "t", Template: "x", Version: 11, Entries: old},
		Entries: append(append([]artifact.Entry{}, old...), artifact.Entry{Path: "cache", Type: "directory"})}
	p := newPlan(w)
	p.simulate(w, s, chain)
	if len(p.Preview.Conflicts) != 1 || p.Preview.Conflicts[0].Version != 12 {
		t.Fatal(p.Preview)
	}
	s.Entries[2] = artifact.Entry{Path: "bin/extra", Type: "file", SHA: "extra"}
	p = newPlan(w)
	p.simulate(w, s, chain)
	if len(p.Steps) != 2 || len(p.Preview.Extras) != 1 || len(p.Versions) != 3 {
		t.Fatal(p.Preview)
	}
	r := projectRun{input: projectInput{Scope: p.Scope}}
	s.Entries[2].SHA = "new"
	changed := newPlan(w)
	changed.simulate(w, s, chain)
	if err := r.checkPlan(changed); err == nil || r.step != 12 {
		t.Fatal("unconfirmed change allowed")
	}
	s.Entries = s.Entries[:2]
	gone := newPlan(w)
	gone.simulate(w, s, chain)
	if err := r.checkPlan(gone); err != nil {
		t.Fatal(err)
	}
}

func TestM6RejectUnknownReleaseAndPlan(t *testing.T) {
	n := int64(11)
	w := Workload{ID: "w", ProjectStatus: ProjectStatus{TemplateName: "renamed", LegacyTemplateName: "x", TemplateIdentity: "legacy", Synced: &n, Deployed: &n, Touched: 1, Runtime: runtimeState{SyncTask: "t", ReleaseTask: "t"}}}
	old := []artifact.Entry{{Path: "app", Type: "file", SHA: "1"}}
	chain := []artifact.Version{{Number: 11, Entries: old}}
	s := driver.Site{Exists: true, Manifest: &driver.RemoteVersion{ID: "w", Task: "t", Template: "x", Version: 11, Entries: old}, Entries: old}
	for _, release := range []*driver.Release{nil, {ID: "w", Task: "other", Version: 11}} {
		s.Release = release
		p := newPlan(w)
		p.simulate(w, s, chain)
		if len(p.Preview.Conflicts) == 0 {
			t.Fatal("missing or unknown release accepted")
		}
	}
	s.Release = &driver.Release{ID: "w", Task: "t", Version: 11}
	w.Runtime.ReleaseHash = objectHash(s.Release)
	s.Plan = &driver.SyncPlan{ID: "w", Task: "other", To: 11}
	p := newPlan(w)
	p.simulate(w, s, chain)
	if len(p.Preview.Conflicts) == 0 {
		t.Fatal("unexpected recovery plan")
	}
}
