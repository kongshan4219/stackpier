package material

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestStartupRecoversOnlyOrphanKeys(t *testing.T) {
	s := setup(t)
	ctx := t.Context()
	account, order := uuid.NewString(), uuid.NewString()
	orphan, failed := uuid.NewString(), uuid.NewString()
	for kind, ids := range map[string][]string{"account": {account, orphan}, "order": {order, failed, orphan}} {
		for _, id := range ids {
			if err := s.SaveKey(kind, id, []byte(kind+id)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.db.Exec(`INSERT INTO certificate_accounts(id,name,email,environment,status,created_at,updated_at)
 VALUES(?,'account','test@example.org','production','pending','','')`, account); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]string{order: "completed", failed: "failed"} {
		if _, err := s.db.Exec(`INSERT INTO certificate_runs(id,action,trigger,status,stage,created_at,updated_at)
 VALUES(?,'issue','manual','failed','publish','','')`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO certificate_orders(id,run_id,account_id,environment,status,created_at,updated_at)
 VALUES(?,?,?,'production',?,'','')`, id, id, account, status); err != nil {
			t.Fatal(err)
		}
	}
	for _, check := range []func() error{
		func() error { _, err := Verify(ctx, s.db, s.data); return err },
		func() error { _, err := VerifyCurrent(ctx, s.db, s.data); return err },
		func() error { return Rebind(ctx, s.db, s.data) },
	} {
		if err := check(); err == nil {
			t.Fatal("verification accepted extra keys")
		}
		if _, err := s.LoadKey("account", orphan); err != nil {
			t.Fatal("read-only verification removed a key")
		}
	}
	for range 2 {
		s = New(s.db, s.data)
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				if err := s.Initialize(); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		for kind, id := range map[string]string{"account": account, "order": order} {
			if b, err := s.LoadKey(kind, id); err != nil || !bytes.Equal(b, []byte(kind+id)) {
				t.Fatalf("lost referenced %s: %v", kind, err)
			}
		}
		if _, err := VerifyCurrent(ctx, s.db, s.data); err != nil {
			t.Fatalf("startup left orphan keys: %v", err)
		}
	}
	if err := s.DeleteKey("account", account); !errors.Is(err, ErrProtected) {
		t.Fatalf("removed a referenced account key: %v", err)
	}
	if err := s.DeleteKey("order", order); !errors.Is(err, ErrProtected) {
		t.Fatalf("removed an unpublished order key: %v", err)
	}
}

func TestKeyRestoreRequiresRebind(t *testing.T) {
	s := setup(t)
	ctx := t.Context()
	id := uuid.NewString()
	if err := s.SaveKey("account", id, []byte("account")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO certificate_accounts(id,name,email,environment,status,created_at,updated_at)
 VALUES(?,'account','test@example.org','production','active','','')`, id); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{master, "cert"} {
		if err := copyTree(filepath.Join(s.data, name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Verify(ctx, s.db, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCurrent(ctx, s.db, dir); err == nil {
		t.Fatal("accepted copied key directory as live")
	}
	if err := Rebind(ctx, s.db, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCurrent(ctx, s.db, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM certificate_accounts"); err != nil {
		t.Fatal(err)
	}
	if err := New(s.db, dir).Initialize(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCurrent(ctx, s.db, dir); err != nil {
		t.Fatal(err)
	}
}

func TestEraseUnpublishedOrderWithCertificate(t *testing.T) {
	s, _, id := publisher(t)
	op := operation(t, s, id)
	oid := uuid.NewString()
	if err := s.SaveKey("order", oid, []byte("unpublished")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO certificate_orders(id,run_id,environment,status,created_at,updated_at)
 VALUES(?,?,'production','completed','','')`, oid, op.RunID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(t.Context(), operation(t, s, id)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.data, "cert", staging, oid)); !os.IsNotExist(err) {
		t.Fatalf("key remains after erasure: %v", err)
	}
	if _, err := VerifyCurrent(t.Context(), s.db, s.data); err != nil {
		t.Fatal(err)
	}
}

func TestKeyRecoveryPreservesUntrustedDirectories(t *testing.T) {
	s := setup(t)
	id := uuid.NewString()
	path := filepath.Join(s.data, "cert", accounts, id)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveKey("account", id, []byte("unknown")); err == nil {
		t.Fatal("adopted a pre-existing directory")
	}
	if err := s.DeleteKey("account", id); err == nil {
		t.Fatal("removed a pre-existing directory")
	}
	for _, damage := range []string{"replace", "extra", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			s := setup(t)
			id := uuid.NewString()
			if err := s.SaveKey("account", id, []byte("owned")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.data, "cert", accounts, id)
			switch damage {
			case "replace":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := copyTree(path+".original", path); err != nil {
					t.Fatal(err)
				}
			case "extra":
				if err := os.WriteFile(filepath.Join(path, "extra"), []byte("external"), 0600); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(filepath.Join(path, secretFile), []byte("external"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			next := New(s.db, s.data)
			if err := next.Initialize(); err != nil {
				t.Fatal("one unverified item disabled unrelated credentials", err)
			}
			if _, err := os.Stat(filepath.Join(path, secretFile)); err != nil {
				t.Fatal("startup removed unverified key")
			}
			if _, err := VerifyCurrent(t.Context(), s.db, s.data); err == nil {
				t.Fatal("accepted unverified directory")
			}
		})
	}
}
