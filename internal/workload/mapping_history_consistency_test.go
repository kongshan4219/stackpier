package workload_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func historyDraft(slug string) workload.CreateInput {
	return workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         slug,
		Name:         slug,
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
		DataMappings: &workload.DataMappings{File: []string{"src:data"}},
	}
}

func historyTargets(t *testing.T, h *mappingOpsHarness) map[string]workload.MappingTarget {
	t.Helper()
	return historyTargetsForServer(t, h, "srv-1")
}

func historyTargetsForServer(t *testing.T, h *mappingOpsHarness, serverID string) map[string]workload.MappingTarget {
	t.Helper()
	items, err := h.ops.ListMappingTargets(t.Context(), serverID)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]workload.MappingTarget, len(items))
	for _, item := range items {
		out[item.TargetPath] = item
	}
	return out
}

func assertMappingConflictReason(t *testing.T, err error, wantReason string) {
	t.Helper()
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("err = %v, want *apperr.AppError(409 CONFLICT)", err)
	}
	if appErr.Status != http.StatusConflict || appErr.Code != apperr.CodeConflict {
		t.Fatalf("AppError = (%d, %s, %s), want (409, CONFLICT)", appErr.Status, appErr.Code, appErr.Message)
	}
	details, _ := appErr.Details.(map[string]any)
	if details["reason"] != wantReason {
		t.Fatalf("details.reason = %v, want %q (details=%#v)", details["reason"], wantReason, details)
	}
}

func TestMappingHistoryDraftWritesShareDeleteGate(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	w, err := h.svc.Create(t.Context(), historyDraft("existing"))
	if err != nil {
		t.Fatal(err)
	}
	release, err := h.servers.AcquireOperation(t.Context(), "srv-1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	for _, op := range []string{"create", "patch"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			var err error
			if op == "create" {
				_, err = h.svc.Create(ctx, historyDraft("new"))
			} else {
				_, err = h.svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}})
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("draft write with held server gate = %v, want deadline exceeded", err)
			}
		})
	}
}

type blockingDeleteRemote struct {
	*mappingDeleteOpsRemote
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingDeleteRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if strings.Contains(cmd, "STACKPIER_DELETE_MAPPING_TARGET") {
		r.once.Do(func() {
			close(r.entered)
		})
		select {
		case <-r.release:
		case <-ctx.Done():
			return remote.CommandResult{}, ctx.Err()
		}
	}
	return r.mappingDeleteOpsRemote.Exec(ctx, target, cmd)
}

