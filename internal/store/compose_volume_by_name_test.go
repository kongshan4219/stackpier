package store

import (
	"slices"
	"testing"
)

func TestComposeVolumeConfirmByNameHistory(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	const name = "explicit-engine-name"
	// Do not borrow a legacy instance receipt when a later up reuses its name.
	volumeOK(t, l.Prepare(ctx, "legacy", 1, []ComposeVolumeIntent{{LogicalName: "data", ActualName: name}}))
	volumeOK(t, l.Confirm(ctx, "legacy", []ComposeVolumeReceipt{{LogicalName: "data", ActualName: name, Instance: "old-instance"}}))
	var pending []ComposeVolumePending
	var external []ComposeVolumeInstance
	// A later up may see a replacement under the same name. Neither up can
	// attest its instance; changing the logical key or role cannot resolve it.
	for i, run := range []struct{ id, key, role string }{
		{"a", "data", "managed"}, {"b", "replacement", "managed"}, {"c", "shared", "external"}, {"d", "managed-again", "managed"},
	} {
		intent := ComposeVolumeIntent{LogicalName: run.key, ActualName: name, External: run.role == "external"}
		volumeOK(t, l.Prepare(ctx, run.id, i+1, []ComposeVolumeIntent{intent}))
		volumeOK(t, l.ConfirmByName(ctx, run.id))
		var actual, role, instance string
		var confirmed bool
		volumeOK(t, db.QueryRowContext(ctx, `SELECT actual_name, role, instance, confirmed
			FROM compose_volume_items JOIN compose_volume_attempts USING (workload_id,attempt_id)
			WHERE workload_id=? AND attempt_id=? AND logical_name=?`, "w", run.id, run.key).Scan(&actual, &role, &instance, &confirmed))
		if !confirmed || actual != name || role != run.role || instance != "" {
			t.Fatalf("%s: confirmed=%t name=%q role=%q instance=%q", run.id, confirmed, actual, role, instance)
		}
		if intent.External {
			external = append(external, ComposeVolumeInstance{ActualName: name})
		} else {
			pending = append(pending, ComposeVolumePending{AttemptID: run.id, Revision: i + 1, LogicalName: run.key, ActualName: name})
		}
		if s := volumeSnapshot(t, l); !s.OriginComplete || s.Complete || len(s.Managed) != 0 || !slices.Equal(s.Pending, pending) || !slices.Equal(s.External, external) {
			t.Fatalf("%s: unsafe legacy projection: %+v", run.id, s)
		}
	}
}

func TestComposeVolumeConfirmByNameLiveAttempt(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	items := []ComposeVolumeIntent{{LogicalName: "data", ActualName: "custom"}}
	volumeOK(t, l.Prepare(ctx, "action", 1, items))
	recovered := NewComposeVolumeLedger(db, "w", "unix:///a", "E")
	if recovered.ConfirmByName(ctx, "action") == nil || l.ConfirmByName(ctx, "wrong") == nil {
		t.Fatal("confirmed without the matching live attempt")
	}
	volumeOK(t, l.ConfirmByName(ctx, "action"))
	if l.ConfirmByName(ctx, "action") == nil {
		t.Fatal("replayed confirmation")
	}
	volumeOK(t, l.Prepare(ctx, "retry", 2, items))
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='other' WHERE id='w'`)
	if l.ConfirmByName(ctx, "retry") == nil {
		t.Fatal("confirmed on changed Engine binding")
	}
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='E' WHERE id='w'`)
	if l.ConfirmByName(ctx, "retry") == nil {
		t.Fatal("failed confirmation did not consume the token")
	}
	var confirmed bool
	volumeOK(t, db.QueryRowContext(ctx, `SELECT confirmed FROM compose_volume_attempts WHERE workload_id='w' AND attempt_id='retry'`).Scan(&confirmed))
	if confirmed {
		t.Fatal("failed confirmation persisted")
	}
}
