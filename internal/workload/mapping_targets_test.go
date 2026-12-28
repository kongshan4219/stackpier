package workload_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type mappingDeleteOpsRemote struct {
	*mappingOpsRemote
	checkStdout string
	checkStderr string
	checkExit   int
	delStdout   string
	delStderr   string
	delExit     int
	delErr      error
	deleteCalls int
}

func newMappingDeleteOpsRemote() *mappingDeleteOpsRemote {
	return &mappingDeleteOpsRemote{mappingOpsRemote: newMappingOpsRemote()}
}

func (r *mappingDeleteOpsRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if strings.Contains(cmd, "sha256sum --") {
		return remote.CommandResult{Stdout: strings.Repeat("a", 64) + "  artifact\n"}, nil
	}
	if strings.Contains(cmd, "STACKPIER_CHECK_MAPPING_TARGET") {
		if r.checkExit != 0 || r.checkStderr != "" {
			return remote.CommandResult{ExitCode: r.checkExit, Stdout: r.checkStdout, Stderr: r.checkStderr}, nil
		}
		out := r.checkStdout
		if out == "" {
			out = "STACKPIER_MAPPING_READY\n"
		}
		return remote.CommandResult{Stdout: out}, nil
	}
	if strings.Contains(cmd, "STACKPIER_DELETE_MAPPING_TARGET") {
		r.deleteCalls++
		if r.delErr != nil {
			return remote.CommandResult{}, r.delErr
		}
		if r.delExit != 0 || r.delStderr != "" {
			return remote.CommandResult{ExitCode: r.delExit, Stdout: r.delStdout, Stderr: r.delStderr}, nil
		}
		out := r.delStdout
		if out == "" {
			out = "STACKPIER_MAPPING_DELETED\n"
		}
		return remote.CommandResult{Stdout: out}, nil
	}
	return r.mappingOpsRemote.Exec(ctx, target, cmd)
}

func newMappingTargetTestEnv(t *testing.T) (*mappingOpsHarness, *mappingDeleteOpsRemote) {
	t.Helper()
	h := newMappingOpsHarness(t, true)
	delRemote := newMappingDeleteOpsRemote()
	// Rebuild ops with delRemote wired into both drivers.
	delRemote.mappingOpsRemote = h.remote
	ops := workload.NewM5FixtureOperations(
		h.svc,
		h.tasks,
		h.servers,
		driver.NewSystemdDriver(delRemote, nil),
		driver.NewDockerComposeDriver(delRemote, nil),
		config.Config{
			DataDir:            h.dataDir,
			MasterKey:          m4MasterKey,
			ProbeTimeoutSec:    5,
			TaskMaxConcurrency: 2,
		},
	)
	ops.SetSourceRoot(h.sourceRoot)
	if err := ops.InitializeHistory(context.Background()); err != nil {
		t.Fatalf("InitializeHistory: %v", err)
	}
	h.tasks.SetRunner(task.RunnerFunc(ops.RunM5Fixture))
	h.ops = ops
	return h, delRemote
}

