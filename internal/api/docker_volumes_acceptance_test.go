package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
)

// GET is the persisted SQLite view; never let a refresh repair it before
// comparing it with the receipt from a mutation.
func readVolumeInventory(t *testing.T, e *m4APIEnv, engine *volumeEngine, base string, refresh bool) map[string]volumeResponse {
	t.Helper()
	method, url := http.MethodGet, base
	if refresh {
		method, url = http.MethodPost, base+"/refresh"
	}
	before := engine.remoteCalls()
	rec := doJSONRequest(t, e.handler, method, url, m4TestMasterKey, "")
	if !refresh && engine.remoteCalls() != before {
		t.Fatal("GET contacted the Engine instead of reading persisted inventory")
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data []volumeResponse
		Meta struct{ Total *int }
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Data == nil || resp.Meta.Total == nil || *resp.Meta.Total != len(resp.Data) {
		t.Fatalf("%s %s = %d %s; want inventory and matching meta.total", method, url, rec.Code, rec.Body.String())
	}
	for _, hidden := range []string{outsideVolume, "never-mounted", "/private", "outside-app-1"} {
		if strings.Contains(rec.Body.String(), hidden) {
			t.Fatalf("returned third-party detail or unmounted declaration: %s", rec.Body.String())
		}
	}
	out := map[string]volumeResponse{}
	for _, v := range resp.Data {
		if v.ID == "" || v.Name == "" || out[v.Name].ID != "" {
			t.Fatalf("missing ID/name or duplicate volume: %+v", v)
		}
		out[v.Name] = v
	}
	return out
}

func deployVolumeWorkload(t *testing.T, e *m4APIEnv, serverID, slug, model string) string {
	t.Helper()
	w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":%q,"name":%q,"type":"docker_compose","spec_json":{"compose_yaml":%q}}`, serverID, slug, slug, model))
	e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)
	return w.ID
}

func TestAT11_DockerVolumeRequestScope(t *testing.T) {
	e, engine := newVolumeAPI(t)
	// Both servers have a successful deployment and an idle, eligible record
	// for the very same name. Neither an invalid ID nor an empty server would
	// exercise accidental lookup by name or unscoped lookup by record ID.
	type scope struct{ base, id string }
	seed := func(slug string) scope {
		t.Helper()
		s := e.createServer(t, slug, slug+".invalid", "root", false)
		engine.configureServer(s.ID, m4ServerConfig{engineID: "-" + slug})
		engine.engineMu.Lock()
		engine.streamID = "fixture-" + slug // same identity on the bound stream as on this seed's probe
		engine.engineMu.Unlock()
		e.probeServerOK(t, s.ID)
		id := deployVolumeWorkload(t, e, s.ID, slug, volumeCompose("stackpier-"+slug))
		e.waitTask(t, e.enqueueAction(t, id, task.ActionRemove, "").ID, task.StatusSucceeded)
		base := "/api/v1/servers/" + s.ID + "/docker-volumes"
		v := readVolumeInventory(t, e, engine, base, false)[sharedVolume]
		if v.ID == "" || v.State != "unused" || !v.Managed || v.External || len(v.Mounts) != 1 || v.Mounts[0].WorkloadID != id {
			t.Fatalf("%s lacks its own idle managed record: %+v", slug, v)
		}
		return scope{base, v.ID}
	}
	a, b := seed("alpha"), seed("beta")
	if a.id == b.id {
		t.Fatalf("same volume ID on different servers: %s", a.id)
	}
	for _, ep := range []struct{ method, path string }{{http.MethodGet, a.base}, {http.MethodPost, a.base + "/refresh"}, {http.MethodDelete, a.base + "/" + a.id}} {
		t.Run("auth/"+ep.method, func(t *testing.T) {
			for _, token := range []string{"", "wrong-at11-token"} {
				before := engine.remoteCalls()
				rec := doJSONRequest(t, e.handler, ep.method, ep.path, token, "")
				decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)
				if engine.remoteCalls() != before {
					t.Fatalf("unauthorized %s %s contacted remote", ep.method, ep.path)
				}
			}
		})
	}
	for _, path := range []string{a.base + "/" + b.id, b.base + "/" + a.id, a.base + "/" + sharedVolume} {
		before := engine.remoteCalls()
		rec := doJSONRequest(t, e.handler, http.MethodDelete, path, m4TestMasterKey, "")
		decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
		if engine.remoteCalls() != before {
			t.Fatalf("DELETE %s: wrong target reached remote", path)
		}
	}
}

