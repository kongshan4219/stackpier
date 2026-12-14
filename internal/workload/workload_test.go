package workload_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(t.TempDir(), "test.db"))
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

func absentDraftDirectory(context.Context, string, driver.WorkloadRef) error { return nil }

func TestDraftSaveRequiresDirectoryCheck(t *testing.T) {
	db := openTestDB(t)
	seedServer(t, db, "srv", "online")
	svc := workload.NewService(db, nil, nil)
	in := workload.CreateInput{ServerID: "srv", Slug: "draft", Name: "Draft", Type: workload.TypeSystemdService, Spec: json.RawMessage(`{"exec_start":"/bin/true"}`)}
	if _, err := svc.Create(t.Context(), in); err == nil {
		t.Fatal("Create saved a draft without verifying the remote directory")
	}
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
	svc := workload.NewService(db, nil, absentDraftDirectory)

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
			name: "unknown workload type rejected",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "u1", Name: "U1", Type: "kubernetes",
				Spec: json.RawMessage(`{}`),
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
	svc := workload.NewService(db, nil, absentDraftDirectory)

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

func TestStrictJSONRejectsCaseVariantKeys(t *testing.T) {
	t.Parallel()

	createCases := []struct {
		name string
		raw  string
	}{
		{"uppercase ENV with null entry", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"ENV":{"TOKEN":null}}`},
		{"uppercase ENV with string entry", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"ENV":{"TOKEN":"v"}}`},
		{"mixed-case Env", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"Env":{"TOKEN":"v"}}`},
		{"uppercase SPEC", `{"server_id":"s1","slug":"a","name":"A","type":"systemd_service","SPEC":{"exec_start":"/bin/true"}}`},
		{"uppercase SLUG", `{"server_id":"s1","SLUG":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`},
		{"uppercase SERVER_ID", `{"SERVER_ID":"s1","slug":"a","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`},
		{"uppercase NAME", `{"server_id":"s1","slug":"a","NAME":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`},
	}

	for _, tc := range createCases {
		t.Run("create/"+tc.name, func(t *testing.T) {
			var in workload.CreateInput
			err := json.Unmarshal([]byte(tc.raw), &in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	patchCases := []struct {
		name string
		raw  string
	}{
		{"uppercase ENV with null entry", `{"ENV":{"TOKEN":null}}`},
		{"uppercase SPEC", `{"SPEC":{"exec_start":"/bin/true"}}`},
		{"uppercase SLUG", `{"SLUG":"other"}`},
		{"uppercase NAME", `{"NAME":"Updated"}`},
	}

	for _, tc := range patchCases {
		t.Run("patch/"+tc.name, func(t *testing.T) {
			var in workload.PatchInput
			err := json.Unmarshal([]byte(tc.raw), &in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	// Nested spec & config_files case-variant keys must also be rejected with 400 VALIDATION_ERROR.
	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	seedArtifact(t, db, "art-1")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	specCases := []struct {
		name string
		in   workload.CreateInput
	}{
		{
			name: "uppercase EXTRA_UNIT_OPTIONS bypass attempt",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "case-1", Name: "Case 1", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","EXTRA_UNIT_OPTIONS":{"ExecStart":"/bin/sh"}}`),
			},
		},
		{
			name: "mixed-case Extra_Unit_Options",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "case-2", Name: "Case 2", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","Extra_Unit_Options":{"RestartSec":"5s"}}`),
			},
		},
		{
			name: "uppercase EXEC_START",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "case-3", Name: "Case 3", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"EXEC_START":"/bin/true"}`),
			},
		},
		{
			name: "uppercase ARTIFACT_ID",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "case-4", Name: "Case 4", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"ARTIFACT_ID":"art-1"}`),
			},
		},
		{
			name: "uppercase config_files PATH",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "case-5", Name: "Case 5", Type: workload.TypeBinary,
				Spec: json.RawMessage(`{"artifact_id":"art-1","config_files":[{"PATH":"app.conf","content":"x"}]}`),
			},
		},
	}

	for _, tc := range specCases {
		t.Run("spec/"+tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), tc.in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestService_SystemdBackslashAndExecStartValidation(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	badInputs := []struct {
		name string
		in   workload.CreateInput
	}{
		{
			name: "name trailing backslash",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "bs-1", Name: `My Service\`, Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true"}`),
			},
		},
		{
			name: "name trailing backslash with spaces",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "bs-2", Name: "My Service\\   ", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/bin/true"}`),
			},
		},
		{
			name: "exec_start trailing backslash",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "bs-3", Name: "BS 3", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/usr/bin/demo \\"}`),
			},
		},
		{
			name: "exec_start trailing backslash with spaces",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "bs-4", Name: "BS 4", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/usr/bin/demo --flag \\   "}`),
			},
		},
		{
			name: "extra_unit_options trailing backslash",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "bs-5", Name: "BS 5", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/usr/bin/demo","extra_unit_options":{"After":"network.target \\"}}`),
			},
		},
		{
			name: "extra_unit_options trailing backslash with spaces",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "bs-6", Name: "BS 6", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/usr/bin/demo","extra_unit_options":{"RestartSec":"5s\\   "}}`),
			},
		},
		{
			name: "exec_start plus prefix",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-1", Name: "PX 1", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"+/bin/sh -c id"}`),
			},
		},
		{
			name: "exec_start bang prefix",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-2", Name: "PX 2", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"!/bin/sh"}`),
			},
		},
		{
			name: "exec_start double-bang prefix",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-3", Name: "PX 3", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"!!/bin/sh"}`),
			},
		},
		{
			name: "exec_start combined modifier with plus",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-4", Name: "PX 4", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"-+/bin/sh"}`),
			},
		},
		{
			name: "exec_start combined modifier with bang",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-5", Name: "PX 5", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":":-!!/bin/sh"}`),
			},
		},
		{
			name: "exec_start standalone plus modifier",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-6", Name: "PX 6", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"+ /bin/sh"}`),
			},
		},
		{
			name: "exec_start standalone dash modifier",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-7", Name: "PX 7", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"- /bin/sh"}`),
			},
		},
		{
			name: "exec_start relative path",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-8", Name: "PX 8", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"relative/bin --flag"}`),
			},
		},
		{
			name: "exec_start bare command without slash",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-9", Name: "PX 9", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"sh -c id"}`),
			},
		},
		{
			name: "exec_start root slash only",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-10", Name: "PX 10", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/"}`),
			},
		},
		{
			name: "exec_start directory trailing slash",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-11", Name: "PX 11", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/usr/bin/"}`),
			},
		},
		{
			name: "exec_start path traversal segment",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "px-12", Name: "PX 12", Type: workload.TypeSystemdService,
				Spec: json.RawMessage(`{"exec_start":"/usr/bin/../../bin/sh"}`),
			},
		},
	}

	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), tc.in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	// Valid exec_start formats (including allowed '-' modifier and quoted absolute path) remain accepted.
	for i, execStart := range []string{
		"/usr/local/bin/demo --serve",
		"-/usr/local/bin/demo --optional",
		`"/usr/local/bin/my app" --flag`,
	} {
		w, err := svc.Create(context.Background(), workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "valid-exec-" + string(rune('a'+i)),
			Name:     "Valid Exec",
			Type:     workload.TypeSystemdService,
			Spec:     json.RawMessage(`{"exec_start":` + mustMarshalJSONString(t, execStart) + `}`),
		})
		if err != nil {
			t.Fatalf("Create valid exec_start %q failed: %v", execStart, err)
		}
		if w.ID == "" {
			t.Fatalf("empty ID for valid exec_start %q", execStart)
		}
	}
}

func mustMarshalJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal(%q) failed: %v", s, err)
	}
	return string(b)
}

func TestService_ConfigFilesPrefixConflictAndSafeCharset(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	seedArtifact(t, db, "art-1")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	badCases := []struct {
		name string
		spec string
	}{
		{
			name: "file then nested file under same name",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf","content":"1"},{"path":"conf/app.yaml","content":"2"}]}`,
		},
		{
			name: "nested file then file with parent dir name",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf/app.yaml","content":"1"},{"path":"conf","content":"2"}]}`,
		},
		{
			name: "deep nested prefix conflict file first",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"a/b","content":"1"},{"path":"a/b/c/d.yaml","content":"2"}]}`,
		},
		{
			name: "deep nested prefix conflict dir first",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"a/b/c/d.yaml","content":"1"},{"path":"a/b","content":"2"}]}`,
		},
		{
			name: "path containing space",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf/my app.yaml","content":"1"}]}`,
		},
		{
			name: "path containing semicolon",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf/a;id.yaml","content":"1"}]}`,
		},
		{
			name: "path containing command substitution",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf/$(id).yaml","content":"1"}]}`,
		},
		{
			name: "path containing single quote",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf/a'b.yaml","content":"1"}]}`,
		},
		{
			name: "path containing dollar sign",
			spec: `{"artifact_id":"art-1","config_files":[{"path":"conf/a$HOME.yaml","content":"1"}]}`,
		},
	}

	for i, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), workload.CreateInput{
				ServerID: "srv-1",
				Slug:     "cf-bad-" + string(rune('a'+i)),
				Name:     "CF Bad",
				Type:     workload.TypeBinary,
				Spec:     json.RawMessage(tc.spec),
			})
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	// Non-conflicting sibling/prefix-like names must remain valid.
	_, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "cf-good",
		Name:     "CF Good",
		Type:     workload.TypeBinary,
		Spec: json.RawMessage(`{
			"artifact_id": "art-1",
			"config_files": [
				{"path": "conf", "content": "x"},
				{"path": "conf2/app.yaml", "content": "y"},
				{"path": "sub/a.yaml", "content": "1"},
				{"path": "sub/b_1-2.yaml", "content": "2"}
			]
		}`),
	})
	if err != nil {
		t.Fatalf("Create with non-conflicting config_files failed: %v", err)
	}
}