func TestOperationsM5_MappingTargetsListAndReferenceStates(t *testing.T) {
	t.Parallel()
	h, _ := newMappingTargetTestEnv(t)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	// Empty server returns non-nil empty slice without SSH.
	empty, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil {
		t.Fatalf("ListMappingTargets empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}
	if len(h.remote.commandsFor("srv-1")) != 0 {
		t.Fatalf("ListMappingTargets must not issue SSH commands")
	}

	// Create and deploy two workloads to verify referenced, unreferenced, and detached states.
	writeMappingSource(t, h.sourceRoot, "a.conf", "a")
	writeMappingSource(t, h.sourceRoot, "b.conf", "b")
	w1, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "app-a", Name: "App A", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/a"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"a.conf:config/a.conf"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "app-b", Name: "App B", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/b"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"b.conf:config/b.conf"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	t1, err := h.ops.Enqueue(ctx, w1.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitM4Task(t, h.tasks, t1.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("deploy w1 failed: %s", done.ErrorMessage)
	}
	t2, err := h.ops.Enqueue(ctx, w2.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitM4Task(t, h.tasks, t2.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("deploy w2 failed: %s", done.ErrorMessage)
	}

	// Remove mapping from w1 via PATCH -> unreferenced; force_local delete w2 -> detached.
	if _, err := h.svc.Patch(ctx, w1.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Delete(ctx, w2.ID, true); err != nil {
		t.Fatal(err)
	}

	// Add a third referenced configured_only workload.
	_, err = h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "app-c", Name: "App C", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/c"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"a.conf:config/c.conf"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	h.remote.clearCommands()
	list, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil {
		t.Fatalf("ListMappingTargets: %v", err)
	}
	if len(h.remote.commandsFor("srv-1")) != 0 {
		t.Fatalf("ListMappingTargets issued unexpected SSH commands")
	}
	if len(list) != 3 {
		t.Fatalf("len(list) = %d, want 3", len(list))
	}
	// Sorted by target_path ASC: app-a, app-b, app-c.
	if list[0].ReferenceState != workload.MappingRefStateUnreferenced || list[0].SyncState != workload.MappingSyncStateSynced || list[0].LastSyncedAt == nil {
		t.Fatalf("item[0] = %+v, want unreferenced+synced", list[0])
	}
	if list[1].ReferenceState != workload.MappingRefStateDetached || list[1].SyncState != workload.MappingSyncStateSynced || !list[1].References[0].Detached {
		t.Fatalf("item[1] = %+v, want detached+synced", list[1])
	}
	if list[2].ReferenceState != workload.MappingRefStateReferenced || list[2].SyncState != workload.MappingSyncStateConfiguredOnly || list[2].LastSyncedAt != nil {
		t.Fatalf("item[2] = %+v, want referenced+configured_only with nil LastSyncedAt", list[2])
	}
}

func TestOperationsM5_DeleteMappingTargetRecordAndRemoteEligibility(t *testing.T) {
	t.Parallel()
	h, delRemote := newMappingTargetTestEnv(t)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	seedM4Server(t, h.db, "srv-2", server.StatusOnline)

	writeMappingSource(t, h.sourceRoot, "f.conf", "hello")
	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "app", Name: "App", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/app"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"f.conf:config/f.conf"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListMappingTargets = (%+v, %v)", list, err)
	}
	targetID := list[0].ID
	targetPath := list[0].TargetPath

	assertReason := func(err error, wantStatus int, wantCode, wantReason string) {
		t.Helper()
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("err = %v, want AppError(%d, %s)", err, wantStatus, wantCode)
		}
		if appErr.Status != wantStatus || appErr.Code != wantCode {
			t.Fatalf("AppError = (%d, %s, %s), want (%d, %s)", appErr.Status, appErr.Code, appErr.Message, wantStatus, wantCode)
		}
		if wantReason != "" {
			details, _ := appErr.Details.(map[string]any)
			if details["reason"] != wantReason {
				t.Fatalf("details.reason = %v, want %q (details=%#v)", details["reason"], wantReason, details)
			}
		}
	}

	// 1. Missing or mismatched confirm_target_path -> 400.
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, "")
	assertReason(err, http.StatusBadRequest, apperr.CodeValidationError, "required")
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath+".wrong")
	assertReason(err, http.StatusBadRequest, apperr.CodeValidationError, "confirm_target_path_mismatch")

	// 2. Wrong server -> 404 NOT_FOUND.
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-2", targetID, targetPath)
	assertReason(err, http.StatusNotFound, apperr.CodeNotFound, "")
	err = h.ops.DeleteMappingTargetRecord(ctx, "srv-2", targetID)
	assertReason(err, http.StatusNotFound, apperr.CodeNotFound, "")

	// 3. Referenced target blocks both record delete and remote delete -> 409 mapping_target_in_use.
	err = h.ops.DeleteMappingTargetRecord(ctx, "srv-1", targetID)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "mapping_target_in_use")
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "mapping_target_in_use")

	// 4. Unreference while still configured_only -> remote delete rejected (mapping_target_not_deletable).
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "mapping_target_not_deletable")

	// Re-add mapping and deploy so sync_state becomes synced, then unreference.
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{File: []string{"f.conf:config/f.conf"}}}); err != nil {
		t.Fatal(err)
	}
	td, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitM4Task(t, h.tasks, td.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("deploy failed: %s", done.ErrorMessage)
	}
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}

	// 5. Unknown sync_state -> rejected with mapping_target_not_deletable.
	if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='unknown' WHERE id=?`, targetID); err != nil {
		t.Fatal(err)
	}
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "mapping_target_not_deletable")
	if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='synced' WHERE id=?`, targetID); err != nil {
		t.Fatal(err)
	}

	// 6. Parent/child overlap with another active mapping on same server -> 409 mapping_target_path_conflict.
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{Directory: []string{"dir:config"}}}); err != nil {
		t.Fatal(err)
	}
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "mapping_target_path_conflict")
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}

	// 7. In-flight deploy/remove task on same server -> 409 workload_busy.
	now := clock.FormatRFC3339(clock.Now())
	if _, err := h.db.Exec(`INSERT INTO tasks(id, server_id, workload_id, action, status, payload_json, created_at) VALUES ('tsk-busy', 'srv-1', ?, 'deploy', 'running', '{}', ?)`, w.ID, now); err != nil {
		t.Fatal(err)
	}
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "workload_busy")
	err = h.ops.DeleteMappingTargetRecord(ctx, "srv-1", targetID)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "workload_busy")
	if _, err := h.db.Exec(`DELETE FROM tasks WHERE id='tsk-busy'`); err != nil {
		t.Fatal(err)
	}

	// 8. Offline server blocks remote delete (server_offline) while preserving zero remote calls.
	if _, err := h.db.Exec(`UPDATE servers SET status='offline' WHERE id='srv-1'`); err != nil {
		t.Fatal(err)
	}
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	assertReason(err, http.StatusConflict, apperr.CodeConflict, "server_offline")
	if delRemote.deleteCalls != 0 {
		t.Fatalf("admission rejections must not invoke remote delete, got %d calls", delRemote.deleteCalls)
	}
	if _, err := h.db.Exec(`UPDATE servers SET status='online' WHERE id='srv-1'`); err != nil {
		t.Fatal(err)
	}

	// 9. Remote unknown outcome (transport drop with secret) redacts secret and records last_delete_result=unknown.
	delRemote.delErr = &remote.TimeoutError{Message: "timeout leaked " + m4SSHSecret}
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	if err == nil || strings.Contains(err.Error(), m4SSHSecret) {
		t.Fatalf("expected redacted error, got %v", err)
	}
	afterUnknown, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil {
		t.Fatal(err)
	}
	if findTarget(t, afterUnknown, targetID).LastDeleteResult != workload.MappingDeleteResultUnknown {
		t.Fatalf("expected last_delete_result=unknown, got %+v", findTarget(t, afterUnknown, targetID))
	}

	// 10. Remote absent returns 200 record with last_delete_result=absent.
	delRemote.delErr = nil
	delRemote.checkStdout = "STACKPIER_MAPPING_ABSENT\n"
	gotAbsent, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	if err != nil {
		t.Fatalf("DeleteMappingTargetRemote(absent): %v", err)
	}
	if gotAbsent.LastDeleteResult != workload.MappingDeleteResultAbsent || gotAbsent.LastDeleteAt == nil {
		t.Fatalf("gotAbsent = %+v, want last_delete_result=absent with timestamp", gotAbsent)
	}

	// Reappearing content has no deletion authorization until another confirmed sync.
	delRemote.checkStdout = ""
	assertSpent := func() {
		t.Helper()
		before := delRemote.deleteCalls
		_, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
		assertReason(err, http.StatusConflict, apperr.CodeConflict, "mapping_target_not_deletable")
		if delRemote.deleteCalls != before {
			t.Fatal("issued delete for reappearing content")
		}
	}
	assertSpent()
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{File: []string{"f.conf:config/f.conf"}}}); err != nil {
		t.Fatal(err)
	}
	runMappingAction(t, h, w.ID, task.ActionDeploy)
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}

	// 11. The newly synced content can be deleted once.
	gotDeleted, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", targetID, targetPath)
	if err != nil {
		t.Fatalf("DeleteMappingTargetRemote(deleted): %v", err)
	}
	if gotDeleted.LastDeleteResult != workload.MappingDeleteResultDeleted || gotDeleted.LastDeleteAt == nil {
		t.Fatalf("gotDeleted = %+v, want last_delete_result=deleted with timestamp", gotDeleted)
	}

	assertSpent()

	// 12. Offline server still allows DeleteMappingTargetRecord (local only, zero SSH).
	if _, err := h.db.Exec(`UPDATE servers SET status='offline' WHERE id='srv-1'`); err != nil {
		t.Fatal(err)
	}
	callsBefore := delRemote.deleteCalls
	if err := h.ops.DeleteMappingTargetRecord(ctx, "srv-1", targetID); err != nil {
		t.Fatalf("DeleteMappingTargetRecord on offline server: %v", err)
	}
	if delRemote.deleteCalls != callsBefore {
		t.Fatalf("DeleteMappingTargetRecord must not call remote delete")
	}
	afterDel, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range afterDel {
		if item.ID == targetID {
			t.Fatalf("expected record %s to be deleted locally", targetID)
		}
	}
}