// Distinguish a server already marked offline from one whose SSH probe fails:
// a stale but otherwise eligible idle volume must not even reach the Engine.
func TestAT11_OfflineServerRetainsIdleVolume(t *testing.T) {
	e, engine := newVolumeAPI(t)
	s := e.createServer(t, "offline", "offline.invalid", "root", false)
	e.probeServerOK(t, s.ID)
	w := deployVolumeWorkload(t, e, s.ID, "writer", volumeCompose("stackpier-writer"))
	e.waitTask(t, e.enqueueAction(t, w, task.ActionRemove, "").ID, task.StatusSucceeded)
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	idle := readVolumeInventory(t, e, engine, base, true)[sharedVolume]
	if !idle.Managed || idle.State != "unused" || idle.LastCheckedState != "unused" || idle.LastCheckedAt == "" {
		t.Fatalf("expected an eligible idle volume before disconnection: %+v", idle)
	}
	if _, err := e.db.Exec(`UPDATE servers SET status='offline' WHERE id=?`, s.ID); err != nil {
		t.Fatal(err)
	}
	before := engine.remoteCalls()
	checkUnknown := func(wantDeleteResult string) {
		t.Helper()
		v := readVolumeInventory(t, e, engine, base, false)[sharedVolume]
		if v.State != "unknown" || v.LastCheckedAt != idle.LastCheckedAt || v.LastCheckedState != idle.LastCheckedState || !reflect.DeepEqual(v.Mounts, idle.Mounts) || v.LastDeleteResult != wantDeleteResult {
			t.Fatalf("invalid offline inventory: before=%+v after=%+v", idle, v)
		}
	}
	checkUnknown("")
	for _, op := range []struct{ method, path, receipt string }{
		{http.MethodPost, base + "/refresh", ""},
		{http.MethodDelete, base + "/" + idle.ID, "unknown"},
	} {
		rec := doJSONRequest(t, e.handler, op.method, op.path, m4TestMasterKey, "")
		if details := decodeAPIError(t, rec, http.StatusConflict, apperr.CodeConflict); details["reason"] != "server_offline" {
			t.Fatalf("%s: wrong conflict details: %v", op.method, details)
		}
		checkUnknown(op.receipt)
	}
	if engine.remoteCalls() != before {
		t.Fatal("offline inventory operation contacted the Engine")
	}
	e.probeServerOK(t, s.ID)
	got := readVolumeInventory(t, e, engine, base, true)[sharedVolume]
	if got.ID != idle.ID || got.State != "unused" || got.LastDeleteResult != "unknown" {
		t.Fatalf("reconnection did not recover the retained volume: %+v", got)
	}
}

