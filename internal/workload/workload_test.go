package workload_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedServer(t *testing.T, db *sql.DB, id, status string) {
	t.Helper()
	now := clock.FormatRFC3339(clock.Now())
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO servers (
			id, name, host, port, username, auth_type, ssh_secret, status, created_at, updated_at
		) VALUES (?, ?, '127.0.0.1', 22, 'root', 'password', 'secret', ?, ?, ?)
	`, id, "srv-"+id, status, now, now); err != nil {
		t.Fatalf("seed server %s failed: %v", id, err)
	}
}

func seedArtifact(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	now := clock.FormatRFC3339(clock.Now())
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO artifacts (id, name, version, filename, sha256, size_bytes, storage_path, created_at)
		VALUES (?, 'demo', 'v1', 'demo', ?, 16, ?, ?)
	`, id, "sha-"+id, "artifacts/sha-"+id, now); err != nil {
		t.Fatalf("seed artifact %s failed: %v", id, err)
	}
}

func assertAppError(t *testing.T, err error, wantStatus int, wantCode string) *apperr.AppError {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want %d %s", wantStatus, wantCode)
	}
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("err = %T (%v), want *apperr.AppError", err, err)
	}
	if appErr.Status != wantStatus || appErr.Code != wantCode {
		t.Fatalf("AppError = (%d, %q, %q, %#v), want (%d, %q)", appErr.Status, appErr.Code, appErr.Message, appErr.Details, wantStatus, wantCode)
	}
	return appErr
}

func TestManagedNamespaceHelpers(t *testing.T) {
	t.Parallel()

	if got := workload.ManagedUnitName("my-app-1"); got != "stackpier-my-app-1.service" {
		t.Fatalf("ManagedUnitName = %q, want stackpier-my-app-1.service", got)
	}
	if got := workload.WorkloadDir("/opt/stackpier", "my-app-1"); got != "/opt/stackpier/workloads/my-app-1" {
		t.Fatalf("WorkloadDir = %q, want /opt/stackpier/workloads/my-app-1", got)
	}
}

func TestCreateInputStrictJSONRejectsNullsAndUnknownFields(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
	}{
		{"null body", `null`},
		{"unknown field", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"extra":1}`},
		{"null env", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"env":null}`},
		{"null env value", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"env":{"FOO":null}}`},
		{"null spec", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":null}`},
		{"null desired_state", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"desired_state":null}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in workload.CreateInput
			err := json.Unmarshal([]byte(tc.raw), &in)
			if err == nil {
				t.Fatalf("Unmarshal(%s) succeeded, want error", tc.raw)
			}
		})
	}
}

