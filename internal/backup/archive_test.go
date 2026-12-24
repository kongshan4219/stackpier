package backup

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestSharedArchiveRecoversOneMemberFromSecondDisk(t *testing.T) {
	for _, compression := range []string{"none", "gzip"} {
		t.Run(compression, func(t *testing.T) {
			db, cfg := libraryFixture(t)
			ctx := t.Context()
			l, err := OpenLibrary(ctx, db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			plan, batch := uuid.NewString(), uuid.NewString()
			members := map[string]string{}
			rule := Rule{ID: uuid.NewString(), Compression: compression, MemberIDs: []string{"a", "b"}, DestinationIDs: []string{"disk"}}
			for _, key := range rule.MemberIDs {
				r, e := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), key+"-SECRET")
				if e != nil {
					t.Fatal(e)
				}
				members[key] = r.ID
			}
			obj, err := l.Archive(ctx, plan, batch, rule, members)
			if err != nil {
				t.Fatal(err)
			}
			copy, err := l.Copy(ctx, obj.ID, "disk")
			if err != nil {
				t.Fatal(err)
			}
			r, err := l.openReader(ctx, members["a"], copy.ID, "read")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			file, err := r.OpenFile("payload", "all_databases.sql")
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(file)
			file.Close()
			if err != nil || string(data) != "a-SECRET" {
				t.Fatalf("%q %v", data, err)
			}
			if _, err = r.OpenFile("payload", "../"+members["b"]+"/payload/all_databases.sql"); err == nil {
				t.Fatal("read other member")
			}
			if err = os.Truncate(filepath.Join(cfg.WorkloadBackupDir, obj.Path, memberArchivePath(members["a"], compression)), 16); err != nil {
				t.Fatal(err)
			}
			if rd, e := l.openReader(ctx, members["a"], obj.ID, "read"); e == nil {
				rd.Close()
				t.Fatal("accepted truncated archive")
			}
			readSample(t, l, members["b"], "b-SECRET")
		})
	}
}

// A sync destination proves local readability only. No external service is
// involved and a successful copy says nothing about remote synchronization.
func TestSyncDirectoryLocalCopyAndOfflineRecovery(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	dest := &cfg.BackupDestinations[0]
	dest.Kind, dest.ID = "sync", "local-sync"
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	plan, batch := uuid.NewString(), uuid.NewString()
	rule := Rule{ID: uuid.NewString(), Compression: "gzip", MemberIDs: []string{"first", "second"}, DestinationIDs: []string{dest.ID}}
	members := map[string]string{}
	for _, name := range rule.MemberIDs {
		r, e := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), name)
		if e != nil {
			t.Fatal(e)
		}
		members[name] = r.ID
	}
	pack, err := l.Archive(ctx, plan, batch, rule, members)
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, pack.ID, dest.ID)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := l.Object(ctx, replica.ID)
	if err != nil {
		t.Fatal(err)
	}
	if obj.Kind != "copy" || obj.ParentID != pack.ID || obj.RuleID != rule.ID || obj.DestinationID != dest.ID ||
		obj.Status != "available" || obj.Digest != pack.Digest || obj.SizeBytes != pack.SizeBytes ||
		obj.Path != l.StoreID()+"/"+obj.ID || !slices.Equal(obj.BackupIDs, pack.BackupIDs) {
		t.Fatalf("unexpected sync copy metadata %+v", obj)
	}
	var role, verified string
	if err = db.QueryRow(`SELECT s.role,o.verified_at FROM backup_objects o JOIN backup_stores s ON o.store_id=s.id WHERE o.id=?`, obj.ID).Scan(&role, &verified); err != nil || role != "sync" || verified == "" {
		t.Fatalf("missing local verification role=%s verified=%s err=%v", role, verified, err)
	}
	files := []string{"manifest.json"}
	for _, id := range pack.BackupIDs {
		files = append(files, memberManifestPath(id), memberArchivePath(id, "gzip"))
	}
	for _, file := range files {
		from, e := os.ReadFile(filepath.Join(cfg.WorkloadBackupDir, pack.Path, file))
		if e != nil {
			t.Fatal(e)
		}
		to, e := os.ReadFile(filepath.Join(dest.Path, obj.Path, file))
		if e != nil || len(to) == 0 || !bytes.Equal(from, to) {
			t.Fatalf("sync copy differs for %s: %v", file, e)
		}
	}
	for _, id := range members {
		events, _, err := l.Events(ctx, id, 10, 0)
		if err != nil || !slices.ContainsFunc(events, func(e LibraryEvent) bool { return e.Kind == "copy" && e.OperationID != "" }) {
			t.Fatal("missing copy audit", id, err)
		}
	}
	rd, err := l.openReader(ctx, members["first"], obj.ID, "read")
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	f, err := rd.OpenFile("payload", "all_databases.sql")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil || rd.Object.ID != obj.ID || rd.Record.ID != members["first"] || len(rd.Entries) != 1 || string(data) != "first" {
		t.Fatal("unexpected extracted sync member", err)
	}
	if err = rd.Close(); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(dest.Path, dest.Path+".offline"); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err = l.Copy(ctx, pack.ID, dest.ID); err == nil {
		t.Fatal("accepted unavailable sync destination")
	}
	if _, err = os.Stat(dest.Path); !os.IsNotExist(err) {
		t.Fatal("recreated missing sync root", err)
	}
	for name, id := range members {
		r, err := l.Record(ctx, id)
		if err != nil || !slices.ContainsFunc(r.Objects, func(o Object) bool { return o.Kind == "original" && o.Status == "available" }) {
			t.Fatal("lost original", id, err)
		}
		readSample(t, l, id, name)
	}
}
