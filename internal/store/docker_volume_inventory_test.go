package store

import (
	"database/sql"
	"errors"
	"testing"
)

const (
	first  = "2026-12-01T10:00:00.000000000+08:00"
	second = "2026-12-01T10:00:01.000000000+08:00"
	third  = "2026-12-01T10:00:02.000000000+08:00"
	fourth = "2026-12-01T10:00:03.000000000+08:00"
)

func onlyInventoryVolume(t *testing.T, db *sql.DB, server string) DockerVolume {
	t.Helper()
	vs, err := ListM5FixtureDockerVolumes(t.Context(), db, server)
	volumeOK(t, err)
	if len(vs) != 1 {
		t.Fatalf("volumes = %+v, want one", vs)
	}
	return vs[0]
}

func TestInventoryActualMountsOnlyAndHistorySurvives(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	mounts := []VolumeMount{{"c", "data", "/ro", true}, {"c", "data", "/rw", false}}
	if err := RecordVolumeMounts(ctx, db, fixtureProject, mounts, first); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("bound draft = %v", err)
	}
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1 WHERE id='w'`)
	volumeOK(t, l.Prepare(ctx, "declared", 1, []ComposeVolumeIntent{{LogicalName: "log", ActualName: "never-mounted", External: true}}))
	if vs, err := ListM5FixtureDockerVolumes(ctx, db, "server"); err != nil || len(vs) != 0 {
		t.Fatalf("declaration became history: %+v %v", vs, err)
	}
	if err := RecordVolumeMounts(ctx, db, fixtureProject, []VolumeMount{mounts[0], {}}, first); err == nil {
		t.Fatal("committed invalid mount batch")
	}
	if vs, err := ListM5FixtureDockerVolumes(ctx, db, "server"); err != nil || len(vs) != 0 {
		t.Fatalf("partial observation: %+v %v", vs, err)
	}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, second))
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, first))
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, second))
	volumeExec(t, db, insertVolumeDraft, "other", "two")
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1,compose_endpoint='unix:///a',compose_engine_id='E' WHERE id='other'`)
	volumeOK(t, RecordVolumeMounts(ctx, db, VolumeProject{"other", "server", "unix:///a", "E"}, []VolumeMount{{"b", "data", "/backup", true}}, third))
	v := onlyInventoryVolume(t, db, "server")
	if v.ID == "" || v.ID == v.Name || v.Name != "data" || len(v.Mounts) != 3 || v.FirstSeenAt != first || v.LastSeenAt != third || v.State != "in_use" || v.LastCheckedAt != "" {
		t.Fatalf("observations: %+v", v)
	}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, nil, third))
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, second))
	v = onlyInventoryVolume(t, db, "server")
	for _, m := range v.Mounts {
		if m.Current != (m.WorkloadID == "other") {
			t.Fatalf("stale scan changed current user: %+v", m)
		}
	}
	volumeExec(t, db, `DELETE FROM workloads`)
	v, err := GetDockerVolume(ctx, db, "server", v.ID)
	volumeOK(t, err)
	seen := map[string]bool{}
	for _, m := range v.Mounts {
		seen[m.Destination] = m.ReadOnly
		if m.Current {
			t.Fatal("removed workload still marked as a current user")
		}
		if m.WorkloadID == "w" && (m.ContainerID != "c" || m.ProjectName != "stackpier-s" || m.FirstSeenAt != first || m.LastSeenAt != second) {
			t.Fatalf("lost historical user: %+v", m)
		}
	}
	if len(seen) != 3 || !seen["/ro"] || seen["/rw"] || !seen["/backup"] {
		t.Fatalf("historical destinations: %+v", v.Mounts)
	}
	volumeOK(t, RecordVolumeDeleteResult(ctx, db, "server", v.ID, "absent", "deleted", fourth))
	volumeExec(t, db, `DELETE FROM servers WHERE id='server'`)
	if _, err := GetDockerVolume(ctx, db, "server", v.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted server lookup: %v", err)
	}
	for _, table := range []string{"docker_volumes", "docker_volume_mounts", "docker_volume_mount_scans", "docker_volume_roles", "docker_volume_delete_results"} {
		var n int
		volumeOK(t, db.QueryRow(`SELECT count(*) FROM `+table).Scan(&n))
		if n != 0 {
			t.Fatalf("%s retained %d rows", table, n)
		}
	}
}