func TestOperationsM5_DeleteMappingTargetRemote_ComposeEngineConflictBlocksDelete(t *testing.T) {
	t.Parallel()
	h, delRemote := newMappingTargetTestEnv(t)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	// Seed a bound Docker Compose workload on srv-1 so CheckPathsNotOccupiedByEngine is invoked.
	now := clock.FormatRFC3339(clock.Now())
	if _, err := h.db.Exec(`
		INSERT INTO workloads (
			id, server_id, slug, name, description, type, spec_json, env_json, data_mappings_json,
			config_revision, deployed_revision, desired_state, observed_state,
			remote_touched, compose_endpoint, compose_engine_id, created_at, updated_at
		) VALUES (
			'wl-compose', 'srv-1', 'c1', 'C1', '', 'docker_compose',
			'{"compose_yaml":"services:{web:{image:nginx}}"}', '{}', '{}',
			1, 1, 'running', 'running',
			1, 'unix:///run/engine.sock', 'fixture', ?, ?
		)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`
		INSERT INTO workload_mapping_targets (
			id, server_id, target_path, kind, workload_slug,
			sync_state, first_seen_at, last_synced_at, last_delete_result, last_delete_at
		) VALUES ('mt-compose-1', 'srv-1', '/opt/stackpier/workloads/old/config/app.toml', 'file', 'old', 'synced', ?, ?, '', NULL)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`
		INSERT INTO workload_mapping_refs (
			target_id, workload_id, workload_slug, workload_name, raw_mapping, active, detached, updated_at
		) VALUES ('mt-compose-1', 'wl-old', 'old', 'Old', 'app.toml:config/app.toml', 0, 0, ?)
	`, now); err != nil {
		t.Fatal(err)
	}

	// 1. Local Docker volume bind device points at the target path -> 409 conflict (mapping_target_occupied), no delete command.
	h.remote.mu.Lock()
	h.remote.volumeBindDevices = map[string]string{"vol-bind": "/opt/stackpier/workloads/old/config/app.toml"}
	h.remote.mu.Unlock()
	_, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "mt-compose-1", "/opt/stackpier/workloads/old/config/app.toml")
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 CONFLICT when Docker volume occupies target, got %v", err)
	}
	if details, _ := appErr.Details.(map[string]any); details["reason"] != "mapping_target_occupied" {
		t.Fatalf("details.reason = %v, want mapping_target_occupied", details["reason"])
	}
	if delRemote.deleteCalls != 0 {
		t.Fatalf("remote delete must not execute when target is occupied, got %d calls", delRemote.deleteCalls)
	}
	list, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := findTarget(t, list, "mt-compose-1"); got.LastDeleteResult != workload.MappingDeleteResultConflict || got.LastDeleteAt == nil {
		t.Fatalf("expected last_delete_result=conflict persisted, got %+v", got)
	}

	// 2. Engine identity mismatch during duplex check -> 409 conflict (mapping_target_check_unconfirmed), no delete command.
	h.remote.mu.Lock()
	h.remote.volumeBindDevices = nil
	h.remote.engineStreamID = "different-engine"
	h.remote.mu.Unlock()
	_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "mt-compose-1", "/opt/stackpier/workloads/old/config/app.toml")
	appErr = nil
	if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 CONFLICT when Engine identity mismatches, got %v", err)
	}
	if details, _ := appErr.Details.(map[string]any); details["reason"] != "mapping_target_check_unconfirmed" {
		t.Fatalf("details.reason = %v, want mapping_target_check_unconfirmed", details["reason"])
	}
	if delRemote.deleteCalls != 0 {
		t.Fatalf("remote delete must not execute when Engine cannot be confirmed, got %d calls", delRemote.deleteCalls)
	}

	// 3. Matching Engine with no occupancy allows deletion and records last_delete_result=deleted.
	h.remote.mu.Lock()
	h.remote.engineStreamID = "fixture"
	h.remote.mu.Unlock()
	gotDeleted, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "mt-compose-1", "/opt/stackpier/workloads/old/config/app.toml")
	if err != nil {
		t.Fatalf("expected delete to succeed when Engine confirms idle, got %v", err)
	}
	if gotDeleted.LastDeleteResult != workload.MappingDeleteResultDeleted || delRemote.deleteCalls != 1 {
		t.Fatalf("gotDeleted=%+v deleteCalls=%d, want deleted & 1", gotDeleted, delRemote.deleteCalls)
	}
}