func TestPatchInputStrictJSONRejectsImmutableAndNullFields(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
	}{
		{"immutable server_id", `{"server_id":"s2"}`},
		{"immutable slug", `{"slug":"other"}`},
		{"immutable type", `{"type":"binary"}`},
		{"null name", `{"name":null}`},
		{"null spec", `{"spec":null}`},
		{"null env", `{"env":null}`},
		{"null env entry", `{"env":{"A":null}}`},
		{"null desired_state", `{"desired_state":null}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in workload.PatchInput
			err := json.Unmarshal([]byte(tc.raw), &in)
			if err == nil {
				t.Fatalf("Unmarshal(%s) succeeded, want error", tc.raw)
			}
		})
	}
}

func TestService_SpecValidationAndNormalization(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	seedArtifact(t, db, "art-1")
	svc := workload.NewService(db, nil)

	// Binary defaults & normalization: mode "600" -> "0600", omitted mode -> "0644", omitted restart_policy -> "on-failure".
	created, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "bin-app",
		Name:     "Binary App",
		Type:     workload.TypeBinary,
		Spec: json.RawMessage(`{
			"artifact_id": "art-1",
			"args": ["--port", "8080"],
			"working_dir": "/opt/stackpier/workloads/bin-app/",
			"run_user": "www-data",
			"config_files": [
				{"path": "conf/app.toml", "content": "port = 8080\n"},
				{"path": "secret.conf", "content": "k=v", "mode": "600"}
			]
		}`),
	})
	if err != nil {
		t.Fatalf("Create binary failed: %v", err)
	}
	if created.DesiredState != workload.DesiredStateRunning {
		t.Fatalf("desired_state = %q, want running", created.DesiredState)
	}
	if created.Env == nil || len(created.Env) != 0 {
		t.Fatalf("env = %#v, want empty non-nil map", created.Env)
	}
	binSpec, err := workload.DecodeBinarySpec(created.Spec)
	if err != nil {
		t.Fatalf("DecodeBinarySpec failed: %v", err)
	}
	if binSpec.RestartPolicy != "on-failure" {
		t.Fatalf("restart_policy = %q, want on-failure", binSpec.RestartPolicy)
	}
	if binSpec.WorkingDir != "/opt/stackpier/workloads/bin-app" {
		t.Fatalf("working_dir = %q, want normalized path without trailing slash", binSpec.WorkingDir)
	}
	if len(binSpec.ConfigFiles) != 2 || binSpec.ConfigFiles[0].Mode != "0644" || binSpec.ConfigFiles[1].Mode != "0600" {
		t.Fatalf("config_files = %+v, want normalized modes 0644 and 0600", binSpec.ConfigFiles)
	}

	// Systemd service defaults & whitelisted extra_unit_options.
	svcWkl, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "svc-app",
		Name:     "Service App",
		Type:     workload.TypeSystemdService,
		Spec: json.RawMessage(`{
			"exec_start": "/usr/local/bin/demo --serve",
			"extra_unit_options": {
				"After": "network-online.target",
				"RestartSec": "5s",
				"LimitNOFILE": "65535"
			}
		}`),
	})
	if err != nil {
		t.Fatalf("Create systemd_service failed: %v", err)
	}
	sysSpec, err := workload.DecodeSystemdServiceSpec(svcWkl.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdServiceSpec failed: %v", err)
	}
	if sysSpec.RestartPolicy != "on-failure" || sysSpec.ExtraUnitOptions["LimitNOFILE"] != "65535" {
		t.Fatalf("unexpected systemd spec: %+v", sysSpec)
	}

	// Invalid specs must return 400 VALIDATION_ERROR.
	badInputs := []struct {
		name string
		in   workload.CreateInput
	}{
		{
			name: "M4 docker_compose rejected in M3",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "c1", Name: "C1", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"services:{}"}`),
			},
		},
		{
			name: "M4 systemd_timer rejected in M3",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "t1", Name: "T1", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily"}`),
			},
		},
		{
			name: "binary config_files overwrite .env",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b1", Name: "B1", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"path":".env","content":"A=1"}]}`),
			},
		},
		{
			name: "binary config_files overwrite current",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b2", Name: "B2", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"path":"current","content":"x"}]}`),
			},
		},
		{
			name: "binary config_files overwrite releases subpath",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b3", Name: "B3", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"path":"releases/art-1/bin","content":"x"}]}`),
			},
		},
		{
			name: "binary config_files traversal",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b4", Name: "B4", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"path":"../escape","content":"x"}]}`),
			},
		},
		{
			name: "binary config_files duplicate path",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b5", Name: "B5", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"path":"a.conf","content":"1"},{"path":"a.conf","content":"2"}]}`),
			},
		},
		{
			name: "binary config_files invalid mode",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b6", Name: "B6", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"path":"a.conf","content":"1","mode":"4755"}]}`),
			},
		},
		{
			name: "binary args control char",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b7", Name: "B7", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","args":["--ok","bad\nExecStartPost=/bin/sh"]}`),
			},
		},
		{
			name: "binary args null element",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "b8", Name: "B8", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","args":[null]}`),
			},
		},
		{
			name: "systemd_service extra_unit_options managed key ExecStart",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "s1", Name: "S1", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","extra_unit_options":{"ExecStart":"/bin/sh"}}`),
			},
		},
		{
			name: "systemd_service extra_unit_options newline value",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "s2", Name: "S2", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","extra_unit_options":{"RestartSec":"5s\nUser=root"}}`),
			},
		},
		{
			name: "systemd_service extra_unit_options null value",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "s3", Name: "S3", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","extra_unit_options":{"RestartSec":null}}`),
			},
		},
		{
			name: "systemd_service extra_unit_options disallowed file redirect StandardOutput",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "s4", Name: "S4", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","extra_unit_options":{"StandardOutput":"file:/etc/pwn"}}`),
			},
		},
		{
			name: "missing spec",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "s5", Name: "S5", Type: workload.TypeSystemdService,
			},
		},
		{
			name: "trailing malformed data in spec",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "s6", Name: "S6", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true"} trailing`),
			},
		},
	}

	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), tc.in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestService_ArtifactReferenceCheckAndDeployHelpers(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	seedArtifact(t, db, "art-1")
	seedArtifact(t, db, "art-2")
	svc := workload.NewService(db, nil)

	w1, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1", Slug: "app-1", Name: "App 1", Type: workload.TypeBinary,
		Spec: json.RawMessage(`{"artifact_id":"art-1"}`),
	})
	if err != nil {
		t.Fatalf("Create w1 failed: %v", err)
	}
	w2, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1", Slug: "app-2", Name: "App 2", Type: workload.TypeBinary,
		Spec: json.RawMessage(`{"artifact_id":"art-1"}`),
	})
	if err != nil {
		t.Fatalf("Create w2 failed: %v", err)
	}

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	ids, err := svc.ReferencedWorkloadIDsTx(context.Background(), tx, "art-1")
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("ReferencedWorkloadIDsTx failed: %v", err)
	}
	wantIDs := []string{w1.ID, w2.ID}
	slices.Sort(wantIDs)
	if !slices.Equal(ids, wantIDs) {
		_ = tx.Rollback()
		t.Fatalf("ReferencedWorkloadIDsTx = %v, want %v", ids, wantIDs)
	}

	checkErr := svc.ArtifactReferenceCheck()(context.Background(), tx, "art-1")
	appErr := assertAppError(t, checkErr, http.StatusConflict, apperr.CodeArtifactInUse)
	details, _ := appErr.Details.(map[string]any)
	if details["artifact_id"] != "art-1" {
		_ = tx.Rollback()
		t.Fatalf("details.artifact_id = %v, want art-1", details["artifact_id"])
	}

	if err := svc.ArtifactReferenceCheck()(context.Background(), tx, "art-2"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("ArtifactReferenceCheck(art-2) = %v, want nil", err)
	}

	// Verify ApplyDeploySuccessTx updates deployed_revision without clobbering config_revision.
	syncedAt := clock.FormatRFC3339(clock.Now())
	if err := svc.ApplyDeploySuccessTx(context.Background(), tx, w1.ID, 1, workload.ObservedStateRunning, syncedAt); err != nil {
		_ = tx.Rollback()
		t.Fatalf("ApplyDeploySuccessTx failed: %v", err)
	}
	gotTx, srvStatus, err := svc.GetByIDTx(context.Background(), tx, w1.ID)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("GetByIDTx failed: %v", err)
	}
	if srvStatus != "online" || gotTx.DeployedRevision != 1 || gotTx.HasPendingChanges || gotTx.ObservedState != workload.ObservedStateRunning {
		_ = tx.Rollback()
		t.Fatalf("unexpected workload after deploy: status=%q w=%+v", srvStatus, gotTx)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Verify UpdateObservedState and DeleteTx helpers.
	if err := svc.UpdateObservedState(context.Background(), w1.ID, workload.ObservedStateStopped, nil); err != nil {
		t.Fatalf("UpdateObservedState failed: %v", err)
	}
	gotAfterUpdate, err := svc.Get(context.Background(), w1.ID)
	if err != nil {
		t.Fatalf("Get after UpdateObservedState failed: %v", err)
	}
	if gotAfterUpdate.ObservedState != workload.ObservedStateStopped || gotAfterUpdate.LastSyncedAt == nil || *gotAfterUpdate.LastSyncedAt != syncedAt {
		t.Fatalf("unexpected workload after UpdateObservedState: %+v", gotAfterUpdate)
	}

	delTx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx for DeleteTx failed: %v", err)
	}
	if err := svc.DeleteTx(context.Background(), delTx, w1.ID); err != nil {
		_ = delTx.Rollback()
		t.Fatalf("DeleteTx failed: %v", err)
	}
	if err := delTx.Commit(); err != nil {
		t.Fatalf("Commit DeleteTx failed: %v", err)
	}
	if _, err := svc.Get(context.Background(), w1.ID); err == nil {
		t.Fatal("Get after DeleteTx succeeded, want NOT_FOUND")
	}
}
