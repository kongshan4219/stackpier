package workload

import (
	"testing"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestRestoredSiteRequiresOriginalPublication(t *testing.T) {
	v := int64(24)
	entries := []artifact.Entry{{Path: "app", Type: "file", SHA: "digest"}}
	site := driver.Site{Exists: true, Unit: "stopped", UnitSHA: "unit", EnvSHA: "env", Entries: entries,
		Manifest: &driver.RemoteVersion{ID: "A", Template: "demo", Version: v, Task: "sync", Entries: entries},
		Release:  &driver.Release{ID: "A", Version: v, Task: "publish", Revision: 3}}
	w := Workload{ID: "A", Type: TypeBinary, DeployedRevision: 3,
		ProjectStatus: ProjectStatus{TemplateName: "renamed", LegacyTemplateName: "demo", TemplateIdentity: "legacy", Deployed: &v, Synced: &v, Touched: 1,
			Runtime: runtimeState{SyncTask: "sync", ManifestHash: objectHash(site.Manifest), ReleaseTask: "publish",
				ReleaseHash: objectHash(site.Release), EnvSHA: "env", UnitSHA: "unit"}}}
	if !restoredSiteMatches(w, site) {
		t.Fatal("stopped publication rejected")
	}
	for _, change := range []func(*driver.Site){
		func(s *driver.Site) { s.Exists = false },
		func(s *driver.Site) { s.Unit = "unknown" },
		func(s *driver.Site) { s.Entries = nil },
		func(s *driver.Site) { s.Plan = &driver.SyncPlan{} },
		func(s *driver.Site) { s.Release = &driver.Release{ID: "B", Version: v, Task: "publish", Revision: 3} },
		func(s *driver.Site) {
			s.Manifest = &driver.RemoteVersion{ID: "B", Template: "demo", Version: v, Task: "sync", Entries: entries}
		},
	} {
		bad := site
		change(&bad)
		if restoredSiteMatches(w, bad) {
			t.Fatal("unverified site accepted", bad)
		}
	}
	w.Type, site.UnitSHA, w.Runtime.UnitSHA = TypeDockerCompose, "", ""
	site.Release.Images = map[string]string{"api": "image"}
	w.Runtime.ReleaseHash = objectHash(site.Release)
	w.Runtime.Compose = driver.ComposeProof{IDs: []string{"container"}, MountSHA: "mounts"}
	site.Compose = &driver.ComposeSite{Proof: w.Runtime.Compose, Services: []driver.ProjectService{
		{Service: "api", Containers: []driver.ProjectContainer{{ID: "container", Image: "image"}}},
	}}
	if !restoredSiteMatches(w, site) {
		t.Fatal("complete Compose publication rejected")
	}
	site.Compose.Proof.MountSHA = "different"
	if restoredSiteMatches(w, site) {
		t.Fatal("changed Compose mounts accepted")
	}
	w.Runtime = runtimeState{Removed: true}
	w.Synced, w.Deployed, w.DeployedRevision = nil, nil, 0
	if restoredSiteMatches(w, site) || !restoredSiteMatches(w, driver.Site{Exists: true, Unit: "absent"}) {
		t.Fatal("retained data must still belong to the instance and have no active publication")
	}
}
