package api

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/updater"
)

func TestRestoreRequiresCertificateAwareSupervisor(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	db, err := store.Open(t.Context(), filepath.Join(data, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = material.New(db, data).Initialize(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "VERSION"), []byte("v0.7.1"), 0600); err != nil {
		t.Fatal(err)
	}
	u := NewSystemUpdates(db, root)
	u.ready = func() bool { return true }
	id := strings.Repeat("a", 32)
	u.backups = func(_ context.Context, req backupRequest) (backupReply, error) {
		if req.Action == "list" {
			return backupReply{Backups: []systemBackup{{ID: id, Version: "v0.7.1", CanRestore: true}}}, nil
		}
		if req.CertificateCheck != "required" {
			t.Fatal("restore did not request a certificate check")
		}
		return backupReply{Error: updater.CertificateSnapshotInvalid}, nil
	}
	h := NewRouter("test", nil, nil, u)
	for _, test := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", backupsPath, "", 200},
		{"POST", backupsPath + "/" + id + "/restore", `{"version":"v0.7.1"}`, 409},
	} {
		req := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		req.Header.Set("Authorization", "Bearer test")
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != test.status || !strings.Contains(out.Body.String(), updater.CertificateSnapshotInvalid) || strings.Contains(out.Body.String(), `"can_restore":true`) {
			t.Fatalf("unsafe response %d %s", out.Code, out.Body.String())
		}
	}
}
