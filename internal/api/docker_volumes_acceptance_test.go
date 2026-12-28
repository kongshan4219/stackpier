package api_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
)

func deployVolumeWorkload(t *testing.T, e *m4APIEnv, serverID, slug, model string) string {
	t.Helper()
	w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":%q,"name":%q,"type":"docker_compose","spec_json":{"compose_yaml":%q}}`, serverID, slug, slug, model))
	e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)
	return w.ID
}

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

			// The retired volume still exists on the Engine after detaching.
			engine.engineMu.Lock()
			engine.volumes[retired] = true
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
			c := engine.containers[project]
			c.Mounts = append(c.Mounts, volumeMount{"volume", anon, "/scratch", true})
			engine.volumes[anon] = true
			engine.engineMu.Unlock()

			e.waitTask(t, e.enqueueAction(t, w, task.ActionRemove, tc.body).ID, task.StatusSucceeded)

			rec = doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+w, m4TestMasterKey, "")
			decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
			if _, ok := engine.installedFile(s.ID, control); ok {
				t.Fatalf("workload control file survived remove: %s", control)
			}
			engine.engineMu.Lock()
			defer engine.engineMu.Unlock()
			if len(engine.deletes) != 0 {
				t.Fatalf("unexpected volume removal attempts: %v", engine.deletes)
			}
			if engine.containers[project] != nil || engine.containers["outside"] == nil || !engine.volumes[outsideVolume] {
				t.Fatal("remove did not isolate project resources")
			}
			for _, name := range []string{sharedVolume, retired, externalVolume, anon} {
				if !engine.volumes[name] {
					t.Errorf("remove deleted volume %s", name)
				}
			}
		})
	}
}
