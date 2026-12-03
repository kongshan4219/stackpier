package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
)

// The wire representation is intentionally separate from the store model so a
// missing field or accidental JSON tag change fails at the API boundary.
type volumeResponse struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	State            string    `json:"state"`
	FirstSeenAt      time.Time `json:"first_seen_at"`
	LastSeenAt       time.Time `json:"last_seen_at"`
	Managed          bool      `json:"managed"`
	External         bool      `json:"external"`
	LastCheckedState string    `json:"last_checked_state"`
	LastCheckedAt    string    `json:"last_checked_at"`
	LastDeleteResult string    `json:"last_delete_result"`
	LastDeleteAt     string    `json:"last_delete_at"`
	Mounts           []struct {
		WorkloadID  string    `json:"workload_id"`
		ContainerID string    `json:"container_id"`
		FirstSeenAt time.Time `json:"first_seen_at"`
		LastSeenAt  time.Time `json:"last_seen_at"`
		Destination string    `json:"destination"`
		ReadOnly    bool      `json:"read_only"`
		Current     bool      `json:"current"`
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
		return deployVolumeWorkload(t, e, s.ID, slug, volumeCompose("stackpier-"+slug))
	}
	writer, reader := deploy("writer"), deploy("reader")
	list := func(refresh bool) map[string]volumeResponse {
		t.Helper()
		vs := readVolumeInventory(t, e, engine, base, refresh)
		if len(vs) != 2 || vs[sharedVolume].ID == "" || vs[externalVolume].ID == "" {
			t.Fatalf("want only the two actual project volumes, got %+v", vs)
		}
		return vs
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
	engine.engineMu.Lock()
	containerIDs := map[string]string{writer: engine.containers["stackpier-writer"].ID, reader: engine.containers["stackpier-reader"].ID}
	engine.engineMu.Unlock()
	if containerIDs[writer] == "" || containerIDs[reader] == "" || containerIDs[writer] == containerIDs[reader] {
		t.Fatal("expected distinct writer and reader containers")
	}
	checkUses := func(v volumeResponse, writerCurrent, readerCurrent bool) {
		t.Helper()
		if len(v.Mounts) != 2 {
			t.Fatalf("volume %s: want writer and reader histories; got %+v", v.ID, v.Mounts)
		}
		var first, last time.Time
		for id, current := range map[string]bool{writer: writerCurrent, reader: readerCurrent} {
			found := false
			for _, u := range v.Mounts {
				if u.WorkloadID == id && u.ContainerID == containerIDs[id] && u.Destination == "/data" && u.ReadOnly == (id == reader) && u.Current == current {
					if u.FirstSeenAt.IsZero() || u.LastSeenAt.Before(u.FirstSeenAt) {
						t.Fatalf("invalid observation interval: %+v", u)
					}
					if first.IsZero() || u.FirstSeenAt.Before(first) {
						first = u.FirstSeenAt
					}
					if u.LastSeenAt.After(last) {
						last = u.LastSeenAt
					}
					found = true
				}
			}
			if !found {
				t.Fatalf("missing use for %s current=%t: %+v", id, current, v.Mounts)
			}
		}
		if !v.FirstSeenAt.Equal(first) || !v.LastSeenAt.Equal(last) {
			t.Fatalf("shared volume observation interval differs from its actual mounts: %+v", v)
		}
	}
	deployed := list(false)[sharedVolume]
	checkUses(deployed, true, true) // sampling comes from deploy, not just explicit refresh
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
	for _, before := range deployed.Mounts {
		for _, after := range shared.Mounts {
			if before.ContainerID == after.ContainerID && (!before.FirstSeenAt.Equal(after.FirstSeenAt) || !after.LastSeenAt.After(before.LastSeenAt)) {
				t.Fatalf("refresh must preserve first and advance last observation: before=%+v after=%+v", before, after)
			}
		}
	}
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
	for _, ep := range []struct{ method, path string }{{http.MethodPost, base + "/refresh"}, {http.MethodDelete, base + "/" + shared.ID}} {
		t.Run("SSH failure on "+ep.method, func(t *testing.T) {
			// Each failure must invalidate a complete, idle observation on its own.
			idle := readVolumeInventory(t, e, engine, base, true)[sharedVolume]
			if idle.State != "unused" || idle.LastCheckedState != "unused" || idle.LastCheckedAt == "" {
				t.Fatalf("expected complete idle scan, got %+v", idle)
			}
			engine.engineMu.Lock()
			engine.offline = true
			engine.engineMu.Unlock()
			t.Cleanup(func() {
				engine.engineMu.Lock()
				defer engine.engineMu.Unlock()
				engine.offline = false
			})
			rec := doJSONRequest(t, e.handler, ep.method, ep.path, m4TestMasterKey, "")
			decodeAPIError(t, rec, http.StatusBadGateway, apperr.CodeSSHConnectFailed)
			if strings.Contains(rec.Body.String(), "offline test engine") {
				t.Error("response contains raw SSH diagnostic")
			}
			v := readVolumeInventory(t, e, engine, base, false)[sharedVolume]
			wantReceipt := idle.LastDeleteResult
			if ep.method == http.MethodDelete {
				wantReceipt = "unknown"
			}
			if v.State != "unknown" || v.LastDeleteResult != wantReceipt || v.LastCheckedState != idle.LastCheckedState || v.LastCheckedAt != idle.LastCheckedAt {
				t.Errorf("after SSH failure: before=%+v after=%+v", idle, v)
			}
		})
	}
	engine.engineMu.Lock()
	if len(engine.deletes) != 0 || !engine.volumes[sharedVolume] {
		t.Errorf("unsafe delete before fresh successful recheck: %v", engine.deletes)
	}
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
	if got := list(false)[sharedVolume]; !reflect.DeepEqual(got, removed) {
		t.Fatalf("immediate GET differs from DELETE: GET=%+v DELETE=%+v", got, removed)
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
	var idle volumeResponse
	for _, v := range volumes.Data {
		if v.Name == sharedVolume && v.State == "unused" {
			idle = v
		}
	}
	id := idle.ID
	if id == "" || idle.LastCheckedState != "unused" || idle.LastCheckedAt == "" {
		t.Fatalf("no idle managed volume after remove: %s", rec.Body.String())
	}
	engine.engineMu.Lock()
	engine.streamID = "replacement-after-probe"
	engine.engineMu.Unlock()
	assertUnknown := func(wantResult string) {
		t.Helper()
		got := readVolumeInventory(t, e, engine, base, false)[sharedVolume]
		if got.State != "unknown" || got.LastDeleteResult != wantResult || got.LastCheckedState != idle.LastCheckedState || got.LastCheckedAt != idle.LastCheckedAt || !reflect.DeepEqual(got.Mounts, idle.Mounts) {
			t.Fatalf("Engine change overwrote last complete observation: before=%+v after=%+v", idle, got)
		}
	}
	rec = doJSONRequest(t, e.handler, http.MethodPost, base+"/refresh", m4TestMasterKey, "")
	decodeAPIError(t, rec, http.StatusUnprocessableEntity, apperr.CodeDockerUnavailable)
	assertUnknown("")
	engine.engineMu.Lock()
	checks := engine.infoChecks
	engine.engineMu.Unlock()
	rec = doJSONRequest(t, e.handler, http.MethodDelete, base+"/"+id, m4TestMasterKey, "")
	decodeAPIError(t, rec, http.StatusUnprocessableEntity, apperr.CodeDockerUnavailable)
	assertUnknown("unknown")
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

func TestAT11_DockerVolumeBusyPrecedence(t *testing.T) {
	e, engine := newVolumeAPI(t)
	s := e.createServer(t, "busy", "busy.invalid", "root", false)
	e.probeServerOK(t, s.ID)
	w := deployVolumeWorkload(t, e, s.ID, "writer", volumeCompose("stackpier-writer"))
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	vs := readVolumeInventory(t, e, engine, base, false)
	if _, err := e.db.Exec(`INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES('inflight',?,?,'remove','running','now')`, s.ID, w); err != nil {
		t.Fatal(err)
	}
	before := engine.remoteCalls()
	for _, name := range []string{sharedVolume, externalVolume} {
		rec := doJSONRequest(t, e.handler, http.MethodDelete, base+"/"+vs[name].ID, m4TestMasterKey, "")
		details := decodeAPIError(t, rec, http.StatusConflict, apperr.CodeConflict)
		if details["reason"] != "workload_busy" {
			t.Errorf("busy DELETE %s: reason=%v", name, details["reason"])
		}
	}
	rec := doJSONRequest(t, e.handler, http.MethodDelete, base+"/missing-id", m4TestMasterKey, "")
	decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
	if engine.remoteCalls() != before {
		t.Fatal("busy or out-of-scope DELETE contacted the Engine")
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