func TestAT11_DockerVolumeAlreadyAbsentReceipt(t *testing.T) {
	e, engine := newVolumeAPI(t)
	s := e.createServer(t, "disappearance", "disappearance.invalid", "root", false)
	e.probeServerOK(t, s.ID)
	w := deployVolumeWorkload(t, e, s.ID, "writer", volumeCompose("stackpier-writer"))
	e.waitTask(t, e.enqueueAction(t, w, task.ActionRemove, "").ID, task.StatusSucceeded)
	base := "/api/v1/servers/" + s.ID + "/docker-volumes"
	idle := readVolumeInventory(t, e, engine, base, false)[sharedVolume]
	if idle.ID == "" || idle.State != "unused" || idle.LastDeleteResult != "" || len(idle.Mounts) != 1 || idle.Mounts[0].WorkloadID != w || idle.Mounts[0].Current {
		t.Fatalf("missing idle history: %+v", idle)
	}
	engine.engineMu.Lock()
	existed := engine.volumes[sharedVolume]
	delete(engine.volumes, sharedVolume) // a different administrator removed it after the last complete observation
	engine.engineMu.Unlock()
	if !existed {
		t.Fatal("volume already missing before simulated external deletion")
	}
	rec := doJSONRequest(t, e.handler, http.MethodDelete, base+"/"+idle.ID, m4TestMasterKey, "")
	var resp struct{ Data volumeResponse }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Data.ID != idle.ID || resp.Data.State != "absent" || resp.Data.LastDeleteResult != "absent" || !reflect.DeepEqual(resp.Data.Mounts, idle.Mounts) {
		t.Fatalf("DELETE externally removed target: %d %s", rec.Code, rec.Body.String())
	}
	assertWorkloadShanghaiRFC3339(t, "last_delete_at", resp.Data.LastDeleteAt)
	if got := readVolumeInventory(t, e, engine, base, false)[sharedVolume]; !reflect.DeepEqual(got, resp.Data) {
		t.Fatalf("immediate GET differs from DELETE: GET=%+v DELETE=%+v", got, resp.Data)
	}
	engine.engineMu.Lock()
	defer engine.engineMu.Unlock()
	if len(engine.deletes) != 0 || engine.volumes[sharedVolume] || !engine.volumes[externalVolume] || !engine.volumes[outsideVolume] {
		t.Fatalf("external absence: deletes=%v remaining=%v", engine.deletes, engine.volumes)
	}
}

// A real task must use the last successful SQLite bindings (not just a driver's
// in-memory model) to distinguish a retired mount from an unexpected one.
func TestAT11_RedeployRetiresContainerOnlyAfterMountDriftIsResolved(t *testing.T) {
	e, engine := newVolumeAPI(t)
	s := e.createServer(t, "retire", "retire.invalid", "root", false)
	e.probeServerOK(t, s.ID)
	const project = "stackpier-writer"
	// v1 owns a read-write data mount; v2 also keeps the external backup,
	// but retires a third volume. The Engine separately models actual mounts.
	v1 := `{"services":{"app":{"image":"example","volumes":[{"type":"volume","source":"shared","target":"/data"},{"type":"volume","source":"backup","target":"/backup"},{"type":"volume","source":"cache","target":"/cache"}]}},"volumes":{"shared":{"name":"weekly-archive"},"backup":{"name":"existing-archive","external":true},"cache":{"name":"old-cache"}}}`
	w := deployVolumeWorkload(t, e, s.ID, "writer", v1)
	engine.engineMu.Lock()
	old := engine.containers[project]
	old.Mounts = append(old.Mounts, volumeMount{"volume", "old-cache", "/cache", false}) // drift: read-only
	engine.volumes["old-cache"] = true
	engine.engineMu.Unlock()
	v2 := volumeCompose(project)
	rec := doJSONRequest(t, e.handler, http.MethodPatch, workloadsURL+"/"+w, m4TestMasterKey, fmt.Sprintf(`{"spec_json":{"compose_yaml":%q}}`, v2))
	decodeWorkloadData(t, rec, http.StatusOK)
	failed, _ := e.waitTask(t, e.enqueueAction(t, w, task.ActionDeploy, "").ID, task.StatusFailed)
	current := e.getWorkload(t, w)
	if failed.ErrorCode != apperr.CodeValidationError || !strings.Contains(failed.ErrorMessage, "mounts") || current.DeployedRevision != 1 || !current.HasPendingChanges {
		t.Fatalf("unexpected deploy with mount drift: %s/%s, deployed=%d", failed.ErrorCode, failed.ErrorMessage, current.DeployedRevision)
	}
	engine.engineMu.Lock()
	kept := engine.containers[project] == old && old.State.Status == "running" && len(engine.retired) == 0
	old.Mounts[len(old.Mounts)-1].RW = true // actual v1 mounts now match the receipt
	engine.engineMu.Unlock()
	if !kept {
		t.Fatal("drifted container was stopped or retired")
	}
	e.waitTask(t, e.enqueueAction(t, w, task.ActionDeploy, "").ID, task.StatusSucceeded)
	if current := e.getWorkload(t, w); current.DeployedRevision != 2 || current.HasPendingChanges {
		t.Fatalf("retry did not publish v2: revision=%d pending=%t", current.DeployedRevision, current.HasPendingChanges)
	}
	engine.engineMu.Lock()
	defer engine.engineMu.Unlock()
	replacement := engine.containers[project]
	if !slices.Equal(engine.retired, []string{old.ID}) || replacement == nil || replacement.ID == old.ID || replacement.State.Status != "running" || !engine.volumes["old-cache"] || slices.ContainsFunc(replacement.Mounts, func(m volumeMount) bool { return m.Name == "old-cache" }) {
		t.Fatalf("retry must retire only the old ID, detach but preserve its cache: retired=%v replacement=%+v", engine.retired, replacement)
	}
}

