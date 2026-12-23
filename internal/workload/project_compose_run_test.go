package workload

import (
	"testing"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestComposePublicationState(t *testing.T) {
	w := Workload{Type: TypeDockerCompose}
	w.Runtime.PendingDesired = "running"
	site := driver.Site{
		Unit:    "running",
		Compose: &driver.ComposeSite{Proof: driver.ComposeProof{IDs: []string{"c1", "c2"}}},
	}
	if !verifiedState(w, site) {
		t.Fatal("running compose project rejected")
	}
	for _, tc := range []struct {
		unit string
		ids  []string
	}{
		{"failed", []string{"c1"}},
		{"stopped", []string{"c1"}},
		{"running", nil},
	} {
		site.Unit = tc.unit
		site.Compose.Proof.IDs = tc.ids
		if verifiedState(w, site) {
			t.Errorf("accepted %+v", tc)
		}
	}
	w.Runtime.PendingDesired = "stopped"
	site.Unit = "stopped"
	if !verifiedState(w, site) {
		t.Fatal("stopped deployment rejected")
	}
}