func TestMappingHistoryPatchWaitsForInFlightRemoteDelete(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	delRemote := &blockingDeleteRemote{
		mappingDeleteOpsRemote: newMappingDeleteOpsRemote(),
		entered:                make(chan struct{}),
		release:                make(chan struct{}),
	}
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
	h.ops = ops

	w, err := h.svc.Create(t.Context(), historyDraft("app"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='synced', last_synced_at='2026-04-01T10:00:00+08:00'`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Patch(t.Context(), w.ID, workload.PatchInput{DataMappings: &workload.DataMappings{}}); err != nil {
		t.Fatal(err)
	}

	target := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
	delDone := make(chan error, 1)
	go func() {
		_, err := h.ops.DeleteMappingTargetRemote(t.Context(), "srv-1", target.ID, target.TargetPath)
		delDone <- err
	}()
	<-delRemote.entered

	patchDone := make(chan error, 1)
	go func() {
		_, err := h.svc.Patch(t.Context(), w.ID, workload.PatchInput{
			DataMappings: &workload.DataMappings{File: []string{"src:data"}},
		})
		patchDone <- err
	}()

	// Create must also block while DeleteMappingTargetRemote holds the server gate.
	createCtx, cancelCreate := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelCreate()
	if _, err := h.svc.Create(createCtx, historyDraft("sibling")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Create during remote delete = %v, want deadline exceeded", err)
	}
	select {
	case err := <-patchDone:
		t.Fatalf("Patch finished before in-flight remote delete released gate: %v", err)
	default:
	}

	close(delRemote.release)
	if err := <-delDone; err != nil {
		t.Fatalf("DeleteMappingTargetRemote failed: %v", err)
	}
	if err := <-patchDone; err != nil {
		t.Fatalf("Patch after remote delete failed: %v", err)
	}

	// Patch ran after remote delete committed 'deleted', so sync_state must reset to configured_only.
	got := historyTargets(t, h)[target.TargetPath]
	if got.ReferenceState != workload.MappingRefStateReferenced ||
		got.SyncState != workload.MappingSyncStateConfiguredOnly ||
		got.LastSyncedAt != nil ||
		got.LastDeleteResult != "" {
		t.Fatalf("target after serialized delete+patch = %+v, want referenced + configured_only with cleared receipt", got)
	}
}

func TestMappingHistoryKindChangeRevokesDelete(t *testing.T) {
	cases := []struct {
		name  string
		start workload.DataMappings
		next  workload.DataMappings
		want  string
	}{
		{
			name:  "file to directory",
			start: workload.DataMappings{File: []string{"src:data"}},
			next:  workload.DataMappings{Directory: []string{"dir:data"}},
			want:  workload.MappingKindDirectory,
		},
		{
			name:  "directory to file",
			start: workload.DataMappings{Directory: []string{"dir:data"}},
			next:  workload.DataMappings{File: []string{"src:data"}},
			want:  workload.MappingKindFile,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, r := newMappingTargetTestEnv(t)
			seedM4Server(t, h.db, "srv-1", server.StatusOnline)

			draft := historyDraft("app")
			draft.DataMappings = &tc.start
			w, err := h.svc.Create(t.Context(), draft)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(`UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='synced', last_synced_at='2026-04-01T10:00:00+08:00'`); err != nil {
				t.Fatal(err)
			}

			for _, dm := range []workload.DataMappings{tc.next, {}} {
				dm := dm
				if _, err := h.svc.Patch(t.Context(), w.ID, workload.PatchInput{DataMappings: &dm}); err != nil {
					t.Fatal(err)
				}
			}

			target := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
			_, err = h.ops.DeleteMappingTargetRemote(t.Context(), w.ServerID, target.ID, target.TargetPath)
			assertMappingConflictReason(t, err, "mapping_target_not_deletable")
			if target.Kind != tc.want || target.SyncState != workload.MappingSyncStateUnknown || target.LastSyncedAt != nil || r.deleteCalls != 0 {
				t.Fatalf("after %s: target=%+v delete=%v remote deletes=%d", tc.name, target, err, r.deleteCalls)
			}

			// Switching back to the original kind without re-deploying must not restore synced authority.
			for _, dm := range []workload.DataMappings{tc.start, {}} {
				dm := dm
				if _, err := h.svc.Patch(t.Context(), w.ID, workload.PatchInput{DataMappings: &dm}); err != nil {
					t.Fatal(err)
				}
			}
			reverted := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
			_, err = h.ops.DeleteMappingTargetRemote(t.Context(), w.ServerID, reverted.ID, reverted.TargetPath)
			assertMappingConflictReason(t, err, "mapping_target_not_deletable")
			if reverted.SyncState != workload.MappingSyncStateUnknown || r.deleteCalls != 0 {
				t.Fatalf("after switching back: target=%+v remote deletes=%d", reverted, r.deleteCalls)
			}
		})
	}

	t.Run("configured_only kind change stays configured_only", func(t *testing.T) {
		h := newMappingOpsHarness(t, false)
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)

		w, err := h.svc.Create(t.Context(), historyDraft("app"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.Patch(t.Context(), w.ID, workload.PatchInput{
			DataMappings: &workload.DataMappings{Directory: []string{"dir:data"}},
		}); err != nil {
			t.Fatal(err)
		}
		target := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
		if target.Kind != workload.MappingKindDirectory || target.SyncState != workload.MappingSyncStateConfiguredOnly || target.LastSyncedAt != nil {
			t.Fatalf("configured_only kind change target = %+v, want directory + configured_only", target)
		}
	})
}

type historyApplyHook struct {
	*mappingOpsRemote
	onApply func() error
}

func (r historyApplyHook) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if strings.Contains(cmd, "STACKPIER_APPLY_TARGET") {
		if err := r.onApply(); err != nil {
			return remote.CommandResult{}, err
		}
	}
	return r.mappingOpsRemote.Exec(ctx, target, cmd)
}

func TestMappingHistorySnapshotReceiptKind(t *testing.T) {
	h := newMappingOpsHarness(t, false)
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	w, err := h.svc.Create(t.Context(), historyDraft("app"))
	if err != nil {
		t.Fatal(err)
	}
	writeMappingSource(t, h.sourceRoot, "src", "content")

	r := historyApplyHook{
		mappingOpsRemote: h.remote,
		onApply: func() error {
			_, err := h.svc.Patch(t.Context(), w.ID, workload.PatchInput{
				DataMappings: &workload.DataMappings{Directory: []string{"dir:data"}},
			})
			return err
		},
	}
	ops := workload.NewM5FixtureOperations(
		h.svc,
		h.tasks,
		h.servers,
		driver.NewSystemdDriver(r, nil),
		nil,
		config.Config{DataDir: h.dataDir, MasterKey: m4MasterKey},
	)
	ops.SetSourceRoot(h.sourceRoot)
	if err := ops.InitializeHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.tasks.SetRunner(task.RunnerFunc(ops.RunM5Fixture))
	if err := h.tasks.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer h.tasks.Stop(context.Background())

	job, err := ops.Enqueue(t.Context(), w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := waitM4Task(t, h.tasks, job.ID)

	target := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
	if done.Status != task.StatusSucceeded ||
		target.SyncState != workload.MappingSyncStateSynced ||
		target.Kind != workload.MappingKindFile ||
		len(target.References) != 1 ||
		target.References[0].RawMapping != "dir:data" ||
		!target.References[0].Active {
		t.Fatalf("snapshot deploy %s (%s), target %+v", done.Status, done.ErrorMessage, target)
	}
}

func TestMappingHistoryNotStartedPreservesKind(t *testing.T) {
	t.Run("configured_only live kind preserved when skipped", func(t *testing.T) {
		h := newMappingOpsHarness(t, false)
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)

		draft := historyDraft("app")
		draft.DataMappings.File = []string{"src:first", "src:data"}
		w, err := h.svc.Create(t.Context(), draft)
		if err != nil {
			t.Fatal(err)
		}
		writeMappingSource(t, h.sourceRoot, "src", "content")
		h.remote.failApplySubstr = "/first"

		job, err := h.ops.Enqueue(t.Context(), w.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.svc.Patch(t.Context(), w.ID, workload.PatchInput{
			DataMappings: &workload.DataMappings{Directory: []string{"dir:data"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tasks.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer h.tasks.Stop(context.Background())

		done := waitM4Task(t, h.tasks, job.ID)
		target := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
		if done.Status != task.StatusFailed ||
			len(done.MappingResults) != 2 ||
			done.MappingResults[1].Result != task.MappingResultNotStarted ||
			target.Kind != workload.MappingKindDirectory ||
			target.SyncState != workload.MappingSyncStateConfiguredOnly {
			t.Fatalf("results=%+v target=%+v", done.MappingResults, target)
		}
	})

	t.Run("snapshot apply failure records attempted snapshot kind as unknown", func(t *testing.T) {
		h := newMappingOpsHarness(t, false)
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)

		w, err := h.svc.Create(t.Context(), historyDraft("app"))
		if err != nil {
			t.Fatal(err)
		}
		writeMappingSource(t, h.sourceRoot, "src", "content")
		h.remote.failApplySubstr = "/data"

		job, err := h.ops.Enqueue(t.Context(), w.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.svc.Patch(t.Context(), w.ID, workload.PatchInput{
			DataMappings: &workload.DataMappings{Directory: []string{"dir:data"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.tasks.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer h.tasks.Stop(context.Background())

		done := waitM4Task(t, h.tasks, job.ID)
		target := historyTargets(t, h)["/opt/stackpier/workloads/app/data"]
		if done.Status != task.StatusFailed ||
			len(done.MappingResults) != 1 ||
			done.MappingResults[0].Result != task.MappingResultUnknown ||
			target.Kind != workload.MappingKindFile ||
			target.SyncState != workload.MappingSyncStateUnknown ||
			target.LastSyncedAt != nil {
			t.Fatalf("results=%+v target=%+v", done.MappingResults, target)
		}
	})
}

func TestMappingHistoryDraftRootRelocation(t *testing.T) {
	t.Run("Update round-trip relocates file and directory drafts", func(t *testing.T) {
		h := newMappingOpsHarness(t, false)
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)
		seedM4Server(t, h.db, "srv-2", server.StatusOnline)

		draft := historyDraft("app")
		draft.DataMappings = &workload.DataMappings{
			File:      []string{"src:data"},
			Directory: []string{"assets:static/assets"},
		}
		w, err := h.svc.Create(t.Context(), draft)
		if err != nil {
			t.Fatal(err)
		}
		otherDraft := historyDraft("other")
		otherDraft.ServerID = "srv-2"
		if _, err := h.svc.Create(t.Context(), otherDraft); err != nil {
			t.Fatal(err)
		}

		srv, err := h.servers.GetByID(t.Context(), w.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		original := srv.ManagedRoot
		for _, root := range []string{"/srv/other", original} {
			prev := srv.ManagedRoot
			srv.ManagedRoot = root
			if err := h.servers.Update(t.Context(), srv); err != nil {
				t.Fatal(err)
			}
			targets := historyTargets(t, h)
			if len(targets) != 4 {
				t.Fatalf("relocated to %s: len(targets) = %d, want 4 (%+v)", root, len(targets), targets)
			}
			for _, check := range []struct {
				rel  string
				kind string
				raw  string
			}{
				{rel: "data", kind: workload.MappingKindFile, raw: "src:data"},
				{rel: "static/assets", kind: workload.MappingKindDirectory, raw: "assets:static/assets"},
			} {
				oldTarget := targets[prev+"/workloads/app/"+check.rel]
				nextTarget := targets[root+"/workloads/app/"+check.rel]
				if oldTarget.ReferenceState != workload.MappingRefStateUnreferenced ||
					nextTarget.ReferenceState != workload.MappingRefStateReferenced ||
					nextTarget.SyncState != workload.MappingSyncStateConfiguredOnly ||
					nextTarget.Kind != check.kind ||
					len(nextTarget.References) != 1 ||
					nextTarget.References[0].WorkloadID != w.ID ||
					nextTarget.References[0].RawMapping != check.raw {
					t.Fatalf("relocated %s to %s: old=%+v next=%+v", check.rel, root, oldTarget, nextTarget)
				}
			}
		}

		// Unrelated server targets must remain untouched.
		otherTargets := historyTargetsForServer(t, h, "srv-2")
		if got := otherTargets["/opt/stackpier/workloads/other/data"]; got.ReferenceState != workload.MappingRefStateReferenced {
			t.Fatalf("srv-2 target unexpectedly changed: %+v", got)
		}
	})

	t.Run("Service Patch relocates active draft and revokes synced on kind mismatch", func(t *testing.T) {
		h := newMappingOpsHarness(t, false)
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)
		srvSvc := server.NewService(h.servers, h.remote, 30, 10, nil)

		// Seed a previously synced file target under /srv/other with no active workload.
		if _, err := h.db.Exec(`
			INSERT INTO workload_mapping_targets (
				id, server_id, target_path, kind, workload_slug,
				sync_state, first_seen_at, last_synced_at, last_delete_result, last_delete_at
			) VALUES ('hist-other', 'srv-1', '/srv/other/workloads/app/data', 'file', 'app', 'synced', '2026-04-01T10:00:00+08:00', '2026-04-01T10:00:00+08:00', '', NULL)
		`); err != nil {
			t.Fatal(err)
		}

		// Create an untouched draft under /opt/stackpier whose target at "data" is a directory.
		draft := historyDraft("app")
		draft.DataMappings = &workload.DataMappings{Directory: []string{"dir:data"}}
		w, err := h.svc.Create(t.Context(), draft)
		if err != nil {
			t.Fatal(err)
		}

		updated, err := srvSvc.Patch(t.Context(), "srv-1", server.PatchInput{ManagedRoot: strPtr("/srv/other")})
		if err != nil {
			t.Fatalf("Service.Patch managed_root failed: %v", err)
		}
		if updated.ManagedRoot != "/srv/other" {
			t.Fatalf("ManagedRoot = %q, want /srv/other", updated.ManagedRoot)
		}

		targets := historyTargets(t, h)
		oldTarget := targets["/opt/stackpier/workloads/app/data"]
		nextTarget := targets["/srv/other/workloads/app/data"]
		if oldTarget.ReferenceState != workload.MappingRefStateUnreferenced {
			t.Fatalf("old target = %+v, want unreferenced", oldTarget)
		}
		if nextTarget.ReferenceState != workload.MappingRefStateReferenced ||
			nextTarget.Kind != workload.MappingKindDirectory ||
			nextTarget.SyncState != workload.MappingSyncStateUnknown ||
			nextTarget.LastSyncedAt != nil ||
			len(nextTarget.References) != 1 ||
			nextTarget.References[0].WorkloadID != w.ID {
			t.Fatalf("relocated kind-mismatched target = %+v, want referenced + directory + unknown + nil LastSyncedAt", nextTarget)
		}
	})
}

func TestMappingHistoryEndpointChangeRevokesReceipts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		field  string
	}{
		{name: "UpdateInTx/host", method: "update_in_tx", field: "host"},
		{name: "UpdateInTx/port", method: "update_in_tx", field: "port"},
		{name: "Update/host", method: "update", field: "host"},
		{name: "ServicePatch/port", method: "service_patch", field: "port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, delRemote := newMappingTargetTestEnv(t)
			seedM4Server(t, h.db, "srv-1", server.StatusOnline)
			seedM4Server(t, h.db, "srv-2", server.StatusOnline)

			wDetached, err := h.svc.Create(t.Context(), historyDraft("app"))
			if err != nil {
				t.Fatal(err)
			}
			if err := h.svc.Delete(t.Context(), wDetached.ID, true); err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='synced', last_synced_at='2026-04-01T10:00:00+08:00' WHERE server_id='srv-1'`); err != nil {
				t.Fatal(err)
			}

			// Active untouched draft on the same server stays configured_only.
			if _, err := h.svc.Create(t.Context(), historyDraft("draft")); err != nil {
				t.Fatal(err)
			}
			// Synced target on an unrelated server must stay synced.
			wOther := historyDraft("other")
			wOther.ServerID = "srv-2"
			if _, err := h.svc.Create(t.Context(), wOther); err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='synced', last_synced_at='2026-04-01T10:00:00+08:00' WHERE server_id='srv-2'`); err != nil {
				t.Fatal(err)
			}

			switch tc.method {
			case "update_in_tx":
				_, err = h.servers.UpdateInTx(t.Context(), "srv-1", func(s server.Server) (server.Server, bool, error) {
					if tc.field == "host" {
						s.Host = "new-host.example"
					} else {
						s.Port++
					}
					return s, true, nil
				})
			case "update":
				var srv server.Server
				srv, err = h.servers.GetByID(t.Context(), "srv-1")
				if err != nil {
					t.Fatal(err)
				}
				if tc.field == "host" {
					srv.Host = "new-host.example"
				} else {
					srv.Port++
				}
				err = h.servers.Update(t.Context(), srv)
			case "service_patch":
				srvSvc := server.NewService(h.servers, h.remote, 30, 10, nil)
				in := server.PatchInput{}
				if tc.field == "host" {
					in.Host = strPtr("new-host.example")
				} else {
					p := 2222
					in.Port = &p
				}
				_, err = srvSvc.Patch(t.Context(), "srv-1", in)
			}
			if err != nil {
				t.Fatalf("endpoint update failed: %v", err)
			}

			targets := historyTargets(t, h)
			detached := targets["/opt/stackpier/workloads/app/data"]
			if detached.SyncState != workload.MappingSyncStateUnknown || detached.LastSyncedAt != nil || detached.ReferenceState != workload.MappingRefStateDetached {
				t.Fatalf("detached target after %s = %+v, want unknown + nil LastSyncedAt + detached", tc.name, detached)
			}

			// Remote deletion must now be refused without contacting the new host.
			_, err = h.ops.DeleteMappingTargetRemote(t.Context(), "srv-1", detached.ID, detached.TargetPath)
			assertMappingConflictReason(t, err, "mapping_target_not_deletable")
			if delRemote.deleteCalls != 0 {
				t.Fatalf("remote delete issued %d calls after endpoint change, want 0", delRemote.deleteCalls)
			}

			draftTarget := targets["/opt/stackpier/workloads/draft/data"]
			if draftTarget.SyncState != workload.MappingSyncStateConfiguredOnly || draftTarget.ReferenceState != workload.MappingRefStateReferenced {
				t.Fatalf("untouched draft target after %s = %+v, want configured_only + referenced", tc.name, draftTarget)
			}

			otherTargets := historyTargetsForServer(t, h, "srv-2")
			if other := otherTargets["/opt/stackpier/workloads/other/data"]; other.SyncState != workload.MappingSyncStateSynced || other.LastSyncedAt == nil {
				t.Fatalf("srv-2 target unexpectedly affected by srv-1 endpoint change: %+v", other)
			}
		})
	}
}
