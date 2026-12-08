package workload_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func createComposeMappingDraft(t *testing.T, h *mappingOpsHarness, mappings *workload.DataMappings) workload.Workload {
	t.Helper()
	w, err := h.svc.Create(t.Context(), workload.CreateInput{ServerID: "srv-1", Slug: "app", Name: "Application", Type: workload.TypeDockerCompose, Spec: json.RawMessage(`{"compose_yaml":"services: {web: {image: nginx}}"}`), DataMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestRecoveryUsesAcceptedPrepareMappings(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	if _, err := h.db.Exec(`UPDATE servers SET managed_root='/srv/custom' WHERE id='srv-1'`); err != nil {
		t.Fatal(err)
	}
	w := createComposeMappingDraft(t, h, &workload.DataMappings{File: []string{"cfg:config/app"}, Directory: []string{"assets:public"}})
	deploy, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, deploy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{File: []string{"new:new"}}}); err != nil {
		t.Fatal(err)
	}
	if err := h.ops.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.tasks.Get(ctx, deploy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ErrorCode != apperr.CodeTaskInterrupted || got.SyncFailureStage != task.SyncFailureStagePrepare || len(got.MappingResults) != 2 {
		t.Fatalf("recovered code=%q stage=%q results=%+v", got.ErrorCode, got.SyncFailureStage, got.MappingResults)
	}
	for i, want := range []struct{ kind, raw, path string }{{"file", "cfg:config/app", "config/app"}, {"directory", "assets:public", "public"}} {
		r := got.MappingResults[i]
		if r.Kind != want.kind || r.RawMapping != want.raw || r.TargetPath != "/srv/custom/workloads/app/"+want.path || r.Result != task.MappingResultNotStarted {
			t.Fatalf("result[%d]=%+v", i, r)
		}
		state, _ := queryTargetSyncState(t, h.db, w.ServerID, r.TargetPath)
		if state != workload.MappingSyncStateConfiguredOnly {
			t.Fatalf("target %s became %s", r.TargetPath, state)
		}
	}
	if queryWorkloadRemoteTouched(t, h.db, w.ID) {
		t.Fatal("prepare recovery marked remote touched")
	}
	var execLeft int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM task_executions WHERE task_id = ?`, deploy.ID).Scan(&execLeft); err != nil || execLeft != 0 {
		t.Fatalf("task_executions remaining = %d (err=%v), want 0", execLeft, err)
	}
	if err := h.ops.Recover(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryPendingPrepareAndPlainWorkload(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	mapped := createComposeMappingDraft(t, h, &workload.DataMappings{File: []string{"cfg:config/app"}})
	plain, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "plain",
		Name:     "Plain",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(`{"compose_yaml":"services: {web: {image: nginx}}"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	mappedTask, err := h.ops.Enqueue(ctx, mapped.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	plainTask, err := h.ops.Enqueue(ctx, plain.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Both tasks remain pending (never claimed before crash).
	if err := h.ops.Recover(ctx); err != nil {
		t.Fatal(err)
	}

	gotMapped, err := h.tasks.Get(ctx, mappedTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotMapped.ErrorCode != apperr.CodeTaskInterrupted || gotMapped.SyncFailureStage != task.SyncFailureStagePrepare || len(gotMapped.MappingResults) != 1 || gotMapped.MappingResults[0].Result != task.MappingResultNotStarted {
		t.Fatalf("pending mapped recovery = code=%q stage=%q results=%+v", gotMapped.ErrorCode, gotMapped.SyncFailureStage, gotMapped.MappingResults)
	}
	if queryWorkloadRemoteTouched(t, h.db, mapped.ID) {
		t.Fatal("pending prepare recovery marked remote_touched")
	}

	gotPlain, err := h.tasks.Get(ctx, plainTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPlain.ErrorCode != apperr.CodeTaskInterrupted || gotPlain.SyncFailureStage != "" || len(gotPlain.MappingResults) != 0 {
		t.Fatalf("pending plain recovery = code=%q stage=%q results=%+v", gotPlain.ErrorCode, gotPlain.SyncFailureStage, gotPlain.MappingResults)
	}
}

func TestLegacyComposeMissingEngineBlockedBeforeStage2(t *testing.T) {
	for _, deployedRev := range []int{0, 1} {
		name := "legacy_touched_draft"
		if deployedRev > 0 {
			name = "legacy_deployed"
		}
		t.Run(name, func(t *testing.T) {
			h := newMappingOpsHarness(t, true)
			ctx := t.Context()
			seedM4Server(t, h.db, "srv-1", server.StatusOnline)
			writeMappingSource(t, h.sourceRoot, "cfg.conf", "secret=value")

			w := createComposeMappingDraft(t, h, &workload.DataMappings{File: []string{"cfg.conf:config/cfg.conf"}})
			// Simulate legacy Compose record with remote_touched=1 and empty compose_engine_id,
			// with NO Stage 2 mapping evidence.
			if _, err := h.db.Exec(`UPDATE workloads SET remote_touched=1, deployed_revision=?, compose_endpoint='', compose_engine_id='' WHERE id=?`, deployedRev, w.ID); err != nil {
				t.Fatal(err)
			}

			dep, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := waitM4Task(t, h.tasks, dep.ID)
			if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeDockerUnavailable {
				t.Fatalf("legacy deploy = status=%q code=%q msg=%q, want failed DOCKER_UNAVAILABLE", done.Status, done.ErrorCode, done.ErrorMessage)
			}
			if done.SyncFailureStage != task.SyncFailureStagePrepare {
				t.Fatalf("SyncFailureStage = %q, want prepare", done.SyncFailureStage)
			}
			if len(done.MappingResults) != 1 || done.MappingResults[0].Result != task.MappingResultNotStarted {
				t.Fatalf("MappingResults = %+v, want 1 not_started", done.MappingResults)
			}
			h.remote.mapMu.Lock()
			probes, stage1, applies := h.remote.syncProbeCount, h.remote.stage1Count, len(h.remote.applyCommands)
			h.remote.mapMu.Unlock()
			if probes != 0 || stage1 != 0 || applies != 0 {
				t.Fatalf("legacy deploy touched remote sync before blocking: probes=%d stage1=%d applies=%d", probes, stage1, applies)
			}
			if _, uploaded := h.remote.uploadedFileBySuffix("srv-1", "/f0"); uploaded {
				t.Fatal("legacy deploy uploaded mapping payload before blocking")
			}
			st, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/app/config/cfg.conf")
			if st != workload.MappingSyncStateConfiguredOnly {
				t.Fatalf("legacy target sync_state = %q, want configured_only", st)
			}

			// A failed Stage 1 prepare task MUST NOT falsely promote the legacy record
			// into a mapping draft for subsequent deploy or remove attempts.
			for _, action := range []string{task.ActionDeploy, task.ActionRemove} {
				retry, err := h.ops.Enqueue(ctx, w.ID, action, nil)
				if err != nil {
					t.Fatalf("enqueue %s: %v", action, err)
				}
				retryDone := waitM4Task(t, h.tasks, retry.ID)
				if retryDone.Status != task.StatusFailed || retryDone.ErrorCode != apperr.CodeDockerUnavailable {
					t.Fatalf("retry %s after prepare reject = status=%q code=%q msg=%q, want failed DOCKER_UNAVAILABLE", action, retryDone.Status, retryDone.ErrorCode, retryDone.ErrorMessage)
				}
			}
		})
	}
}

func TestComposeRemoveAfterInterruptedApplyEntry(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	w := createComposeMappingDraft(t, h, &workload.DataMappings{File: []string{"cfg:config/app"}})
	deploy, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	// State committed by OnEnteringApply before the first target write.
	if _, err = h.db.Exec(`UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, deploy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`INSERT INTO task_mapping_results(task_id,seq,target_path,kind,raw_mapping,result,updated_at) VALUES(?,0,'/opt/stackpier/workloads/app/config/app','file','cfg:config/app','not_started',?)`, deploy.ID, deploy.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if err = h.ops.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.tasks.Get(ctx, deploy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SyncFailureStage != task.SyncFailureStageSync || len(got.MappingResults) != 1 || got.MappingResults[0].Result != task.MappingResultNotStarted {
		t.Fatalf("recovered stage=%q results=%+v", got.SyncFailureStage, got.MappingResults)
	}
	if err = h.tasks.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.tasks.Stop(context.Background()) })
	rm, err := h.ops.Enqueue(ctx, w.ID, task.ActionRemove, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitM4Task(t, h.tasks, rm.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("remove failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	if _, err := h.svc.Get(ctx, w.ID); err == nil {
		t.Fatal("remove retained workload")
	}
}

func TestComposeRetryDeployAfterInterruptedApplyEntry(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	w := createComposeMappingDraft(t, h, &workload.DataMappings{File: []string{"cfg:config/app"}})
	deploy, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Interrupted right after OnEnteringApply before any target reached synced/unknown.
	if _, err = h.db.Exec(`UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, deploy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`INSERT INTO task_mapping_results(task_id,seq,target_path,kind,raw_mapping,result,updated_at) VALUES(?,0,'/opt/stackpier/workloads/app/config/app','file','cfg:config/app','not_started',?)`, deploy.ID, deploy.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if err = h.ops.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	// Clear data_mappings before retrying deploy so BindAfterMappingSync relies on Stage 2 entry evidence.
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}
	if err = h.tasks.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.tasks.Stop(context.Background()) })

	retry, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitM4Task(t, h.tasks, retry.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("retry deploy failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	var engineID string
	if err := h.db.QueryRow(`SELECT compose_engine_id FROM workloads WHERE id=?`, w.ID).Scan(&engineID); err != nil || engineID == "" {
		t.Fatalf("compose_engine_id after retry deploy = %q (err=%v), want bound", engineID, err)
	}
}

func TestComposeRemoveUnboundMappingDraftBlockedByGlobalEngineVolume(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	ctx := t.Context()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	w := createComposeMappingDraft(t, h, &workload.DataMappings{File: []string{"cfg:config/app"}})
	deploy, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, deploy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`INSERT INTO task_mapping_results(task_id,seq,target_path,kind,raw_mapping,result,updated_at) VALUES(?,0,'/opt/stackpier/workloads/app/config/app','file','cfg:config/app','not_started',?)`, deploy.ID, deploy.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if err = h.ops.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	// Another project's local volume points inside the unbound draft's workload directory.
	h.remote.mu.Lock()
	if h.remote.volumeBindDevices == nil {
		h.remote.volumeBindDevices = make(map[string]string)
	}
	h.remote.volumeBindDevices["other-project-vol"] = "/opt/stackpier/workloads/app/tmp"
	h.remote.mu.Unlock()

	if err = h.tasks.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.tasks.Stop(context.Background()) })

	rm, err := h.ops.Enqueue(ctx, w.ID, task.ActionRemove, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := waitM4Task(t, h.tasks, rm.ID)
	if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeValidationError || !strings.Contains(done.ErrorMessage, "directory_referenced") {
		t.Fatalf("remove = status=%q code=%q msg=%q, want failed VALIDATION_ERROR (directory_referenced)", done.Status, done.ErrorCode, done.ErrorMessage)
	}
	if _, err := h.svc.Get(ctx, w.ID); err != nil {
		t.Fatalf("blocked remove deleted workload: %v", err)
	}
	for _, cmd := range h.remote.commandsFor("srv-1") {
		if strings.Contains(cmd, "rm -rf") || strings.Contains(cmd, "STACKPIER_DIFF_DELETE") {
			t.Fatalf("blocked remove issued destructive command: %s", cmd)
		}
	}
}

func TestComposeFirstDeployWithoutMappingsChecksExistingDirectory(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"empty", apperr.CodeConflict},
		{"residual", apperr.CodeConflict},
		{"unverifiable", apperr.CodeSSHAuthFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMappingOpsHarness(t, true)
			seedM4Server(t, h.db, "srv-1", server.StatusOnline)
			old := createComposeMappingDraft(t, h, nil)
			if err := h.svc.Delete(t.Context(), old.ID, true); err != nil {
				t.Fatal(err)
			}
			w := createComposeMappingDraft(t, h, nil)
			const dir = "/opt/stackpier/workloads/app"
			switch tc.name {
			case "empty":
				h.remote.dirExists = true
			case "residual":
				h.remote.dirResiduals = []string{dir + "/.old", dir + "/data"}
			case "unverifiable":
				h.remote.transportErrSubstr = "STACKPIER_CHECK_DIR_ABSENT"
			}
			dep, err := h.ops.Enqueue(t.Context(), w.ID, task.ActionDeploy, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := waitM4Task(t, h.tasks, dep.ID)
			if done.Status != task.StatusFailed || done.ErrorCode != tc.code || queryWorkloadRemoteTouched(t, h.db, w.ID) {
				t.Fatalf("task status=%s code=%s message=%s, want untouched draft and failed %s", done.Status, done.ErrorCode, done.ErrorMessage, tc.code)
			}
			if tc.code == apperr.CodeConflict && (!strings.Contains(done.ErrorMessage, "namespace_residuals_exist") || !strings.Contains(done.ErrorMessage, dir)) {
				t.Errorf("task error %q missing conflict reason or occupied path %s", done.ErrorMessage, dir)
			}
			if len(done.MappingResults) != 0 || done.SyncFailureStage != "" {
				t.Fatal("unmapped task reported mapping failure fields")
			}
		})
	}
}
