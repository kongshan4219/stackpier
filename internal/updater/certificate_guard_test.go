package updater

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestCertificateSnapshotAuthority(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files := material.New(db, dir)
	if err = files.Initialize(); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	cipher, err := files.Seal("cloudflare", id, []byte("offline-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO cloudflare_credentials(id,name,token,created_at,updated_at) VALUES(?,'test',?,'','')", id, cipher); err != nil {
		t.Fatal(err)
	}
	// An open WAL may contain all certificate state.
	state, err := inspectCertificates(dir, "stackpier.db", true)
	if err != nil || !state.used || state.schema != 8 || state.keyID == "" {
		t.Fatalf("live inspection: %+v %v", state, err)
	}
	if !state.permits(state) {
		t.Fatal("valid snapshot blocked")
	}
	for _, old := range []certificateState{{schema: 6}, {schema: 7}, {schema: 7, keyID: "different"}, {schema: 8, keyID: "different"}} {
		if state.permits(old) {
			t.Fatal("incompatible target allowed")
		}
	}
	// Once M9 sync state exists, downgrading to a schema-7 snapshot must be blocked.
	certID, srvID, tgtID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES(?,'srv','127.0.0.1','root','password','pw','','')`, srvID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO certificates(id,name,directory_name,source,config_json,created_at,updated_at) VALUES(?,'cert','example.com','import','{}','','')`, certID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO certificate_sync_targets(id,certificate_id,server_id,created_at,updated_at) VALUES(?,?,?,'','')`, tgtID, certID, srvID); err != nil {
		t.Fatal(err)
	}
	syncState, err := inspectCertificates(dir, "stackpier.db", true)
	if err != nil || !syncState.syncUsed || syncState.schema != 8 {
		t.Fatalf("sync inspection: %+v %v", syncState, err)
	}
	if syncState.permits(certificateState{schema: 7, used: true, keyID: syncState.keyID}) {
		t.Fatal("downgrade to schema 7 allowed while M9 sync targets exist")
	}
	if !syncState.permits(certificateState{schema: 8, used: true, keyID: syncState.keyID}) {
		t.Fatal("valid schema 8 snapshot blocked")
	}
	if err = os.Remove(filepath.Join(dir, ".certificate.key")); err != nil {
		t.Fatal(err)
	}
	if _, err = inspectCertificates(dir, "stackpier.db", true); err == nil {
		t.Fatal("missing live key accepted")
	}
	if _, err = os.Lstat(filepath.Join(dir, ".certificate.key")); !os.IsNotExist(err) {
		t.Fatal("recreated missing live key")
	}
}
