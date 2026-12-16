package cloudflare

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/store"
)

type fakeVault struct{ private map[string][]byte }

func (v fakeVault) Seal(p, id string, b []byte) ([]byte, error) {
	v.private[p+id] = b
	return []byte(p + id), nil
}
func (v fakeVault) Open(p, id string, b []byte) ([]byte, error) {
	if string(b) != p+id {
		return nil, errors.New("bad id")
	}
	return v.private[p+id], nil
}

func TestCredentialRotationPreservesZoneAndSecrets(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewCredentials(db, fakeVault{map[string][]byte{}}, roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/client/v4/user/tokens/verify":
			return response(200, `{"result":{"status":"active"}}`), nil
		case "/client/v4/zones":
			if r.Header.Get("Authorization") == "Bearer different" {
				return response(200, `{"result":[{"id":"other","name":"example.com","status":"active"}]}`), nil
			}
			return response(200, `{"result":[{"id":"zone1","name":"example.com","status":"active"}]}`), nil
		}
		t.Fatal(r.URL)
		return nil, nil
	}), time.Now)
	commit := func(fn func(*sql.Tx) error) error {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	c, apply, err := s.Prepare(ctx, "", Input{Name: new("first"), APIToken: new("private-data")})
	if err != nil {
		t.Fatal(err)
	}
	if err = commit(apply); err != nil {
		t.Fatal(err)
	}
	c, apply, err = s.PrepareVerify(ctx, c.ID, c.Revision)
	if err != nil || !c.Valid || !c.Visible || c.Writable {
		t.Fatalf("unexpected verification %+v %v", c, err)
	}
	if err = commit(apply); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO certificates(id,name,directory_name,source,created_at,updated_at) VALUES('c','site','site','acme','','');`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO certificate_dns_bindings VALUES('c','zone1','example.com',?)`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Prepare(ctx, c.ID, Input{APIToken: new("different"), Revision: c.Revision}); err == nil {
		t.Fatal("accepted different zone identity")
	}
	if err := commit(func(tx *sql.Tx) error { return s.Delete(tx, c.ID, c.Revision) }); err == nil {
		t.Fatal("removed in-use credential")
	}
	id := c.ID
	c, apply, err = s.Prepare(ctx, id, Input{Note: new("reviewed"), Revision: c.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if err = commit(apply); err != nil {
		t.Fatal(err)
	}
	c, err = s.Get(ctx, id)
	if err != nil || c.Note != "reviewed" || len(c.References) != 1 {
		t.Fatalf("read %v %v", c, err)
	}
	b, _ := json.Marshal(c)
	if strings.Contains(string(b), "private-data") {
		t.Fatal("secret leaked")
	}
	if _, err := s.Zones(ctx, id); err != nil {
		t.Fatal(err)
	}
}
func TestDefaultCredentialProtectedWithExplicitZoneOverrides(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO cloudflare_credentials(id,name,token,created_at,updated_at) VALUES('d','default',X'00','','');
 INSERT INTO certificates(id,name,directory_name,source,config_json,created_at,updated_at) VALUES('c','site','site','acme','{"default_credential_id":"d"}','','')`)
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(db, nil, nil, time.Now)
	c, err := s.Get(ctx, "d")
	if err != nil || c.ReferenceCount != 1 {
		t.Fatalf("missing default reference %+v %v", c, err)
	}
	all, err := s.List(ctx)
	if err != nil || len(all) != 1 || all[0].ReferenceCount != 1 {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if s.Delete(tx, "d", 1) == nil {
		t.Fatal("deleted default credential")
	}
}
