package backup

import (
	"io"
	"os"
	"path/filepath"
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
			if err = os.Truncate(filepath.Join(cfg.WorkloadBackupDir, obj.Path, archiveName(compression)), 16); err != nil {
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
