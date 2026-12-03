package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
)

// The wire representation is intentionally separate from the store model so a
// missing field or accidental JSON tag change fails at the API boundary.
type volumeResponse struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	State            string `json:"state"`
	LastCheckedAt    string `json:"last_checked_at"`
	LastDeleteResult string `json:"last_delete_result"`
	LastDeleteAt     string `json:"last_delete_at"`
	Mounts           []struct {
		WorkloadID  string `json:"workload_id"`
		Destination string `json:"destination"`
		ReadOnly    bool   `json:"read_only"`
		Current     bool   `json:"current"`
	} `json:"mounts"`
}

func TestAT11_DockerVolumeLifecycle(t *testing.T) {
	e, engine := newVolumeAPI(t)
	s := e.createServer(t, "volume-host", "volume.invalid", "root", false)
	e.probeServerOK(t, s.ID)
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	action := func(id, name string) {
		t.Helper()
		e.waitTask(t, e.enqueueAction(t, id, name, "").ID, task.StatusSucceeded)
		if name == task.ActionRemove {
			rec := doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+id, m4TestMasterKey, "")
			decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
		}
	}
	deploy := func(slug string) string {
		t.Helper()
		w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":%q,"name":%q,"type":"docker_compose","spec_json":{"compose_yaml":%q}}`, s.ID, slug, slug, volumeCompose("stackpier-"+slug)))
		action(w.ID, task.ActionDeploy)
		return w.ID
	}
	writer, reader := deploy("writer"), deploy("reader")
	list := func(refresh bool) map[string]volumeResponse {
		t.Helper()
		method, url := http.MethodGet, base
		if refresh {
			method, url = http.MethodPost, base+"/refresh"
		}
		before := engine.remoteCalls()
		rec := doJSONRequest(t, e.handler, method, url, m4TestMasterKey, "")
		if !refresh && engine.remoteCalls() != before {
			t.Fatal("GET contacted the Engine instead of reading the persisted inventory")
		}
		assertJSONContentType(t, rec)
		var resp struct {
			Data []volumeResponse
			Meta struct{ Total int }
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Meta.Total != 2 || len(resp.Data) != 2 {
			t.Fatalf("%s %s = %d %s; want two actual volumes", method, url, rec.Code, rec.Body.String())
		}
		for _, hidden := range []string{outsideVolume, "never-mounted", "/private", "outside-app-1"} {
			if strings.Contains(rec.Body.String(), hidden) {
				t.Fatalf("returned third-party detail or unmounted declaration: %s", rec.Body.String())
			}
		}
		out := map[string]volumeResponse{}
		for _, v := range resp.Data {
			out[v.Name] = v
		}
		if out[sharedVolume].ID == "" || out[externalVolume].ID == "" {
			t.Fatalf("missing volume IDs: %s", rec.Body.String())
		}
		return out
	}
	deleteVolume := func(id string, status int, code string) volumeResponse {
		t.Helper()
		rec := doJSONRequest(t, e.handler, http.MethodDelete, base+"/"+id, m4TestMasterKey, "")
		if status != http.StatusOK {
			decodeAPIError(t, rec, status, code)
			return volumeResponse{}
		}
		assertJSONContentType(t, rec)
		var resp struct{ Data volumeResponse }
		if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Data.ID != id {
			t.Fatalf("DELETE = %d %s, want volume %s", rec.Code, rec.Body.String(), id)
		}
		return resp.Data
	}
	checkUses := func(v volumeResponse, writerCurrent, readerCurrent bool) {
		t.Helper()
		if len(v.Mounts) != 2 {
			t.Fatalf("volume %s: want writer and reader histories; got %+v", v.ID, v.Mounts)
		}
		for id, current := range map[string]bool{writer: writerCurrent, reader: readerCurrent} {
			found := false
			for _, u := range v.Mounts {
				if u.WorkloadID == id && u.Destination == "/data" && u.ReadOnly == (id == reader) && u.Current == current {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing use for %s current=%t: %+v", id, current, v.Mounts)
			}
		}
	}
	checkUses(list(false)[sharedVolume], true, true) // sampling comes from deploy, not just explicit refresh
	// A matching project label without a matching successful deploy model
	// must not let an unrelated container introduce another volume.
	engine.engineMu.Lock()
	impostor := newVolumeContainer("label-only", "running", volumeMount{"volume", outsideVolume, "/unrelated", true})
	impostor.Config.Labels["com.docker.compose.project"] = "stackpier-reader"
	engine.containers["label-only"] = impostor
	// Copy *all* immutable source labels from the real deployed container.
	// Labels corroborate a deploy-time sample; they cannot enroll a new ID on refresh.
	copied := newVolumeContainer("copied", "exited", volumeMount{"volume", "copied-only", "/copy", true})
	copied.Config.Labels = engine.containers["stackpier-reader"].Config.Labels
	engine.containers["copied"] = copied
	engine.volumes["copied-only"] = true
	engine.engineMu.Unlock()
	vols := list(true)
	engine.engineMu.Lock()
	delete(engine.containers, "label-only")
	delete(engine.containers, "copied")
	engine.engineMu.Unlock()
	shared, external := vols[sharedVolume], vols[externalVolume]
	checkUses(shared, true, true)
	action(reader, task.ActionStop)
	action(writer, task.ActionRemove)
	shared = list(true)[sharedVolume]
	checkUses(shared, false, true)
	if shared.State != "in_use" {
		t.Fatalf("stopped, read-only user must keep the volume in use: %+v", shared)
	}
	deleteVolume(shared.ID, 409, apperr.CodeConflict) // the remaining user is stopped and mounted read-only
	action(reader, task.ActionRemove)
	shared = list(false)[sharedVolume] // remove must publish its post-down state without an explicit refresh
	checkUses(shared, false, false)
	if shared.State != "unused" {
		t.Fatalf("ordinary removes did not retain an idle volume: %+v", shared)
	}
	deleteVolume(external.ID, 409, apperr.CodeConflict)
	deleteVolume(outsideVolume, 404, apperr.CodeNotFound)

	// Cached 'unused' is not authority: a third-party stopped backup
	// container acquired a read-only mount after the last complete snapshot.
	engine.engineMu.Lock()
	engine.containers["outside"].Mounts = append(engine.containers["outside"].Mounts, volumeMount{"volume", sharedVolume, "/private-archive", false})
	engine.engineMu.Unlock()
	deleteVolume(shared.ID, 409, apperr.CodeConflict)
	shared = list(false)[sharedVolume] // no third-party identity or additional volume
	if shared.LastDeleteResult != "in_use" {
		t.Fatalf("missing fresh occupancy result: %+v", shared)
	}
	engine.engineMu.Lock()
	engine.containers["outside"].Mounts = engine.containers["outside"].Mounts[:1]
	engine.engineMu.Unlock()
	shared = list(true)[sharedVolume]
	if shared.State != "unused" {
		t.Fatalf("expected complete idle scan, got %+v", shared)
	}
	lastComplete := shared.LastCheckedAt
	engine.engineMu.Lock()
	engine.offline = true
	engine.engineMu.Unlock()
	deleteVolume(shared.ID, 422, apperr.CodeDockerUnavailable)
	shared = list(false)[sharedVolume]
	if shared.State != "unknown" || shared.LastDeleteResult != "unknown" || lastComplete == "" || shared.LastCheckedAt != lastComplete {
		t.Fatalf("failed recheck must invalidate idle status but retain the last complete check: %+v", shared)
	}
	engine.engineMu.Lock()
	if len(engine.deletes) != 0 || !engine.volumes[sharedVolume] {
		t.Errorf("unsafe delete before fresh successful recheck: %v", engine.deletes)
	}
	engine.offline = false
	engine.engineMu.Unlock()
	// A matching name on a replacement Engine is not the recorded target.
	engine.configureServer(s.ID, m4ServerConfig{engineID: "-replacement"})
	deleteVolume(shared.ID, 422, apperr.CodeDockerUnavailable)
	engine.configureServer(s.ID, m4ServerConfig{})
	engine.engineMu.Lock()
	if len(engine.deletes) != 0 {
		t.Errorf("wrong Engine received a delete: %v", engine.deletes)
	}
	engine.busyAtDelete = true
	engine.engineMu.Unlock()
	list(true)
	deleteVolume(shared.ID, 409, apperr.CodeConflict) // Engine veto after a successful recheck
	if v := list(false)[sharedVolume]; v.LastDeleteResult != "in_use" {
		t.Fatalf("lost Engine rejection: %+v", v)
	}
	engine.engineMu.Lock()
	if !slices.Equal(engine.deletes, []string{sharedVolume}) || !engine.volumes[sharedVolume] {
		t.Errorf("Engine veto bypassed: %v", engine.deletes)
	}
	engine.busyAtDelete = false
	engine.engineMu.Unlock()
	removed := deleteVolume(shared.ID, 200, "")
	if removed.State != "absent" || removed.LastDeleteResult != "deleted" || removed.LastDeleteAt == "" {
		t.Fatalf("successful DELETE returned %+v", removed)
	}
	persisted := list(true)[sharedVolume] // a later absence observation must not overwrite the receipt
	if persisted.ID != shared.ID || persisted.State != removed.State || persisted.LastDeleteResult != removed.LastDeleteResult {
		t.Fatalf("manual delete result not persisted: %+v", persisted)
	}
	checkUses(persisted, false, false)
	engine.engineMu.Lock()
	defer engine.engineMu.Unlock()
	if !slices.Equal(engine.deletes, []string{sharedVolume, sharedVolume}) || engine.volumes[sharedVolume] || !engine.volumes[externalVolume] || !engine.volumes[outsideVolume] {
		t.Fatalf("wrong Engine effects: deletes=%v remaining=%v", engine.deletes, engine.volumes)
	}
}

// Even a successful CLI preflight is not proof of which Engine serves a
// subsequent mutation on that socket. Verify the final connection through
// the public API, independently of the shared-mount lifecycle scenario.
func TestAT11_DockerVolumeMutationConnection(t *testing.T) {
	e, engine := newVolumeAPI(t)
	s := e.createServer(t, "socket-swap", "socket.invalid", "root", false)
	e.probeServerOK(t, s.ID)
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"writer","name":"Writer","type":"docker_compose","spec_json":{"compose_yaml":%q}}`, s.ID, volumeCompose("stackpier-writer")))
	for _, act := range []string{task.ActionDeploy, task.ActionRemove} {
		e.waitTask(t, e.enqueueAction(t, w.ID, act, "").ID, task.StatusSucceeded)
	}
	rec := doJSONRequest(t, e.handler, http.MethodGet, base, m4TestMasterKey, "")
	var volumes struct{ Data []volumeResponse }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &volumes) != nil {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var id string
	for _, v := range volumes.Data {
		if v.Name == sharedVolume && v.State == "unused" {
			id = v.ID
		}
	}
	if id == "" {
		t.Fatalf("no idle managed volume after remove: %s", rec.Body.String())
	}
	engine.engineMu.Lock()
	checks := engine.infoChecks
	engine.streamID = "replacement-after-probe"
	engine.engineMu.Unlock()
	rec = doJSONRequest(t, e.handler, http.MethodDelete, base+"/"+id, m4TestMasterKey, "")
	decodeAPIError(t, rec, http.StatusUnprocessableEntity, apperr.CodeDockerUnavailable)
	engine.engineMu.Lock()
	if engine.infoChecks != checks+1 || len(engine.deletes) != 0 || !engine.volumes[sharedVolume] {
		t.Errorf("Engine switch: identity checks=%d deletes=%v remaining=%v", engine.infoChecks-checks, engine.deletes, engine.volumes)
	}
	engine.streamID = "fixture"
	engine.engineMu.Unlock()
	// Only a new administrator request is allowed to retry. This time the
	// verified Engine acknowledges an exact, non-forced DELETE with 204.
	rec = doJSONRequest(t, e.handler, http.MethodDelete, base+"/"+id, m4TestMasterKey, "")
	var removed struct{ Data volumeResponse }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &removed) != nil || removed.Data.ID != id || removed.Data.State != "absent" || removed.Data.LastDeleteResult != "deleted" {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body.String())
	}
	engine.engineMu.Lock()
	defer engine.engineMu.Unlock()
	if engine.infoChecks != checks+2 || !slices.Equal(engine.deletes, []string{sharedVolume}) || engine.volumes[sharedVolume] {
		t.Fatalf("retry: identity checks=%d deletes=%v remaining=%v", engine.infoChecks-checks, engine.deletes, engine.volumes)
	}
}

func TestAT11_DockerVolumeHTTPRoutes(t *testing.T) {
	e := setupM4APIEnv(t)
	s := e.createServer(t, "inventory", "inventory.invalid", "root", false)
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	// Do not silently perform a different operation when the request claims a
	// force flag, a user-supplied Docker target or a batch of volumes.
	for _, ep := range []struct{ method, path, body string }{
		{http.MethodDelete, base + "/outside-volume?force=true", ""},
		{http.MethodPost, base + "/refresh", `{"endpoint":"unix:///other.sock"}`},
		{http.MethodDelete, base + "/outside-volume", `{"volume_ids":["a","b"]}`},
	} {
		t.Run("reject options "+ep.method, func(t *testing.T) {
			rec := doJSONRequest(t, e.handler, ep.method, ep.path, m4TestMasterKey, ep.body)
			decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, base},
		{http.MethodPost, base + "/refresh"},
		{http.MethodDelete, base + "/outside-volume"},
	} {
		t.Run(ep.method, func(t *testing.T) {
			before := e.host.execCount()
			rec := doJSONRequest(t, e.handler, ep.method, ep.path, "", "")
			decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)
			missing := strings.Replace(ep.path, s.ID, "unknown-server", 1)
			rec = doJSONRequest(t, e.handler, ep.method, missing, m4TestMasterKey, "")
			decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
			rec = doJSONRequest(t, e.handler, ep.method, ep.path, m4TestMasterKey, "")
			if ep.method == http.MethodDelete {
				decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
			} else {
				assertJSONContentType(t, rec)
				var resp struct {
					Data []json.RawMessage    `json:"data"`
					Meta struct{ Total *int } `json:"meta"`
				}
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Data == nil || len(resp.Data) != 0 || resp.Meta.Total == nil || *resp.Meta.Total != 0 {
					t.Fatalf("%s %s = %d %s, want empty list with meta.total=0", ep.method, ep.path, rec.Code, rec.Body.String())
				}
			}
			if e.host.execCount() != before {
				t.Fatal("endpoint contacted an Engine without any project or volume history")
			}
		})
	}
}