func runMappingAction(t *testing.T, h *mappingOpsHarness, id, action string) {
	t.Helper()
	queued, err := h.ops.Enqueue(t.Context(), id, action, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitM4Task(t, h.tasks, queued.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("%s failed: %s", action, done.ErrorMessage)
	}
}

func TestMappingDeleteProtectsBinaryPublicationAndDesiredConfig(t *testing.T) {
	h, r := newMappingTargetTestEnv(t)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	seedArtifact(t, h.db, "art")
	if _, err := h.db.Exec(`UPDATE artifacts SET sha256=? WHERE id='art'`, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	writeMappingSource(t, h.dataDir, "artifacts/sha-art", "binary")
	w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "srv-1", Slug: "app", Name: "App", Type: workload.TypeBinary,
		Spec: json.RawMessage(`{"artifact_id":"art","config_files":[{"path":"live/app.conf","content":"live"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	runMappingAction(t, h, w.ID, task.ActionDeploy)
	next := json.RawMessage(`{"artifact_id":"art","config_files":[{"path":"next.conf","content":"next"}]}`)
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{Spec: &next}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"live", "live/app.conf", "next.conf", "current", "releases/art/demo", ".env", ".stackpier.tmp.lock"} {
		t.Run(rel, func(t *testing.T) {
			p := "/opt/stackpier/workloads/app/" + rel
			if _, err := h.db.Exec(`INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at) VALUES (?,'srv-1',?,'directory','app','synced','now')`, rel, p); err != nil {
				t.Fatal(err)
			}
			_, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", rel, p)
			appErr := assertAppError(t, err, http.StatusConflict, apperr.CodeConflict)
			if appErr.Details.(map[string]any)["reason"] != "mapping_target_path_conflict" || r.deleteCalls != 0 {
				t.Fatalf("conflict details=%v delete calls=%d", appErr.Details, r.deleteCalls)
			}
		})
	}
	// Unrelated historical target under the same active binary workload remains deletable.
	t.Run("unrelated path allowed", func(t *testing.T) {
		p := "/opt/stackpier/workloads/app/old-data/file.txt"
		if _, err := h.db.Exec(`INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at) VALUES ('unrelated','srv-1',?,'file','app','synced','now')`, p); err != nil {
			t.Fatal(err)
		}
		got, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "unrelated", p)
		if err != nil || got.LastDeleteResult != workload.MappingDeleteResultDeleted {
			t.Fatalf("unrelated delete = (%+v, %v), want deleted", got, err)
		}
	})
	// Unknown deployed binary config paths (e.g. upgraded while config_revision != deployed_revision) fail closed.
	t.Run("unknown deployed config fails closed", func(t *testing.T) {
		wUnknown, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "srv-1", Slug: "legacy-bin", Name: "Legacy Bin", Type: workload.TypeBinary,
			Spec: json.RawMessage(`{"artifact_id":"art"}`)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`UPDATE workloads SET deployed_revision = 1, config_revision = 2 WHERE id = ?`, wUnknown.ID); err != nil {
			t.Fatal(err)
		}
		p := "/opt/stackpier/workloads/legacy-bin/maybe-config/a.conf"
		if _, err := h.db.Exec(`INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at) VALUES ('legacy-t','srv-1',?,'file','legacy-bin','synced','now')`, p); err != nil {
			t.Fatal(err)
		}
		before := r.deleteCalls
		_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "legacy-t", p)
		appErr := assertAppError(t, err, http.StatusConflict, apperr.CodeConflict)
		if appErr.Details.(map[string]any)["reason"] != "mapping_target_path_conflict" || r.deleteCalls != before {
			t.Fatalf("legacy unknown binary conflict details=%v delete calls=%d was %d", appErr.Details, r.deleteCalls, before)
		}
		// After a fresh deploy publishes exact config paths, unrelated targets become deletable.
		runMappingAction(t, h, wUnknown.ID, task.ActionDeploy)
		got, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "legacy-t", p)
		if err != nil || got.LastDeleteResult != workload.MappingDeleteResultDeleted {
			t.Fatalf("after fresh deploy delete = (%+v, %v), want deleted", got, err)
		}
	})
	// Half-touched upgraded binary draft (deployed_revision=0, remote_touched=1, NULL paths) also fails closed.
	t.Run("half-touched unknown binary draft fails closed", func(t *testing.T) {
		wTouched, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "srv-1", Slug: "legacy-touched", Name: "Legacy Touched", Type: workload.TypeBinary,
			Spec: json.RawMessage(`{"artifact_id":"art"}`)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`UPDATE workloads SET remote_touched = 1 WHERE id = ?`, wTouched.ID); err != nil {
			t.Fatal(err)
		}
		p := "/opt/stackpier/workloads/legacy-touched/maybe-config/a.conf"
		if _, err := h.db.Exec(`INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at) VALUES ('legacy-touched-t','srv-1',?,'file','legacy-touched','synced','now')`, p); err != nil {
			t.Fatal(err)
		}
		before := r.deleteCalls
		_, err = h.ops.DeleteMappingTargetRemote(ctx, "srv-1", "legacy-touched-t", p)
		appErr := assertAppError(t, err, http.StatusConflict, apperr.CodeConflict)
		if appErr.Details.(map[string]any)["reason"] != "mapping_target_path_conflict" || r.deleteCalls != before {
			t.Fatalf("half-touched unknown binary conflict details=%v delete calls=%d was %d", appErr.Details, r.deleteCalls, before)
		}
	})
}

func TestMappingDeleteProtectsActiveManagedArtifactsAcrossTypes(t *testing.T) {
	t.Parallel()
	h, r := newMappingTargetTestEnv(t)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	if _, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "cmp", Name: "Compose", Type: workload.TypeDockerCompose,
		Spec: json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "tmr", Name: "Timer", Type: workload.TypeSystemdTimer,
		Spec: json.RawMessage(`{"schedule_type":"cron","schedule":"0 * * * *","script_content":"#!/bin/sh\necho ok\n"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "svc", Name: "Service", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		id   string
		slug string
		rel  string
	}{
		{"cmp-yaml", "cmp", "compose.yaml"},
		{"cmp-env", "cmp", ".env"},
		{"tmr-run", "tmr", "run.sh"},
		{"tmr-env", "tmr", ".env"},
		{"svc-env", "svc", ".env"},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			p := "/opt/stackpier/workloads/" + tc.slug + "/" + tc.rel
			if _, err := h.db.Exec(`INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at) VALUES (?,'srv-1',?,'file',?,'synced','now')`, tc.id, p, tc.slug); err != nil {
				t.Fatal(err)
			}
			_, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", tc.id, p)
			appErr := assertAppError(t, err, http.StatusConflict, apperr.CodeConflict)
			if appErr.Details.(map[string]any)["reason"] != "mapping_target_path_conflict" || r.deleteCalls != 0 {
				t.Fatalf("conflict details=%v delete calls=%d", appErr.Details, r.deleteCalls)
			}
		})
	}
}

