package api_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestDockerVolumeRoutesRemoved(t *testing.T) {
	e := setupM4APIEnv(t)
	s := e.createServer(t, "inventory", "inventory.invalid", "root", false)
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, base},
		{http.MethodPost, base + "/refresh"},
		{http.MethodDelete, base + "/outside-volume"},
	} {
		before := e.host.execCount()
		rec := doJSONRequest(t, e.handler, ep.method, ep.path, m4TestMasterKey, "")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "endpoint not found") || e.host.execCount() != before {
			t.Errorf("%s %s: want 404 without remote calls, got %d", ep.method, ep.path, rec.Code)
		}
	}
}
