package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func waitLibrary(t *testing.T, l *Library, id string) Operation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		op, err := l.Operation(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if op.Status != "running" && op.Status != "queued" {
			return op
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for operation %+v", op)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOperationDoesNotLeakFailure(t *testing.T) {
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	id, err := l.StartOperation(t.Context(), "verify", "source", func(context.Context) (string, error) {
		return "", errors.New("private path and sensitive command output")
	})
	if err != nil {
		t.Fatal(err)
	}
	op := waitLibrary(t, l, id)
	if op.Status != "failed" || op.Reason != "store_unavailable" || op.ResultID != "" {
		t.Fatalf("unsafe error %+v", op)
	}
}

func TestLibraryRecoversAllInterruptedOperations(t *testing.T) {
	for _, test := range []string{"ready", "journal_gap"} {
		t.Run(test, func(t *testing.T) {
			db, cfg := libraryFixture(t)
			ctx := t.Context()
			l, err := OpenLibrary(ctx, db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec(`INSERT INTO backup_operations(id,kind,status,stage,created_at,updated_at) VALUES
     ('1','retry_copy','queued','queued','t','t'), ('2','retry_notification','running','sending','t','t'),
     ('3','recover_template','running','recover_template','t','t'),
     ('4','import','uploading','uploading','t','t'),('5','cleanup','succeeded','completed','t','t');
     INSERT INTO backup_refs(holder_kind,holder_id) VALUES ('read','old-reader'),('restore','persistent'),('retry','persistent')`); err != nil {
				t.Fatal(err)
			}
			gap := filepath.Join(cfg.WorkloadBackupDir, "journal", "broken.json")
			if test == "journal_gap" {
				if err = os.WriteFile(gap, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			l, err = OpenLibrary(ctx, db, cfg)
			if l == nil {
				t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
			}
			defer l.Close()
			if (err != nil) != (test == "journal_gap") {
				t.Fatal(err)
			}
			for i, want := range []string{"needs_review", "needs_review", "needs_review", "uploading", "succeeded"} {
				op, err := l.Operation(ctx, string(rune('1'+i)))
				if err != nil || op.Status != want || want == "needs_review" && (op.Reason != "result_unknown" || op.UpdatedAt == "t") {
					t.Fatalf("op=%+v want=%s err=%v", op, want, err)
				}
			}
			if test == "journal_gap" {
				if err = os.Remove(gap); err != nil {
					t.Fatal(err)
				}
				if err = l.replay(ctx, true); err != nil {
					t.Fatal(err)
				}
			}
			var persistent, readers int
			if err = db.QueryRow(`SELECT sum(holder_kind IN ('restore','retry')),sum(holder_kind='read') FROM backup_refs`).Scan(&persistent, &readers); err != nil || persistent != 2 || readers != 0 {
				t.Fatalf("persistent=%d readers=%d err=%v", persistent, readers, err)
			}
			if _, err = db.Exec(`INSERT INTO backup_refs(holder_kind,holder_id) VALUES ('read','active-reader')`); err != nil {
				t.Fatal(err)
			}
			if err = l.replay(ctx, true); err != nil {
				t.Fatal(err)
			}
			if err = db.QueryRow(`SELECT count(*) FROM backup_refs WHERE holder_kind='read'`).Scan(&readers); err != nil || readers != 1 {
				t.Fatal("reconciliation discarded an active read")
			}
		})
	}
}
