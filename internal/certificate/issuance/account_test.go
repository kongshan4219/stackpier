package issuance_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance/issuancetest"
	"github.com/kongshan4219/stackpier/internal/store"
)

type vault struct{ data sync.Map }

func (v *vault) Seal(purpose, id string, b []byte) ([]byte, error) {
	v.data.Store(purpose+id, b)
	return []byte(purpose + id), nil
}
func (v *vault) Open(purpose, id string, b []byte) ([]byte, error) { return v.LoadKey(purpose, id) }
func (v *vault) SaveKey(kind, id string, b []byte) error           { v.data.Store(kind+id, b); return nil }
func (v *vault) LoadKey(kind, id string) ([]byte, error) {
	b, ok := v.data.Load(kind + id)
	if !ok {
		return nil, errors.New("missing key")
	}
	return b.([]byte), nil
}
func (v *vault) DeleteKey(kind, id string) error { v.data.Delete(kind + id); return nil }

type fixture struct {
	*issuance.Engine
	db *sql.DB
	v  *vault
	p  *issuancetest.Provider
}

func setup(t *testing.T) *fixture {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p := issuancetest.New(t)
	v := new(vault)
	return &fixture{issuance.New(db, v, p.Options()), db, v, p}
}
func (f *fixture) apply(t *testing.T, fn func(*sql.Tx) error) {
	t.Helper()
	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
func (f *fixture) account(t *testing.T) string {
	t.Helper()
	a, apply, async, err := f.PrepareAccount(t.Context(), "", issuance.AccountInput{Name: new("test"), Email: new("owner@example.org"), Environment: "production", TermsURL: issuancetest.Terms})
	if err != nil || !async || a.ID == "" {
		t.Fatalf("prepare: %+v %v", a, err)
	}
	f.apply(t, apply)
	return a.ID
}
func TestInterruptedRegistrationRecoversOriginalIdentity(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	if _, err := f.Terms(ctx, "staging"); err == nil || f.p.Calls["/directory"] != 0 {
		t.Fatal("production accepted staging")
	}
	id := f.account(t)
	f.p.Drop["/new-account"] = 1
	if err := f.ContinueAccount(ctx, id); err == nil {
		t.Fatal("lost response should report error")
	}
	restart := issuance.New(f.db, f.v, f.p.Options())
	if err := restart.ContinueAccount(ctx, id); err != nil {
		t.Fatal(err)
	}
	a, err := f.GetAccount(ctx, id)
	if err != nil || a.Status != "active" || f.p.Calls["/new-account"] != 2 || len(f.p.Contacts) != 1 {
		t.Fatalf("%+v %v %v", a, err, f.p.Calls)
	}
	_, apply, async, err := f.PrepareAccount(ctx, id, issuance.AccountInput{Email: new("new@example.org"), Revision: a.Revision})
	if err != nil || !async {
		t.Fatal(err)
	}
	f.apply(t, apply)
	if err := f.ContinueAccount(ctx, id); err != nil {
		t.Fatal(err)
	}
	if f.p.Contacts[0] != "mailto:new@example.org" {
		t.Fatal(f.p.Contacts)
	}
}
func TestTermsChangeStopsRegistration(t *testing.T) {
	f := setup(t)
	id := f.account(t)
	f.p.TermsURL = "https://example.org/new"
	if err := f.ContinueAccount(t.Context(), id); err == nil || f.p.Calls["/new-account"] != 0 {
		t.Fatal("terms not reconfirmed")
	}
}