func TestService_EmptyPatchRejectedWithoutRevisionIncrement(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	created, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "empty-patch-app",
		Name:     "Empty Patch App",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Mark rev 1 deployed so has_pending_changes == false.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	if err := svc.ApplyDeploySuccessTx(context.Background(), tx, created.ID, 1, workload.ObservedStateRunning, clock.FormatRFC3339(clock.Now())); err != nil {
		_ = tx.Rollback()
		t.Fatalf("ApplyDeploySuccessTx failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	_, err = svc.Patch(context.Background(), created.ID, workload.PatchInput{})
	appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
	details, _ := appErr.Details.(map[string]any)
	if details["field"] != "body" || details["reason"] != "empty_patch" {
		t.Fatalf("empty patch details = %#v, want field=body reason=empty_patch", details)
	}

	got, err := svc.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if got.ConfigRevision != 1 || got.DeployedRevision != 1 || got.HasPendingChanges {
		t.Fatalf("after empty patch = %+v, want config_revision=1 deployed_revision=1 has_pending_changes=false", got)
	}
}

func TestService_ApplyDeploySuccessTxPreservesConcurrentPatchRevision(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	created, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "concurrent-patch",
		Name:     "Rev 1",
		Type:     workload.TypeSystemdService,
		Env:      map[string]string{"MODE": "v1"},
		Spec:     json.RawMessage(`{"exec_start":"/usr/bin/demo --v1"}`),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Simulate PATCH arriving while deploy for revision 1 is in flight -> increments config_revision to 2.
	newName := "Rev 2"
	newEnv := map[string]string{"MODE": "v2"}
	patched, err := svc.Patch(context.Background(), created.ID, workload.PatchInput{
		Name: &newName,
		Env:  &newEnv,
	})
	if err != nil {
		t.Fatalf("Patch failed: %v", err)
	}
	if patched.ConfigRevision != 2 || patched.DeployedRevision != 0 || !patched.HasPendingChanges {
		t.Fatalf("after Patch = %+v, want rev 2/0 pending=true", patched)
	}

	// Now deploy for revision 1 completes: ApplyDeploySuccessTx must record deployed_revision=1
	// while keeping config_revision=2 and has_pending_changes=true.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	syncedAt := clock.FormatRFC3339(clock.Now())
	if err := svc.ApplyDeploySuccessTx(context.Background(), tx, created.ID, 1, workload.ObservedStateRunning, syncedAt); err != nil {
		_ = tx.Rollback()
		t.Fatalf("ApplyDeploySuccessTx failed: %v", err)
	}
	gotTx, _, err := svc.GetByIDTx(context.Background(), tx, created.ID)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("GetByIDTx failed: %v", err)
	}
	if gotTx.ConfigRevision != 2 || gotTx.DeployedRevision != 1 || !gotTx.HasPendingChanges {
		_ = tx.Rollback()
		t.Fatalf("GetByIDTx after deploy rev 1 = %+v, want config_revision=2 deployed_revision=1 has_pending_changes=true", gotTx)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	got, err := svc.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if got.ConfigRevision != 2 || got.DeployedRevision != 1 || !got.HasPendingChanges {
		t.Fatalf("Get after deploy rev 1 = %+v, want config_revision=2 deployed_revision=1 has_pending_changes=true", got)
	}
	if got.Name != "Rev 2" || got.Env["MODE"] != "v2" || got.ObservedState != workload.ObservedStateRunning {
		t.Fatalf("patched fields clobbered after deploy: %+v", got)
	}
}

func TestService_ForeignKeyConstraintFallbackMapsToNotFound(t *testing.T) {
	t.Parallel()

	t.Run("create missing server fk race", func(t *testing.T) {
		db := openTestDB(t)
		seedServer(t, db, "srv-fk", "online")
		svc := workload.NewService(db, nil, absentDraftDirectory)

		if _, err := db.ExecContext(context.Background(), `
			CREATE TRIGGER race_delete_server BEFORE INSERT ON workloads
			BEGIN
				DELETE FROM servers WHERE id = NEW.server_id;
			END;
		`); err != nil {
			t.Fatalf("create trigger failed: %v", err)
		}

		_, err := svc.Create(context.Background(), workload.CreateInput{
			ServerID: "srv-fk",
			Slug:     "fk-srv",
			Name:     "FK Server",
			Type:     workload.TypeSystemdService,
			Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
		})
		appErr := assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)
		details, _ := appErr.Details.(map[string]any)
		if details["resource"] != "server" || details["id"] != "srv-fk" {
			t.Fatalf("details = %#v, want resource=server id=srv-fk", details)
		}
	})

	t.Run("create missing artifact fk race", func(t *testing.T) {
		db := openTestDB(t)
		seedServer(t, db, "srv-fk", "online")
		seedArtifact(t, db, "art-fk")
		svc := workload.NewService(db, nil, absentDraftDirectory)

		if _, err := db.ExecContext(context.Background(), `
			CREATE TRIGGER race_delete_artifact_create BEFORE INSERT ON workload_artifact_refs
			BEGIN
				DELETE FROM artifacts WHERE id = NEW.artifact_id;
			END;
		`); err != nil {
			t.Fatalf("create trigger failed: %v", err)
		}

		_, err := svc.Create(context.Background(), workload.CreateInput{
			ServerID: "srv-fk",
			Slug:     "fk-art",
			Name:     "FK Art",
			Type:     workload.TypeBinary,
			Spec:     json.RawMessage(`{"artifact_id":"art-fk"}`),
		})
		appErr := assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)
		details, _ := appErr.Details.(map[string]any)
		if details["resource"] != "artifact" || details["id"] != "art-fk" {
			t.Fatalf("details = %#v, want resource=artifact id=art-fk", details)
		}
	})

	t.Run("patch missing artifact fk race", func(t *testing.T) {
		db := openTestDB(t)
		seedServer(t, db, "srv-fk", "online")
		seedArtifact(t, db, "art-1")
		seedArtifact(t, db, "art-2")
		svc := workload.NewService(db, nil, absentDraftDirectory)

		w, err := svc.Create(context.Background(), workload.CreateInput{
			ServerID: "srv-fk",
			Slug:     "fk-patch",
			Name:     "FK Patch",
			Type:     workload.TypeBinary,
			Spec:     json.RawMessage(`{"artifact_id":"art-1"}`),
		})
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}

		if _, err := db.ExecContext(context.Background(), `
			CREATE TRIGGER race_delete_artifact_patch BEFORE INSERT ON workload_artifact_refs
			BEGIN
				DELETE FROM artifacts WHERE id = NEW.artifact_id;
			END;
		`); err != nil {
			t.Fatalf("create trigger failed: %v", err)
		}

		newSpec := json.RawMessage(`{"artifact_id":"art-2"}`)
		_, err = svc.Patch(context.Background(), w.ID, workload.PatchInput{Spec: &newSpec})
		appErr := assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)
		details, _ := appErr.Details.(map[string]any)
		if details["resource"] != "artifact" || details["id"] != "art-2" {
			t.Fatalf("details = %#v, want resource=artifact id=art-2", details)
		}
	})
}

