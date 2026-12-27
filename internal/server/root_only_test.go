package server_test

import (
	"context"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"testing"
)

func TestRootOnlyRegistration(t *testing.T) {
	db := openTestDB(t)
	svc := server.NewService(server.NewRepository(db), nil, 30, 10, nil)
	in := server.CreateInput{Name: "legacy", Host: "192.0.2.8", Username: "deploy", AuthType: remote.AuthTypePassword, SSHSecret: "fixture"}
	if _, err := svc.Create(context.Background(), in); err == nil {
		t.Fatal("non-root SSH registration accepted")
	}
	in.Username = "root"
	in.UseSudo = boolPtr(true)
	if _, err := svc.Create(context.Background(), in); err == nil {
		t.Fatal("sudo mode accepted")
	}
	in.UseSudo = nil
	s, err := svc.Create(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Patch(context.Background(), s.ID, server.PatchInput{Username: strPtr("deploy")}); err == nil {
		t.Fatal("root registration changed to non-root")
	}
}

func TestRootMigrationVerifiesNewCredentialAndKeepsID(t *testing.T) {
	db := openTestDB(t)
	repo := server.NewRepository(db)
	if _, err := db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,host_key_fingerprint,use_sudo,status,created_at,updated_at) VALUES('legacy','旧服务器','192.0.2.8','deploy','password','old','SHA256:fixture',1,'root_required','now','now')`); err != nil {
		t.Fatal(err)
	}
	var attempts int
	exec := &mockExecutor{execFn: func(_ context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		attempts++
		if target.Username != "root" || target.Secret != "new" || target.HostKeyFingerprint != "SHA256:fixture" || cmd != "LC_ALL=C id -u" {
			t.Fatalf("unexpected migration target or command")
		}
		if attempts == 1 {
			return remote.CommandResult{Stdout: "1000\n"}, nil
		}
		return remote.CommandResult{Stdout: "0\n"}, nil
	}}
	svc := server.NewService(repo, exec, 30, 10, nil)
	in := server.PatchInput{Username: strPtr("root"), SSHSecret: strPtr("new")}
	if _, err := svc.Patch(t.Context(), "legacy", in); err == nil {
		t.Fatal("accepted unverified UID")
	}
	s, err := svc.Get(t.Context(), "legacy")
	if err != nil || s.Username != "deploy" || s.SSHSecret != "old" {
		t.Fatalf("old login lost, err=%v", err)
	}
	updated, err := svc.Patch(t.Context(), "legacy", in)
	if err != nil || updated.ID != "legacy" || updated.Username != "root" || updated.HostKeyFingerprint != "SHA256:fixture" || updated.Status != "unknown" {
		t.Fatalf("migration failed: %v", err)
	}
}
