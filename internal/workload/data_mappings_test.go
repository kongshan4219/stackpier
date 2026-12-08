package workload_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func setupDataMappingTestEnv(t *testing.T) (*sql.DB, *workload.Service, string, string) {
	t.Helper()
	db := openTestDB(t)
	srvID := "srv-dm-1"
	artID := "art-dm-1"
	seedServer(t, db, srvID, "online")
	seedArtifact(t, db, artID)
	svc := workload.NewService(db, nil, absentDraftDirectory)
	return db, svc, srvID, artID
}

func TestDataMappings_StrictJSONDecoding(t *testing.T) {
	t.Parallel()

	t.Run("create rejects data_mappings_json alias and null values", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "alias data_mappings_json",
				body: `{"server_id":"s1","slug":"app","name":"App","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings_json":{"file":["a:b"]}}`,
			},
			{
				name: "explicit null data_mappings",
				body: `{"server_id":"s1","slug":"app","name":"App","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":null}`,
			},
			{
				name: "null file array",
				body: `{"server_id":"s1","slug":"app","name":"App","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":null}}`,
			},
			{
				name: "null directory array",
				body: `{"server_id":"s1","slug":"app","name":"App","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"directory":null}}`,
			},
			{
				name: "null element in file array",
				body: `{"server_id":"s1","slug":"app","name":"App","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["a:b",null]}}`,
			},
			{
				name: "unknown nested key",
				body: `{"server_id":"s1","slug":"app","name":"App","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"files":["a:b"]}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var in workload.CreateInput
				err := json.Unmarshal([]byte(tc.body), &in)
				var appErr *apperr.AppError
				if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest || appErr.Code != apperr.CodeValidationError {
					t.Fatalf("Unmarshal(%s) err = %v, want 400 VALIDATION_ERROR", tc.name, err)
				}
			})
		}
	})

	t.Run("patch rejects null and alias, distinguishes omitted vs empty object", func(t *testing.T) {
		for _, body := range []string{
			`{"data_mappings":null}`,
			`{"data_mappings_json":{}}`,
			`{"data_mappings":{"file":null}}`,
		} {
			var in workload.PatchInput
			err := json.Unmarshal([]byte(body), &in)
			var appErr *apperr.AppError
			if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest || appErr.Code != apperr.CodeValidationError {
				t.Fatalf("Patch Unmarshal(%s) err = %v, want 400 VALIDATION_ERROR", body, err)
			}
		}

		var omitted workload.PatchInput
		if err := json.Unmarshal([]byte(`{"name":"Renamed"}`), &omitted); err != nil {
			t.Fatalf("Patch omitted failed: %v", err)
		}
		if omitted.DataMappings != nil {
			t.Fatalf("omitted.DataMappings = %+v, want nil", omitted.DataMappings)
		}

		var cleared workload.PatchInput
		if err := json.Unmarshal([]byte(`{"data_mappings":{}}`), &cleared); err != nil {
			t.Fatalf("Patch empty object failed: %v", err)
		}
		if cleared.DataMappings == nil || len(cleared.DataMappings.File) != 0 || len(cleared.DataMappings.Directory) != 0 {
			t.Fatalf("cleared.DataMappings = %+v, want non-nil empty", cleared.DataMappings)
		}
	})
}

func TestDataMappings_ValidationAndCollisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, svc, srvID, artID := setupDataMappingTestEnv(t)
	_ = db

	makeCreate := func(slug, typ string, spec string, dm *workload.DataMappings) workload.CreateInput {
		return workload.CreateInput{
			ServerID:     srvID,
			Slug:         slug,
			Name:         slug,
			Type:         typ,
			Spec:         json.RawMessage(spec),
			DataMappings: dm,
		}
	}

	svcSpec := `{"exec_start":"/usr/bin/env"}`
	binSpec := `{"artifact_id":"` + artID + `","config_files":[{"path":"conf/app.toml","content":"a=1"}]}`
	compSpec := `{"compose_yaml":"services:\n  app:\n    image: alpine:3.20\n"}`
	timerSpec := `{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"hourly"}`

	badCases := []struct {
		name string
		typ  string
		spec string
		dm   workload.DataMappings
	}{
		{"no colon", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"no-colon"}}},
		{"multiple colons", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:b:c"}}},
		{"empty source", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{":config/a"}}},
		{"empty dest", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:"}}},
		{"control char", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a\nb:config/a"}}},
		{"nul byte", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a\x00:config/a"}}},
		{"backslash", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{`a\b:config/a`}}},
		{"empty segment src", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a//b:config/a"}}},
		{"empty segment dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:config//a"}}},
		{"trailing slash dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{Directory: []string{"dir:config/"}}},
		{"root src", workload.TypeSystemdService, svcSpec, workload.DataMappings{Directory: []string{"/:config"}}},
		{"dot src", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"./a:config/a"}}},
		{"dotdot src", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"../a:config/a"}}},
		{"dot dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:./config/a"}}},
		{"dotdot dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:config/../a"}}},
		{"absolute remote dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:/etc/app.yaml"}}},
		{"duplicate dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:config/a", "b:config/a"}}},
		{"file and dir same dst", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:config"}, Directory: []string{"d:config"}}},
		{"parent-child overlap", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:config/app.yaml"}, Directory: []string{"d:config"}}},
		{"managed .env", workload.TypeSystemdService, svcSpec, workload.DataMappings{File: []string{"a:.env"}}},
		{"managed .stackpier private", workload.TypeDockerCompose, compSpec, workload.DataMappings{File: []string{"a:.stackpier.tmp.123"}}},
		{"managed binary current", workload.TypeBinary, binSpec, workload.DataMappings{File: []string{"a:current"}}},
		{"managed binary releases", workload.TypeBinary, binSpec, workload.DataMappings{Directory: []string{"d:releases"}}},
		{"managed binary releases child", workload.TypeBinary, binSpec, workload.DataMappings{File: []string{"a:releases/v1/bin"}}},
		{"managed binary config_files exact", workload.TypeBinary, binSpec, workload.DataMappings{File: []string{"a:conf/app.toml"}}},
		{"managed binary config_files parent dir", workload.TypeBinary, binSpec, workload.DataMappings{Directory: []string{"d:conf"}}},
		{"managed compose.yaml", workload.TypeDockerCompose, compSpec, workload.DataMappings{File: []string{"a:compose.yaml"}}},
		{"managed timer run.sh", workload.TypeSystemdTimer, timerSpec, workload.DataMappings{File: []string{"a:run.sh"}}},
	}

	for i, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			dm := tc.dm
			_, err := svc.Create(ctx, makeCreate("bad-"+string(rune('a'+i/26))+string(rune('a'+i%26)), tc.typ, tc.spec, &dm))
			var appErr *apperr.AppError
			if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest || appErr.Code != apperr.CodeValidationError {
				t.Fatalf("Create(%s) err = %v, want 400 VALIDATION_ERROR", tc.name, err)
			}
		})
	}

	// Sibling prefix paths (config vs config2) and absolute local source must be allowed.
	validDM := workload.DataMappings{
		File:      []string{"/etc/seed/app.yaml:config/app.yaml", "other.yaml:config2/other.yaml"},
		Directory: []string{"templates:assets"},
	}
	w, err := svc.Create(ctx, makeCreate("good-bin", workload.TypeBinary, binSpec, &validDM))
	if err != nil {
		t.Fatalf("Create valid data_mappings failed: %v", err)
	}
	if !slices.Equal(w.DataMappings.File, validDM.File) || !slices.Equal(w.DataMappings.Directory, validDM.Directory) {
		t.Fatalf("created DataMappings = %+v, want %+v", w.DataMappings, validDM)
	}

	// Patching spec.config_files to collide with existing data_mappings must fail.
	collidingSpec := json.RawMessage(`{"artifact_id":"` + artID + `","config_files":[{"path":"assets/sub.conf","content":"x=1"}]}`)
	if _, err := svc.Patch(ctx, w.ID, workload.PatchInput{Spec: &collidingSpec}); err == nil {
		t.Fatal("Patch spec.config_files colliding with existing data_mappings succeeded, want 400 VALIDATION_ERROR")
	}
}

func TestDataMappings_LifecycleRefsAndSameSlugResiduals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, svc, srvID, _ := setupDataMappingTestEnv(t)

	// 1. Create with mappings -> targets created as configured_only, refs active=1, detached=0.
	dm1 := workload.DataMappings{
		File:      []string{"seed/a.yaml:config/a.yaml"},
		Directory: []string{"seed/dir:data"},
	}
	w, err := svc.Create(ctx, workload.CreateInput{
		ServerID:     srvID,
		Slug:         "svc-map",
		Name:         "Svc Map",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/bin/true"}`),
		DataMappings: &dm1,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if w.ConfigRevision != 1 {
		t.Fatalf("ConfigRevision = %d, want 1", w.ConfigRevision)
	}

	// Verify JSON serialization exposes data_mappings and NOT data_mappings_json.
	encoded, err := json.Marshal(w)
	if err != nil {
		t.Fatalf("Marshal workload: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(encoded, &obj); err != nil {
		t.Fatalf("Unmarshal workload map: %v", err)
	}
	if _, ok := obj["data_mappings"]; !ok {
		t.Fatalf("workload JSON missing data_mappings: %s", string(encoded))
	}
	if _, hasAlias := obj["data_mappings_json"]; hasAlias {
		t.Fatalf("workload JSON must not expose data_mappings_json: %s", string(encoded))
	}

	// Simulate target /opt/stackpier/workloads/svc-map/config/a.yaml was synced.
	targetA := "/opt/stackpier/workloads/svc-map/config/a.yaml"
	if _, err := db.ExecContext(ctx, `UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE workload_mapping_targets SET sync_state='synced', last_synced_at='2026-01-01T00:00:00+08:00' WHERE server_id=? AND target_path=?`, srvID, targetA); err != nil {
		t.Fatalf("mark targetA synced: %v", err)
	}

	// 2. Patch omitting data_mappings keeps original mappings and increments config_revision.
	newName := "Svc Map v2"
	w, err = svc.Patch(ctx, w.ID, workload.PatchInput{Name: &newName})
	if err != nil {
		t.Fatalf("Patch name: %v", err)
	}
	if !slices.Equal(w.DataMappings.File, dm1.File) || !slices.Equal(w.DataMappings.Directory, dm1.Directory) {
		t.Fatalf("Patch omitted data_mappings mutated it: %+v", w.DataMappings)
	}
	if w.ConfigRevision != 2 {
		t.Fatalf("ConfigRevision = %d, want 2", w.ConfigRevision)
	}

	// 3. Patch replacing data_mappings with {} deactivates old refs and preserves synced state.
	empty := workload.DataMappings{}
	w, err = svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &empty})
	if err != nil {
		t.Fatalf("Patch clear data_mappings: %v", err)
	}
	if len(w.DataMappings.File) != 0 || len(w.DataMappings.Directory) != 0 {
		t.Fatalf("cleared DataMappings = %+v, want empty", w.DataMappings)
	}
	var activeCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_refs WHERE workload_id=? AND active=1`, w.ID).Scan(&activeCount); err != nil {
		t.Fatalf("count active refs: %v", err)
	}
	if activeCount != 0 {
		t.Fatalf("active refs after clear = %d, want 0", activeCount)
	}
	var stateA string
	if err := db.QueryRowContext(ctx, `SELECT sync_state FROM workload_mapping_targets WHERE server_id=? AND target_path=?`, srvID, targetA).Scan(&stateA); err != nil {
		t.Fatalf("query stateA: %v", err)
	}
	if stateA != workload.MappingSyncStateSynced {
		t.Fatalf("stateA after clear = %q, want synced", stateA)
	}

	// Re-adding targetA must keep sync_state='synced' and reactivate ref.
	dm2 := workload.DataMappings{File: []string{"seed/a2.yaml:config/a.yaml"}}
	w, err = svc.Patch(ctx, w.ID, workload.PatchInput{DataMappings: &dm2})
	if err != nil {
		t.Fatalf("Patch re-add targetA: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT sync_state FROM workload_mapping_targets WHERE server_id=? AND target_path=?`, srvID, targetA).Scan(&stateA); err != nil {
		t.Fatalf("query stateA after re-add: %v", err)
	}
	if stateA != workload.MappingSyncStateSynced {
		t.Fatalf("stateA after re-add = %q, want synced", stateA)
	}

	// 4. force_local=true delete marks refs active=0, detached=1 and retains targets.
	if err := svc.Delete(ctx, w.ID, true); err != nil {
		t.Fatalf("Delete force_local: %v", err)
	}
	var active, detached int
	if err := db.QueryRowContext(ctx, `
		SELECT r.active, r.detached
		FROM workload_mapping_refs r
		JOIN workload_mapping_targets t ON t.id = r.target_id
		WHERE t.server_id=? AND t.target_path=? AND r.workload_id=?`,
		srvID, targetA, w.ID,
	).Scan(&active, &detached); err != nil {
		t.Fatalf("query ref after force_local delete: %v", err)
	}
	if active != 0 || detached != 1 {
		t.Fatalf("ref after force_local delete: active=%d detached=%d, want 0,1", active, detached)
	}

	// 5. Same-slug creation is blocked with 409 CONFLICT (namespace_residuals_exist + paths[]) while targetA is synced and not deleted.
	_, err = svc.Create(ctx, workload.CreateInput{
		ServerID: srvID,
		Slug:     "svc-map",
		Name:     "Recreate",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	})
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != apperr.CodeConflict {
		t.Fatalf("same-slug Create with synced residual err = %v, want 409 CONFLICT", err)
	}
	details, _ := appErr.Details.(map[string]any)
	if details["reason"] != "namespace_residuals_exist" {
		t.Fatalf("same-slug residual details.reason = %v, want namespace_residuals_exist", details["reason"])
	}
	paths, _ := details["paths"].([]string)
	if !slices.Equal(paths, []string{targetA}) {
		t.Fatalf("same-slug residual details.paths = %v, want [%s]", paths, targetA)
	}

	// 6. Once targetA remote deletion is confirmed ('deleted' or 'absent'), same-slug Create succeeds.
	if _, err := db.ExecContext(ctx, `UPDATE workload_mapping_targets SET last_delete_result='deleted', last_delete_at='2026-01-02T00:00:00+08:00' WHERE server_id=? AND target_path=?`, srvID, targetA); err != nil {
		t.Fatalf("mark targetA deleted: %v", err)
	}
	recreated, err := svc.Create(ctx, workload.CreateInput{
		ServerID: srvID,
		Slug:     "svc-map",
		Name:     "Recreated",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	})
	if err != nil {
		t.Fatalf("Create after residual deleted failed: %v", err)
	}
	if recreated.Slug != "svc-map" {
		t.Fatalf("recreated slug = %q, want svc-map", recreated.Slug)
	}

	// 7. Untouched draft delete sets active=0, detached=0 and does not block same-slug recreate.
	dmDraft := workload.DataMappings{File: []string{"seed/d.yaml:config/d.yaml"}}
	draft, err := svc.Create(ctx, workload.CreateInput{
		ServerID:     srvID,
		Slug:         "draft-slug",
		Name:         "Draft",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/bin/true"}`),
		DataMappings: &dmDraft,
	})
	if err != nil {
		t.Fatalf("Create draft: %v", err)
	}
	if err := svc.Delete(ctx, draft.ID, false); err != nil {
		t.Fatalf("Delete draft: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT active, detached FROM workload_mapping_refs WHERE workload_id=?`, draft.ID).Scan(&active, &detached); err != nil {
		t.Fatalf("query draft ref: %v", err)
	}
	if active != 0 || detached != 0 {
		t.Fatalf("draft delete ref: active=%d detached=%d, want 0,0", active, detached)
	}
	if _, err := svc.Create(ctx, workload.CreateInput{
		ServerID: srvID,
		Slug:     "draft-slug",
		Name:     "Draft Recreated",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	}); err != nil {
		t.Fatalf("recreate after configured_only draft delete failed: %v", err)
	}

	// 8. DeleteTx (normal remove) deactivates refs without detaching; unknown residual also blocks recreate until absent.
	dmUnknown := workload.DataMappings{Directory: []string{"seed/u:data"}}
	wu, err := svc.Create(ctx, workload.CreateInput{
		ServerID:     srvID,
		Slug:         "unk-slug",
		Name:         "Unk",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/bin/true"}`),
		DataMappings: &dmUnknown,
	})
	if err != nil {
		t.Fatalf("Create unk-slug: %v", err)
	}
	targetU := "/opt/stackpier/workloads/unk-slug/data"
	if _, err := db.ExecContext(ctx, `UPDATE workload_mapping_targets SET sync_state='unknown' WHERE server_id=? AND target_path=?`, srvID, targetU); err != nil {
		t.Fatalf("mark targetU unknown: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := svc.DeleteTx(ctx, tx, wu.ID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("DeleteTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit DeleteTx: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT active, detached FROM workload_mapping_refs WHERE workload_id=?`, wu.ID).Scan(&active, &detached); err != nil {
		t.Fatalf("query wu ref: %v", err)
	}
	if active != 0 || detached != 0 {
		t.Fatalf("DeleteTx ref: active=%d detached=%d, want 0,0", active, detached)
	}
	if _, err := svc.Create(ctx, workload.CreateInput{
		ServerID: srvID,
		Slug:     "unk-slug",
		Name:     "Unk Recreate",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	}); !errors.As(err, &appErr) || appErr.Status != http.StatusConflict {
		t.Fatalf("recreate with unknown residual err = %v, want 409 CONFLICT", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE workload_mapping_targets SET last_delete_result='absent', last_delete_at='2026-01-03T00:00:00+08:00' WHERE server_id=? AND target_path=?`, srvID, targetU); err != nil {
		t.Fatalf("mark targetU absent: %v", err)
	}
	if _, err := svc.Create(ctx, workload.CreateInput{
		ServerID: srvID,
		Slug:     "unk-slug",
		Name:     "Unk Recreate OK",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	}); err != nil {
		t.Fatalf("recreate after absent failed: %v", err)
	}

	// 9. Cross-workload active mapping overlap on same server is rejected with 400 VALIDATION_ERROR.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workload_mapping_targets(id, server_id, target_path, kind, workload_slug, sync_state, first_seen_at)
		VALUES ('tgt-cross', ?, '/opt/stackpier/workloads/cross-new/shared', 'directory', 'other', 'configured_only', '2026-01-01T00:00:00+08:00')`,
		srvID,
	); err != nil {
		t.Fatalf("seed cross target: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workload_mapping_refs(target_id, workload_id, workload_slug, workload_name, raw_mapping, active, detached, updated_at)
		VALUES ('tgt-cross', 'wl-other', 'other', 'Other', 'src:shared', 1, 0, '2026-01-01T00:00:00+08:00')`,
	); err != nil {
		t.Fatalf("seed cross ref: %v", err)
	}
	dmCross := workload.DataMappings{File: []string{"a:shared/file.txt"}}
	_, err = svc.Create(ctx, workload.CreateInput{
		ServerID:     srvID,
		Slug:         "cross-new",
		Name:         "Cross New",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/bin/true"}`),
		DataMappings: &dmCross,
	})
	if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest || appErr.Code != apperr.CodeValidationError {
		t.Fatalf("cross-workload overlap err = %v, want 400 VALIDATION_ERROR", err)
	}
	crossDetails, _ := appErr.Details.(map[string]any)
	if crossDetails["reason"] != "cross_workload_path_conflict" {
		t.Fatalf("cross-workload details.reason = %v, want cross_workload_path_conflict", crossDetails["reason"])
	}
}