func TestService_EnvValidationErrorDoesNotEchoSensitiveValues(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	const secretVal = "TOP_SECRET_CREDENTIAL_847291"
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"newline in value", map[string]string{"DB_PASS": secretVal + "\nINJECTED=1"}},
		{"nul in value", map[string]string{"DB_PASS": secretVal + "\x00tail"}},
		{"invalid key with secret value", map[string]string{"1BAD_KEY": secretVal}},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), workload.CreateInput{
				ServerID: "srv-1",
				Slug:     "env-leak-" + string(rune('a'+i)),
				Name:     "Env Leak",
				Type:     workload.TypeSystemdService,
				Env:      tc.env,
				Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
			})
			appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			payload, _ := json.Marshal(appErr)
			if strings.Contains(appErr.Error(), secretVal) || strings.Contains(string(payload), secretVal) {
				t.Fatalf("validation error echoed sensitive env value: err=%q payload=%s", appErr.Error(), string(payload))
			}
		})
	}
}

func TestWorkload_DockerComposeSpecAndPatch(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	const composeYAML = "services:\n  web:\n    image: nginx:alpine\n"
	created, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "web-stack",
		Name:     "Web Stack",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n"}`),
	})
	if err != nil {
		t.Fatalf("Create docker_compose failed: %v", err)
	}
	if created.DesiredState != workload.DesiredStateRunning {
		t.Fatalf("desired_state = %q, want %q", created.DesiredState, workload.DesiredStateRunning)
	}
	if created.ConfigRevision != 1 || created.DeployedRevision != 0 || !created.HasPendingChanges {
		t.Fatalf("revisions = (cfg=%d, dep=%d, pending=%v), want (1, 0, true)", created.ConfigRevision, created.DeployedRevision, created.HasPendingChanges)
	}
	spec, err := workload.DecodeDockerComposeSpec(created.Spec)
	if err != nil {
		t.Fatalf("DecodeDockerComposeSpec failed: %v", err)
	}
	if spec.ComposeYAML != composeYAML || spec.PullBeforeUp {
		t.Fatalf("decoded compose spec = %+v, want compose_yaml preserved and pull_before_up=false", spec)
	}

	// Explicit desired_state="stopped" and pull_before_up=true.
	stopped := workload.DesiredStateStopped
	stoppedWkl, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "web-stopped",
		Name:         "Web Stopped",
		Type:         workload.TypeDockerCompose,
		DesiredState: &stopped,
		Spec:         json.RawMessage(`{"compose_yaml":"services:\n  app:\n    image: busybox\n","pull_before_up":true}`),
	})
	if err != nil {
		t.Fatalf("Create stopped docker_compose failed: %v", err)
	}
	if stoppedWkl.DesiredState != workload.DesiredStateStopped {
		t.Fatalf("desired_state = %q, want stopped", stoppedWkl.DesiredState)
	}
	stoppedSpec, err := workload.DecodeDockerComposeSpec(stoppedWkl.Spec)
	if err != nil {
		t.Fatalf("DecodeDockerComposeSpec(stopped) failed: %v", err)
	}
	if !stoppedSpec.PullBeforeUp {
		t.Fatalf("pull_before_up = false, want true")
	}

	// PATCH spec increments config_revision while keeping deployed_revision=0 and has_pending_changes=true.
	updatedSpecRaw := json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:1.27\n","pull_before_up":true}`)
	patched, err := svc.Patch(context.Background(), created.ID, workload.PatchInput{
		Spec: &updatedSpecRaw,
	})
	if err != nil {
		t.Fatalf("Patch docker_compose failed: %v", err)
	}
	if patched.ConfigRevision != 2 || patched.DeployedRevision != 0 || !patched.HasPendingChanges {
		t.Fatalf("patched revisions = (cfg=%d, dep=%d, pending=%v), want (2, 0, true)", patched.ConfigRevision, patched.DeployedRevision, patched.HasPendingChanges)
	}
	patchedSpec, err := workload.DecodeDockerComposeSpec(patched.Spec)
	if err != nil {
		t.Fatalf("DecodeDockerComposeSpec(patched) failed: %v", err)
	}
	if !patchedSpec.PullBeforeUp || !strings.Contains(patchedSpec.ComposeYAML, "nginx:1.27") {
		t.Fatalf("patched compose spec = %+v", patchedSpec)
	}

	// Explicit pull_before_up=false is preserved on PATCH.
	falsePullRaw := json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:1.27\n","pull_before_up":false}`)
	patchedFalse, err := svc.Patch(context.Background(), created.ID, workload.PatchInput{
		Spec: &falsePullRaw,
	})
	if err != nil {
		t.Fatalf("Patch docker_compose pull_before_up=false failed: %v", err)
	}
	patchedFalseSpec, err := workload.DecodeDockerComposeSpec(patchedFalse.Spec)
	if err != nil {
		t.Fatalf("DecodeDockerComposeSpec(patchedFalse) failed: %v", err)
	}
	if patchedFalse.ConfigRevision != 3 || patchedFalseSpec.PullBeforeUp {
		t.Fatalf("patchedFalse = (rev=%d, pull=%v), want (3, false)", patchedFalse.ConfigRevision, patchedFalseSpec.PullBeforeUp)
	}

	// Reject invalid desired_state and spec variants.
	enabled := workload.DesiredStateEnabled
	disabled := workload.DesiredStateDisabled
	badCases := []struct {
		name string
		in   workload.CreateInput
	}{
		{
			name: "desired_state enabled rejected",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-1", Name: "Bad", Type: workload.TypeDockerCompose,
				DesiredState: &enabled,
				Spec:         json.RawMessage(`{"compose_yaml":"services:{}"}`),
			},
		},
		{
			name: "desired_state disabled rejected",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-2", Name: "Bad", Type: workload.TypeDockerCompose,
				DesiredState: &disabled,
				Spec:         json.RawMessage(`{"compose_yaml":"services:{}"}`),
			},
		},
		{
			name: "empty compose_yaml",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-3", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":""}`),
			},
		},
		{
			name: "whitespace compose_yaml",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-4", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"   \n\t  "}`),
			},
		},
		{
			name: "nul byte compose_yaml",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-5", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"services:\u0000{}"}`),
			},
		},
		{
			name: "missing compose_yaml",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-6", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"pull_before_up":true}`),
			},
		},
		{
			name: "unknown field",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-7", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"services:{}","extra":1}`),
			},
		},
		{
			name: "case variant key",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-8", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"COMPOSE_YAML":"services:{}"}`),
			},
		},
		{
			name: "null compose_yaml",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-9", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":null}`),
			},
		},
		{
			name: "null pull_before_up",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "dc-bad-10", Name: "Bad", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"services:{}","pull_before_up":null}`),
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), tc.in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestWorkload_SystemdTimerSpecAndPatch(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	seedServer(t, db, "srv-1", "online")
	svc := workload.NewService(db, nil, absentDraftDirectory)

	// 1. ExecStart-only defaults: desired_state="enabled", schedule_type="on_calendar", persistent=true.
	timerExec, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "timer-exec",
		Name:     "Timer Exec",
		Type:     workload.TypeSystemdTimer,
		Spec:     json.RawMessage(`{"exec_start":"/usr/local/bin/backup --full","schedule":"  *-*-* 03:00:00  ","working_dir":"/opt/stackpier/workloads/timer-exec/","run_user":"www-data"}`),
	})
	if err != nil {
		t.Fatalf("Create systemd_timer (exec_start) failed: %v", err)
	}
	if timerExec.DesiredState != workload.DesiredStateEnabled {
		t.Fatalf("desired_state = %q, want %q", timerExec.DesiredState, workload.DesiredStateEnabled)
	}
	if timerExec.ConfigRevision != 1 || timerExec.DeployedRevision != 0 || !timerExec.HasPendingChanges {
		t.Fatalf("revisions = (cfg=%d, dep=%d, pending=%v), want (1, 0, true)", timerExec.ConfigRevision, timerExec.DeployedRevision, timerExec.HasPendingChanges)
	}
	execSpec, err := workload.DecodeSystemdTimerSpec(timerExec.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdTimerSpec(exec) failed: %v", err)
	}
	if execSpec.ScheduleType != workload.ScheduleTypeOnCalendar ||
		execSpec.Schedule != "*-*-* 03:00:00" ||
		!execSpec.Persistent ||
		execSpec.ExecStart != "/usr/local/bin/backup --full" ||
		execSpec.ScriptContent != "" ||
		execSpec.WorkingDir != "/opt/stackpier/workloads/timer-exec" ||
		execSpec.RunUser != "www-data" {
		t.Fatalf("decoded timer exec spec = %+v", execSpec)
	}

	// 2. ScriptContent-only with cron schedule, explicit persistent=false, desired_state="disabled".
	disabled := workload.DesiredStateDisabled
	const scriptBody = "#!/bin/sh\nset -eu\necho backup\n"
	timerScript, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "timer-script",
		Name:         "Timer Script",
		Type:         workload.TypeSystemdTimer,
		DesiredState: &disabled,
		Spec: json.RawMessage(`{
			"script_content": "#!/bin/sh\nset -eu\necho backup\n",
			"schedule_type": "cron",
			"schedule": "15 4 1,15 * 1",
			"persistent": false
		}`),
	})
	if err != nil {
		t.Fatalf("Create systemd_timer (script_content) failed: %v", err)
	}
	if timerScript.DesiredState != workload.DesiredStateDisabled {
		t.Fatalf("desired_state = %q, want disabled", timerScript.DesiredState)
	}
	scriptSpec, err := workload.DecodeSystemdTimerSpec(timerScript.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdTimerSpec(script) failed: %v", err)
	}
	if scriptSpec.ScheduleType != workload.ScheduleTypeCron ||
		scriptSpec.Schedule != "15 4 1,15 * 1" ||
		scriptSpec.Persistent ||
		scriptSpec.ExecStart != "" ||
		scriptSpec.ScriptContent != scriptBody {
		t.Fatalf("decoded timer script spec = %+v, want persistent=false and script_content preserved", scriptSpec)
	}

	// 3. Both exec_start and script_content provided together.
	timerBoth, err := svc.Create(context.Background(), workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "timer-both",
		Name:     "Timer Both",
		Type:     workload.TypeSystemdTimer,
		Spec: json.RawMessage(`{
			"exec_start": "/bin/sh /opt/stackpier/workloads/timer-both/run.sh",
			"script_content": "#!/bin/sh\necho both\n",
			"schedule": "daily"
		}`),
	})
	if err != nil {
		t.Fatalf("Create systemd_timer (both) failed: %v", err)
	}
	bothSpec, err := workload.DecodeSystemdTimerSpec(timerBoth.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdTimerSpec(both) failed: %v", err)
	}
	if bothSpec.ExecStart == "" || bothSpec.ScriptContent == "" || !bothSpec.Persistent {
		t.Fatalf("decoded timer both spec = %+v", bothSpec)
	}

	// 4. PATCH spec increments config_revision while keeping deployed_revision=0 and has_pending_changes=true.
	patchSpec := json.RawMessage(`{"exec_start":"/usr/local/bin/backup --inc","schedule_type":"cron","schedule":"*/10 * * * 1-5","persistent":false}`)
	patched, err := svc.Patch(context.Background(), timerExec.ID, workload.PatchInput{
		Spec:         &patchSpec,
		DesiredState: &disabled,
	})
	if err != nil {
		t.Fatalf("Patch systemd_timer failed: %v", err)
	}
	if patched.ConfigRevision != 2 || patched.DeployedRevision != 0 || !patched.HasPendingChanges || patched.DesiredState != workload.DesiredStateDisabled {
		t.Fatalf("patched timer = %+v, want cfg=2 dep=0 pending=true desired=disabled", patched)
	}
	patchedSpec, err := workload.DecodeSystemdTimerSpec(patched.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdTimerSpec(patched) failed: %v", err)
	}
	if patchedSpec.ScheduleType != workload.ScheduleTypeCron || patchedSpec.Schedule != "*/10 * * * 1-5" || patchedSpec.Persistent {
		t.Fatalf("patched timer spec = %+v", patchedSpec)
	}

	// 5. Validation rejection matrix.
	running := workload.DesiredStateRunning
	stopped := workload.DesiredStateStopped
	badCases := []struct {
		name string
		in   workload.CreateInput
	}{
		{
			name: "desired_state running rejected",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-1", Name: "Bad", Type: workload.TypeSystemdTimer,
				DesiredState: &running,
				Spec:         json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily"}`),
			},
		},
		{
			name: "desired_state stopped rejected",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-2", Name: "Bad", Type: workload.TypeSystemdTimer,
				DesiredState: &stopped,
				Spec:         json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily"}`),
			},
		},
		{
			name: "both exec_start and script_content missing",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-3", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"schedule":"daily"}`),
			},
		},
		{
			name: "both exec_start and script_content empty",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-4", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"","script_content":"","schedule":"daily"}`),
			},
		},
		{
			name: "whitespace only script_content",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-5", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"script_content":"   \n\t ","schedule":"daily"}`),
			},
		},
		{
			name: "invalid schedule_type",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-6", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"interval","schedule":"5m"}`),
			},
		},
		{
			name: "empty schedule_type string",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-7", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"","schedule":"daily"}`),
			},
		},
		{
			name: "empty schedule",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-8", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"   "}`),
			},
		},
		{
			name: "schedule newline control char",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-9", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily\nUnit=evil.service"}`),
			},
		},
		{
			name: "schedule trailing backslash",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-10", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily \\"}`),
			},
		},
		{
			name: "invalid 5-field cron",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-11", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"cron","schedule":"60 * * * *"}`),
			},
		},
		{
			name: "script_content with nul byte",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-12", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"script_content":"#!/bin/sh\necho hi\u0000","schedule":"daily"}`),
			},
		},
		{
			name: "exec_start privilege escalation prefix",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-13", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"+/bin/sh","schedule":"daily"}`),
			},
		},
		{
			name: "invalid working_dir relative",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-14", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily","working_dir":"relative/path"}`),
			},
		},
		{
			name: "invalid run_user",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-15", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily","run_user":"root;id"}`),
			},
		},
		{
			name: "unknown field",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-16", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily","unknown":1}`),
			},
		},
		{
			name: "null persistent field",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-17", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule":"daily","persistent":null}`),
			},
		},
		{
			name: "null schedule_type field",
			in: workload.CreateInput{
				ServerID: "srv-1", Slug: "tm-bad-18", Name: "Bad", Type: workload.TypeSystemdTimer,
				Spec: json.RawMessage(`{"exec_start":"/bin/true","schedule_type":null,"schedule":"daily"}`),
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), tc.in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}