func TestInventorySeparatesServerEndpointEngine(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	volumeOK(t, l.Prepare(ctx, "veto", 1, []ComposeVolumeIntent{{LogicalName: "data", ActualName: "same", External: true}}))
	mounts := []VolumeMount{{"c", "same", "/data", false}}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, first))
	original := onlyInventoryVolume(t, db, "server")
	if !original.External {
		t.Fatal("missing veto")
	}
	volumeExec(t, db, `UPDATE workloads SET compose_endpoint='unix:///b'`)
	volumeOK(t, RecordVolumeMounts(ctx, db, VolumeProject{"w", "server", "unix:///b", "E"}, mounts, second))
	volumeExec(t, db, `UPDATE workloads SET compose_endpoint='unix:///a',compose_engine_id='F'`)
	volumeOK(t, RecordVolumeMounts(ctx, db, VolumeProject{"w", "server", "unix:///a", "F"}, mounts, second))
	vs, err := ListM5FixtureDockerVolumes(ctx, db, "server")
	volumeOK(t, err)
	if len(vs) != 3 {
		t.Fatalf("scopes collapsed: %+v", vs)
	}
	for _, v := range vs {
		if v.ID != original.ID && v.External {
			t.Fatalf("leaked veto: %+v", v)
		}
		if len(v.Mounts) != 1 || v.Mounts[0].Current != (v.EngineID == "F") {
			t.Fatalf("changed binding retained a current user: %+v", v)
		}
	}
	volumeExec(t, db, `INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s2','S2','unused','unused','password','','now','now')`)
	volumeExec(t, db, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at,deployed_revision,compose_endpoint,compose_engine_id) VALUES ('w2','s2','s','App','docker_compose','{}','running','now','now',1,'unix:///a','E')`)
	volumeOK(t, RecordVolumeMounts(ctx, db, VolumeProject{"w2", "s2", "unix:///a", "E"}, mounts, first))
	copy := onlyInventoryVolume(t, db, "s2")
	if copy.ID == original.ID || copy.External {
		t.Fatalf("server scope: %+v", copy)
	}
	for _, id := range []string{original.ID, "same", ""} {
		if _, err := GetDockerVolume(ctx, db, "s2", id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("unscoped lookup: %q %v", id, err)
		}
		if err := SetVolumeState(ctx, db, "s2", id, "absent", second); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("unscoped state: %v", err)
		}
		if err := RecordVolumeDeleteResult(ctx, db, "s2", id, "absent", "deleted", second); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("unscoped delete: %v", err)
		}
	}
}

func TestInventoryDeployCompletionAndPermanentExternal(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	intent := []ComposeVolumeIntent{{LogicalName: "data", ActualName: "shared"}}
	mounts := []VolumeMount{{"c", "shared", "/data", false}}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, first))
	prepare := func(id string) {
		t.Helper()
		volumeExec(t, db, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES(?,'server','w','deploy','running','now')`, id)
		volumeOK(t, l.Prepare(ctx, id, 1, intent))
		volumeOK(t, l.ConfirmByName(ctx, id))
	}
	finish := func(id, status string, commit bool) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		volumeOK(t, err)
		defer tx.Rollback()
		volumeOK(t, RecordVolumeMountsTx(ctx, tx, fixtureProject, mounts, second))
		_, err = tx.Exec(`UPDATE tasks SET status=? WHERE id=?`, status, id)
		volumeOK(t, err)
		if commit {
			volumeOK(t, tx.Commit())
		}
	}
	prepare("fail")
	finish("fail", "failed", true)
	if v := onlyInventoryVolume(t, db, "server"); v.Managed {
		t.Fatal("failed task granted delete permission")
	}
	prepare("ok")
	finish("ok", "succeeded", false)
	if v := onlyInventoryVolume(t, db, "server"); v.Managed {
		t.Fatal("rolled-back success published permissions")
	}
	finish("ok", "succeeded", true)
	if v := onlyInventoryVolume(t, db, "server"); !v.Managed || v.External {
		t.Fatalf("missing successful role: %+v", v)
	}
	volumeExec(t, db, insertVolumeDraft, "two", "two")
	l2 := NewComposeVolumeLedger(db, "two", "unix:///a", "E")
	volumeOK(t, l2.BindFresh(ctx))
	volumeOK(t, l2.Prepare(ctx, "abandoned", 1, []ComposeVolumeIntent{{LogicalName: "alias", ActualName: "shared", External: true}}))
	volumeExec(t, db, `DELETE FROM workloads WHERE id='two'`)
	prepare("later")
	finish("later", "succeeded", true)
	volumeExec(t, db, `DELETE FROM workloads`)
	if v := onlyInventoryVolume(t, db, "server"); v.Managed || !v.External {
		t.Fatalf("successful retry overrode historical veto: %+v", v)
	}
}