func TestAT11_DockerComposeRemoveRetainsRecordOnIncompleteInventory(t *testing.T) {
	for _, fault := range []string{"volume_list_warning", "replacement_engine"} {
		t.Run(fault, func(t *testing.T) {
			e, engine := newVolumeAPI(t)
			s := e.createServer(t, "partial-list", "partial.invalid", "root", false)
			e.probeServerOK(t, s.ID)
			w := deployVolumeWorkload(t, e, s.ID, "writer", volumeCompose("stackpier-writer"))
			const control = "/opt/stackpier/workloads/writer/compose.yaml"
			engine.engineMu.Lock()
			if fault == "volume_list_warning" {
				engine.partialVolumeList = true
			} else {
				engine.swapAfterDown = true
			}
			engine.engineMu.Unlock()
			e.waitTask(t, e.enqueueAction(t, w, task.ActionRemove, "").ID, task.StatusFailed)
			if e.getWorkload(t, w).ID != w {
				t.Fatal("lost workload after incomplete directory check")
			}
			if _, ok := engine.installedFile(s.ID, control); !ok {
				t.Fatal("cleaned directory after incomplete container list")
			}
			engine.engineMu.Lock()
			down := engine.containers["stackpier-writer"] == nil
			engine.partialVolumeList = false
			engine.swapAfterDown = false
			engine.streamID = "fixture"
			engine.engineMu.Unlock()
			if !down {
				t.Fatal("did not reach the post-down directory check")
			}
			e.waitTask(t, e.enqueueAction(t, w, task.ActionRemove, "").ID, task.StatusSucceeded)
			decodeAPIError(t, doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+w, m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)
			if _, ok := engine.installedFile(s.ID, control); ok {
				t.Fatal("retained directory after successful retry")
			}
		})
	}
}

