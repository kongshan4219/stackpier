package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestLibraryAPIStreamingAndAudit(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{DataDir: t.TempDir(), WorkloadBackupDir: t.TempDir(), BackupLimits: config.DefaultBackupLimits()}
	if err := os.Chmod(cfg.WorkloadBackupDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg.BackupLimits.MinFreeBytes = 1
	db, err := store.Open(ctx, filepath.Join(cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l, err := backup.OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	mux := http.NewServeMux()
	RegisterBackupLibraryRoutes(mux, l)
	call := func(method, path, raw string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(raw)))
		if rr.Code != want {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		return rr
	}
	call("GET", "backup-storage", "", 200)
	call("GET", "workload-backups?limit=0", "", 400)
	call("GET", "workload-backups?limit=1", "", 200)
	r, err := l.Save(ctx, backup.Record{AttemptID: uuid.NewString(), BatchID: uuid.NewString(), WorkloadID: uuid.NewString(), ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1}, []backup.Entry{{Type: "file", Path: "all_databases.sql", Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}}, func(section string, index int, w io.Writer) error { _, err := io.WriteString(w, "abc"); return err })
	if err != nil {
		t.Fatal(err)
	}
	call("GET", "workload-backups?from=invalid", "", 400)
	for _, delta := range []time.Duration{-time.Hour, 0, time.Hour} {
		from := r.SavedAt.Add(delta).UTC().Format(time.RFC3339Nano)
		response := call("GET", "workload-backups?limit=1&from="+from, "", 200)
		var page struct {
			Data []backup.Record
			Meta struct{ Total int }
		}
		want := 1
		if delta > 0 {
			want = 0
		}
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Data) != want || page.Meta.Total != want {
			t.Fatalf("saved_at >= %s: expected %d, got %s", from, want, response.Body.String())
		}
	}
	path := "workload-backups/" + r.ID
	preview := call("POST", path+"/download-preview", "{}", 200)
	var result struct {
		Data struct {
			Token string `json:"confirm_token"`
		}
	}
	if err = json.Unmarshal(preview.Body.Bytes(), &result); err != nil || result.Data.Token == "" {
		t.Fatalf("%v %s", err, preview.Body.String())
	}
	call("POST", path+"/download", `{"confirm_token":"fake.invalid"}`, 409)
	dl := call("POST", path+"/download", `{"confirm_token":"`+result.Data.Token+`"}`, 200)
	if dl.Body.String() != "abc" || dl.Header().Get("Cache-Control") != "no-store" || dl.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(dl.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal(dl)
	}
	events := call("GET", path+"/events", "", 200)
	if !strings.Contains(events.Body.String(), "download") {
		t.Fatal(events.Body.String())
	}
	call("PUT", path+"/protection", `{"protected":true,"revision":1}`, 200)
	blocked := call("POST", path+"/delete-preview", "{}", 200)
	if !strings.Contains(blocked.Body.String(), "backup_protected") || strings.Contains(blocked.Body.String(), "confirm_token") {
		t.Fatal(blocked.Body.String())
	}
}