func TestMappingDeleteAfterLastComposeRemove(t *testing.T) {
	h, r := newMappingTargetTestEnv(t)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	writeMappingSource(t, h.sourceRoot, "app.yml", "data")
	w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "srv-1", Slug: "compose-map", Name: "Mapped", Type: workload.TypeDockerCompose,
		Spec:         json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n    volumes:\n      - ./config:/config\n"}`),
		DataMappings: &workload.DataMappings{File: []string{"app.yml:config/app.yml"}}})
	if err != nil {
		t.Fatal(err)
	}
	runMappingAction(t, h, w.ID, task.ActionDeploy)
	runMappingAction(t, h, w.ID, task.ActionRemove)
	targets, err := h.ops.ListMappingTargets(ctx, "srv-1")
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	target := targets[0]
	r.volumeBindDevices = map[string]string{"other": target.TargetPath}
	t.Run("still occupied", func(t *testing.T) {
		_, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", target.ID, target.TargetPath)
		a := assertAppError(t, err, http.StatusConflict, apperr.CodeConflict)
		if a.Details.(map[string]any)["reason"] != "mapping_target_occupied" || r.deleteCalls != 0 {
			t.Fatalf("err=%v delete calls=%d", a, r.deleteCalls)
		}
	})
	t.Run("missing Compose driver", func(t *testing.T) {
		ops := workload.NewM5FixtureOperations(h.svc, h.tasks, h.servers, driver.NewSystemdDriver(r, nil), nil, config.Config{})
		before := r.deleteCalls
		_, err := ops.DeleteMappingTargetRemote(ctx, "srv-1", target.ID, target.TargetPath)
		if err == nil || r.deleteCalls != before {
			t.Fatalf("err=%v delete calls=%d was %d", err, r.deleteCalls, before)
		}
	})
	t.Run("engine mismatch", func(t *testing.T) {
		r.mu.Lock()
		r.volumeBindDevices = nil
		r.engineStreamID = "different-engine"
		r.mu.Unlock()
		before := r.deleteCalls
		_, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", target.ID, target.TargetPath)
		a := assertAppError(t, err, http.StatusConflict, apperr.CodeConflict)
		if a.Details.(map[string]any)["reason"] != "mapping_target_check_unconfirmed" || r.deleteCalls != before {
			t.Fatalf("err=%v delete calls=%d was %d", a, r.deleteCalls, before)
		}
	})
	t.Run("idle engine allows delete", func(t *testing.T) {
		r.mu.Lock()
		r.volumeBindDevices = nil
		r.engineStreamID = "fixture"
		r.mu.Unlock()
		got, err := h.ops.DeleteMappingTargetRemote(ctx, "srv-1", target.ID, target.TargetPath)
		if err != nil || got.LastDeleteResult != workload.MappingDeleteResultDeleted {
			t.Fatalf("got=(%+v, %v), want deleted", got, err)
		}
	})
}

func findTarget(t *testing.T, items []workload.MappingTarget, id string) workload.MappingTarget {
	t.Helper()
	for _, it := range items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("target %s not found in %+v", id, items)
	return workload.MappingTarget{}
}