func TestAT11_DockerVolumePreservingRemove(t *testing.T) {
	for _, tc := range []struct{ name, body string }{{"omitted", ""}, {"explicit_false", `{"purge_volumes":false}`}} {
		t.Run(tc.name, func(t *testing.T) {
			e, engine := newVolumeAPI(t)
			s := e.createServer(t, "preserve", "preserve.invalid", "root", false)
			e.probeServerOK(t, s.ID)
			const project = "stackpier-writer"
			const retired = "retired-cache"
			anon := strings.Repeat("a3", 32) // image-created volume: no Compose source/role
			v1 := fmt.Sprintf(`{"services":{"app":{"image":"example","volumes":[{"type":"volume","source":"shared","target":"/data"},{"type":"volume","source":"backup","target":"/backup"},{"type":"volume","source":"old","target":"/old"}]}},"volumes":{"shared":{"name":%q},"backup":{"name":%q,"external":true},"old":{"name":%q}}}`, sharedVolume, externalVolume, retired)
			w := deployVolumeWorkload(t, e, s.ID, "writer", v1)
			base := "/api/v1/servers/" + s.ID + "/docker-volumes"

			// Model the old attachment on the actual enrolled container. Seed
			// only Engine facts, never the platform inventory or its role rows.
			engine.engineMu.Lock()
			c := engine.containers[project]
			c.Mounts = append(c.Mounts, volumeMount{"volume", retired, "/old", true})
			engine.volumes[retired] = true
			engine.engineMu.Unlock()
			old := readVolumeInventory(t, e, engine, base, true)[retired]
			if old.ID == "" || !old.Managed || old.State != "in_use" || len(old.Mounts) != 1 || old.Mounts[0].WorkloadID != w || old.Mounts[0].Destination != "/old" || !old.Mounts[0].Current {
				t.Fatalf("v1 attachment not observed: %+v", old)
			}

			// This tests *remove* after retirement, not Compose's inheritance
			// guard: the old source has independently detached before v2 up.
			engine.engineMu.Lock()
			c.Mounts = slices.DeleteFunc(c.Mounts, func(m volumeMount) bool { return m.Name == retired })
			engine.engineMu.Unlock()
			v2 := volumeCompose(project)
			rec := doJSONRequest(t, e.handler, http.MethodPatch, workloadsURL+"/"+w, m4TestMasterKey, fmt.Sprintf(`{"spec_json":{"compose_yaml":%q}}`, v2))
			decodeWorkloadData(t, rec, http.StatusOK)
			e.waitTask(t, e.enqueueAction(t, w, task.ActionDeploy, "").ID, task.StatusSucceeded)
			if current := e.getWorkload(t, w); current.DeployedRevision != 2 || current.HasPendingChanges {
				t.Fatalf("v2 not deployed: revision=%d pending=%v", current.DeployedRevision, current.HasPendingChanges)
			}
			const control = "/opt/stackpier/workloads/writer/compose.yaml"
			if file, ok := engine.installedFile(s.ID, control); !ok || file.Content != v2 {
				t.Fatalf("missing v2 control file: %s", control)
			}
			engine.engineMu.Lock()
			c = engine.containers[project]
			c.Mounts = append(c.Mounts, volumeMount{"volume", anon, "/scratch", true})
			engine.volumes[anon] = true
			engine.engineMu.Unlock()

			before := readVolumeInventory(t, e, engine, base, true)
			controls := []struct {
				name, dest                 string
				current, managed, external bool
			}{
				{sharedVolume, "/data", true, true, false},
				{retired, "/old", false, true, false},
				{externalVolume, "/backup", true, false, true},
				{anon, "/scratch", true, false, false},
			}
			for _, want := range controls {
				v := before[want.name]
				state := "unused"
				if want.current {
					state = "in_use"
				}
				if v.ID == "" || v.State != state || v.Managed != want.managed || v.External != want.external || len(v.Mounts) != 1 || v.Mounts[0].WorkloadID != w || v.Mounts[0].Destination != want.dest || v.Mounts[0].Current != want.current {
					t.Fatalf("before remove %s: %+v", want.name, v)
				}
			}
			e.waitTask(t, e.enqueueAction(t, w, task.ActionRemove, tc.body).ID, task.StatusSucceeded)
			after := readVolumeInventory(t, e, engine, base, false)
			rec = doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+w, m4TestMasterKey, "")
			decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
			if _, ok := engine.installedFile(s.ID, control); ok {
				t.Fatalf("workload control file survived remove: %s", control)
			}
			engine.engineMu.Lock()
			defer engine.engineMu.Unlock()
			if engine.containers[project] != nil || engine.containers["outside"] == nil || !engine.volumes[outsideVolume] {
				t.Fatal("remove did not isolate project resources")
			}
			for _, want := range controls {
				v, prior := after[want.name], before[want.name]
				if !engine.volumes[want.name] || v.ID != prior.ID || v.State != "unused" || v.LastDeleteResult != "" || v.Managed != prior.Managed || v.External != prior.External || len(v.Mounts) != 1 || v.Mounts[0].Current || v.Mounts[0].WorkloadID != w || v.Mounts[0].ContainerID != prior.Mounts[0].ContainerID || v.Mounts[0].Destination != want.dest {
					t.Errorf("lost volume or history for %s: exists=%v before=%+v after=%+v", want.name, engine.volumes[want.name], prior, v)
				}
			}
		})
	}
}