func TestInventoryWholeEngineCheckEndsCurrentMounts(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	mounts := []VolumeMount{{"c", "data", "/data", true}, {"c", "cache", "/cache", false}}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, second))
	vs, err := ListM5FixtureDockerVolumes(ctx, db, "server")
	volumeOK(t, err)
	if len(vs) != 2 {
		t.Fatalf("volumes: %+v", vs)
	}
	for _, v := range vs {
		check := func(want bool, seenAt string) {
			t.Helper()
			actual, err := GetDockerVolume(ctx, db, "server", v.ID)
			volumeOK(t, err)
			if len(actual.Mounts) != 1 || actual.Mounts[0].Current != want || actual.Mounts[0].LastSeenAt != seenAt || actual.Mounts[0].FirstSeenAt != second {
				t.Fatalf("mounts after %s check: %+v", v.Name, actual.Mounts)
			}
		}
		check(true, second)
		volumeOK(t, SetVolumeState(ctx, db, "server", v.ID, "unused", first))
		check(true, second) // older than this mount
		if v.Name == "cache" {
			volumeOK(t, SetVolumeState(ctx, db, "server", v.ID, "unused", third))
		} else {
			volumeOK(t, RecordVolumeDeleteResult(ctx, db, "server", v.ID, "absent", "deleted", third))
		}
		check(false, second)
		// Later platform-external use or an incomplete check cannot resurrect
		// an old project mount. Only another real project observation can.
		volumeOK(t, SetVolumeState(ctx, db, "server", v.ID, "unknown", fourth))
		check(false, second)
		volumeOK(t, SetVolumeState(ctx, db, "server", v.ID, "in_use", "2026-12-01T10:00:04+08:00"))
		check(false, second)
	}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, "2026-12-01T10:00:05+08:00"))
	vs, err = ListM5FixtureDockerVolumes(ctx, db, "server")
	volumeOK(t, err)
	for _, v := range vs {
		if !v.Mounts[0].Current || v.Mounts[0].FirstSeenAt != second {
			t.Fatalf("missing re-observation: %+v", v)
		}
	}
}

func TestInventoryOrdersObservationsAndRetainsLastComplete(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	mounts := []VolumeMount{{"c", "data", "/data", true}}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, first))
	id := onlyInventoryVolume(t, db, "server").ID
	set := func(state, at string) { t.Helper(); volumeOK(t, SetVolumeState(ctx, db, "server", id, state, at)) }
	check := func(state, last, at string) {
		t.Helper()
		v, err := GetDockerVolume(ctx, db, "server", id)
		volumeOK(t, err)
		if v.State != state || v.LastCheckedState != last || v.LastCheckedAt != at {
			t.Fatalf("state: %+v", v)
		}
	}
	set("unused", third)
	set("in_use", first)
	set("unknown", second)
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, second))
	check("unused", "unused", third)
	set("unknown", fourth)
	check("unknown", "unused", third)
	set("absent", "2026-12-01T02:00:03.000000001Z")
	check("absent", "absent", "2026-12-01T10:00:03.000000001+08:00")
	set("in_use", fourth)
	check("absent", "absent", "2026-12-01T10:00:03.000000001+08:00")
	v := onlyInventoryVolume(t, db, "server")
	if v.LastDeleteResult != "" {
		t.Fatal("remote absence fabricated a delete result")
	}
	volumeOK(t, RecordVolumeDeleteResult(ctx, db, "server", id, "unknown", "unknown", second))
	volumeOK(t, RecordVolumeDeleteResult(ctx, db, "server", id, "in_use", "in_use", first))
	v = onlyInventoryVolume(t, db, "server")
	if v.LastDeleteResult != "unknown" || v.LastDeleteAt != second {
		t.Fatalf("delete timeout receipt: %+v", v)
	}
	// The state and bounded receipt are one transaction. Failure to append
	// the receipt cannot leave a spurious absent state (nor erase prior checks).
	set("in_use", "2026-12-01T10:00:04+08:00")
	volumeExec(t, db, `CREATE TRIGGER fail_receipt BEFORE INSERT ON docker_volume_delete_results BEGIN SELECT RAISE(ABORT,'receipt failed'); END`)
	if err := RecordVolumeDeleteResult(ctx, db, "server", id, "absent", "deleted", "2026-12-01T10:00:05+08:00"); err == nil {
		t.Fatal("expected injected failure")
	}
	check("in_use", "in_use", "2026-12-01T10:00:04.000000000+08:00")
	if SetVolumeState(ctx, db, "server", id, "bogus", third) == nil || SetVolumeState(ctx, db, "server", id, "absent", "tomorrow") == nil || RecordVolumeDeleteResult(ctx, db, "server", id, "unknown", "raw stderr", third) == nil {
		t.Fatal("invalid inventory observation accepted")
	}
}
