package workload

import (
	"testing"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestComposePublicationState(t *testing.T) {
	w := Workload{Type: TypeDockerCompose}
	w.Runtime.PendingDesired = "running"
	w.Runtime.Compose.Completed = []string{"init"}
	live := driver.ProjectContainer{Image: "web", State: "running", Health: new("none")}
	init := driver.ProjectContainer{Image: "init", State: "exited", Completed: true, Exit: new(0)}
	site := driver.Site{
		Unit:    "running",
		Release: &driver.Release{Task: "new", Images: map[string]string{"web": "web", "init": "init"}},
		Compose: &driver.ComposeSite{Services: []driver.ProjectService{
			{Service: "web", Containers: []driver.ProjectContainer{live, live}},
			{Service: "init", Containers: []driver.ProjectContainer{init}},
		}},
	}
	if !verifiedState(w, site) {
		t.Fatal("running replicas with completed dependency rejected")
	}
	for _, tc := range []struct{ unit, state, health string }{
		{"failed", "restarting", "none"}, {"running", "restarting", "none"},
		{"running", "exited", "none"}, {"running", "running", "unhealthy"},
		{"running", "running", "starting"}, {"stopped", "running", "none"},
	} {
		site.Unit = tc.unit
		replica := &site.Compose.Services[0].Containers[1]
		replica.State, replica.Health = tc.state, &tc.health
		if verifiedState(w, site) {
			t.Errorf("accepted %+v", tc)
		}
	}
	w.Runtime.PendingDesired = "stopped"
	site.Unit = "stopped"
	site.Compose.Services[0].Containers = []driver.ProjectContainer{{Image: "web", State: "created"}}
	if !verifiedState(w, site) {
		t.Fatal("stopped deployment rejected")
	}
}
