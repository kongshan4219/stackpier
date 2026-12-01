package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

func strPtr(v string) *string { return &v }
func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func assertShanghaiTimestamp(t *testing.T, label, ts string) {
	t.Helper()
	if !strings.HasSuffix(ts, "+08:00") {
		t.Fatalf("%s = %q, want +08:00 suffix", label, ts)
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("%s = %q is invalid RFC3339: %v", label, ts, err)
	}
}

func assertAppError(t *testing.T, err error, wantStatus int, wantCode string) *apperr.AppError {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want AppError(%d, %s)", wantStatus, wantCode)
	}
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("err = %T (%v), want *apperr.AppError", err, err)
	}
	if appErr.Status != wantStatus {
		t.Fatalf("AppError.Status = %d, want %d (err=%v)", appErr.Status, wantStatus, appErr)
	}
	if appErr.Code != wantCode {
		t.Fatalf("AppError.Code = %q, want %q (err=%v)", appErr.Code, wantCode, appErr)
	}
	return appErr
}

func TestValidateManagedRoot(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "/opt/stackpier", want: "/opt/stackpier"},
		{raw: "/opt/stackpier/", want: "/opt/stackpier"},
		{raw: "/opt/stackpier///", want: "/opt/stackpier"},
		{raw: "/srv/sp_01/root-a", want: "/srv/sp_01/root-a"},
		{raw: "/var/lib/stackpier.d", want: "/var/lib/stackpier.d"},
	}
	for _, tc := range validCases {
		got, err := server.ValidateManagedRoot(tc.raw)
		if err != nil {
			t.Fatalf("ValidateManagedRoot(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ValidateManagedRoot(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	invalidCases := []string{
		"",
		"/",
		"///",
		"/etc",
		"/etc/",
		"/etc/stackpier",
		"/bin",
		"/sbin",
		"/usr",
		"/var",
		"/proc",
		"/proc/self",
		"/sys",
		"/sys/fs",
		"/dev",
		"/dev/shm",
		"/root",
		"relative/path",
		"./opt/stackpier",
		"/opt/../etc",
		"/opt/stackpier/../other",
		"/opt/stack pier",
		" /opt/stackpier",
		"/opt/stackpier ",
		"/opt/sp;rm -rf /",
		"/opt/sp|id",
		"/opt/sp&whoami",
		"/opt/sp$(id)",
		"/opt/sp`id`",
		"/opt/sp'quote",
		`/opt/sp"quote`,
		"/opt/sp\nid",
	}
	for _, raw := range invalidCases {
		got, err := server.ValidateManagedRoot(raw)
		if err == nil {
			t.Fatalf("ValidateManagedRoot(%q) = %q, nil; want VALIDATION_ERROR", raw, got)
		}
		assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
	}
}

func TestService_CRUD_PatchPreservesSecretsAndResetsHostKeyOnEndpointChange(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	repo := server.NewRepository(db)
	svc := server.NewService(repo, nil, 30, 10, logger)

	const (
		secretVal     = "my-super-secret-ssh-key-991"
		passphraseVal = "my-super-secret-passphrase-228"
	)

	// Empty list returns non-nil empty slice.
	initialList, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("List() failed: %v", err)
	}
	if initialList == nil || len(initialList) != 0 {
		t.Fatalf("initial List() = %#v, want non-nil empty slice", initialList)
	}

	// Create with defaults applied.
	created, err := svc.Create(ctx, server.CreateInput{
		Name:          "prod-1",
		Host:          "192.0.2.10",
		Username:      "ops",
		AuthType:      remote.AuthTypePrivateKey,
		SSHSecret:     secretVal,
		SSHPassphrase: passphraseVal,
	})
	if err != nil {
		t.Fatalf("Create() failed: %v", err)
	}

	if _, err := uuid.Parse(created.ID); err != nil {
		t.Fatalf("created.ID = %q, want valid UUID: %v", created.ID, err)
	}
	if created.Port != 22 {
		t.Fatalf("created.Port = %d, want default 22", created.Port)
	}
	if created.ManagedRoot != "/opt/stackpier" {
		t.Fatalf("created.ManagedRoot = %q, want /opt/stackpier", created.ManagedRoot)
	}
	if created.Status != server.StatusUnknown {
		t.Fatalf("created.Status = %q, want %q", created.Status, server.StatusUnknown)
	}
	if !created.MonitorEnabled {
		t.Fatal("created.MonitorEnabled = false, want default true")
	}
	if created.MonitorIntervalSec != 30 {
		t.Fatalf("created.MonitorIntervalSec = %d, want default 30", created.MonitorIntervalSec)
	}
	if created.UseSudo {
		t.Fatal("created.UseSudo = true, want default false")
	}
	if created.SSHSecret != secretVal || created.SSHPassphrase != passphraseVal {
		t.Fatalf("created credentials mismatch: got secret=%q passphrase=%q", created.SSHSecret, created.SSHPassphrase)
	}
	if created.LastSeenAt != nil {
		t.Fatalf("created.LastSeenAt = %v, want nil", created.LastSeenAt)
	}
	assertShanghaiTimestamp(t, "created.CreatedAt", created.CreatedAt)
	assertShanghaiTimestamp(t, "created.UpdatedAt", created.UpdatedAt)

	// Get returns exact record.
	fetched, err := svc.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	if fetched.ID != created.ID || fetched.SSHSecret != secretVal || fetched.SSHPassphrase != passphraseVal {
		t.Fatalf("Get() returned unexpected record: %+v", fetched)
	}

	// Simulate an already probed online server with a stored host key fingerprint.
	if err := repo.UpdateHostKeyFingerprint(ctx, created.ID, "SHA256:abc", created.UpdatedAt); err != nil {
		t.Fatalf("UpdateHostKeyFingerprint failed: %v", err)
	}
	if err := repo.UpdateProbeResult(ctx, created.ID, server.ProbeUpdate{
		OSInfo:           "Ubuntu 24.04",
		Arch:             "x86_64",
		CPUCores:         4,
		MemoryTotalBytes: 8589934592,
		Capabilities:     server.Capabilities{Sudo: true, Systemd: true, DockerCompose: true},
		LastSeenAt:       created.UpdatedAt,
		UpdatedAt:        created.UpdatedAt,
	}); err != nil {
		t.Fatalf("UpdateProbeResult failed: %v", err)
	}

	// Patch only name -> must preserve ssh_secret, ssh_passphrase, host_key_fingerprint, status.
	patchedName, err := svc.Patch(ctx, created.ID, server.PatchInput{
		Name: strPtr("prod-1-renamed"),
	})
	if err != nil {
		t.Fatalf("Patch(name) failed: %v", err)
	}
	if patchedName.Name != "prod-1-renamed" {
		t.Fatalf("patchedName.Name = %q, want %q", patchedName.Name, "prod-1-renamed")
	}
	if patchedName.SSHSecret != secretVal {
		t.Fatalf("Patch(name) altered SSHSecret: got %q", patchedName.SSHSecret)
	}
	if patchedName.SSHPassphrase != passphraseVal {
		t.Fatalf("Patch(name) altered SSHPassphrase: got %q", patchedName.SSHPassphrase)
	}
	if patchedName.HostKeyFingerprint != "SHA256:abc" {
		t.Fatalf("Patch(name) altered HostKeyFingerprint: got %q, want %q", patchedName.HostKeyFingerprint, "SHA256:abc")
	}
	if patchedName.Status != server.StatusOnline {
		t.Fatalf("Patch(name) altered Status: got %q, want %q", patchedName.Status, server.StatusOnline)
	}

	// Patch host -> must clear host_key_fingerprint and reset status to unknown.
	patchedHost, err := svc.Patch(ctx, created.ID, server.PatchInput{
		Host: strPtr("192.0.2.20"),
	})
	if err != nil {
		t.Fatalf("Patch(host) failed: %v", err)
	}
	if patchedHost.Host != "192.0.2.20" {
		t.Fatalf("patchedHost.Host = %q, want %q", patchedHost.Host, "192.0.2.20")
	}
	if patchedHost.HostKeyFingerprint != "" {
		t.Fatalf("Patch(host) HostKeyFingerprint = %q, want empty", patchedHost.HostKeyFingerprint)
	}
	if patchedHost.Status != server.StatusUnknown {
		t.Fatalf("Patch(host) Status = %q, want %q", patchedHost.Status, server.StatusUnknown)
	}
	if patchedHost.SSHSecret != secretVal || patchedHost.SSHPassphrase != passphraseVal {
		t.Fatal("Patch(host) unexpectedly cleared credentials")
	}

	// Re-populate fingerprint & online status, then Patch port -> must also clear fingerprint and reset status.
	if err := repo.UpdateHostKeyFingerprint(ctx, created.ID, "SHA256:def", patchedHost.UpdatedAt); err != nil {
		t.Fatalf("UpdateHostKeyFingerprint failed: %v", err)
	}
	if err := repo.UpdateProbeResult(ctx, created.ID, server.ProbeUpdate{
		OSInfo:       "Ubuntu 24.04",
		Arch:         "x86_64",
		Capabilities: server.Capabilities{Systemd: true},
		LastSeenAt:   patchedHost.UpdatedAt,
		UpdatedAt:    patchedHost.UpdatedAt,
	}); err != nil {
		t.Fatalf("UpdateProbeResult failed: %v", err)
	}

	patchedPort, err := svc.Patch(ctx, created.ID, server.PatchInput{
		Port: intPtr(2222),
	})
	if err != nil {
		t.Fatalf("Patch(port) failed: %v", err)
	}
	if patchedPort.Port != 2222 {
		t.Fatalf("patchedPort.Port = %d, want 2222", patchedPort.Port)
	}
	if patchedPort.HostKeyFingerprint != "" {
		t.Fatalf("Patch(port) HostKeyFingerprint = %q, want empty", patchedPort.HostKeyFingerprint)
	}
	if patchedPort.Status != server.StatusUnknown {
		t.Fatalf("Patch(port) Status = %q, want %q", patchedPort.Status, server.StatusUnknown)
	}

	// Delete unreferenced server succeeds; subsequent Get returns 404 NOT_FOUND.
	if err := svc.Delete(ctx, created.ID); err != nil {
		t.Fatalf("Delete() failed: %v", err)
	}
	_, err = svc.Get(ctx, created.ID)
	assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)

	// Delete missing server returns 404 NOT_FOUND.
	err = svc.Delete(ctx, created.ID)
	assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)

	// Verify logs never leak secrets.
	logs := logBuf.String()
	if strings.Contains(logs, secretVal) || strings.Contains(logs, passphraseVal) {
		t.Fatalf("service logs leaked credentials:\n%s", logs)
	}
}

func TestService_ValidationRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	svc := server.NewService(server.NewRepository(db), nil, 30, 10, nil)

	cases := []struct {
		name string
		in   server.CreateInput
	}{
		{
			name: "empty name",
			in: server.CreateInput{
				Name:      "   ",
				Host:      "10.0.0.1",
				Username:  "root",
				AuthType:  remote.AuthTypePassword,
				SSHSecret: "pw",
			},
		},
		{
			name: "invalid port zero",
			in: server.CreateInput{
				Name:      "s1",
				Host:      "10.0.0.1",
				Port:      intPtr(0),
				Username:  "root",
				AuthType:  remote.AuthTypePassword,
				SSHSecret: "pw",
			},
		},
		{
			name: "invalid port over 65535",
			in: server.CreateInput{
				Name:      "s1",
				Host:      "10.0.0.1",
				Port:      intPtr(65536),
				Username:  "root",
				AuthType:  remote.AuthTypePassword,
				SSHSecret: "pw",
			},
		},
		{
			name: "invalid auth type",
			in: server.CreateInput{
				Name:      "s1",
				Host:      "10.0.0.1",
				Username:  "root",
				AuthType:  "kerberos",
				SSHSecret: "pw",
			},
		},
		{
			name: "monitor interval below 5",
			in: server.CreateInput{
				Name:               "s1",
				Host:               "10.0.0.1",
				Username:           "root",
				AuthType:           remote.AuthTypePassword,
				SSHSecret:          "pw",
				MonitorIntervalSec: intPtr(4),
			},
		},
		{
			name: "explicit empty managed_root",
			in: server.CreateInput{
				Name:        "s1",
				Host:        "10.0.0.1",
				Username:    "root",
				AuthType:    remote.AuthTypePassword,
				SSHSecret:   "pw",
				ManagedRoot: strPtr(""),
			},
		},
		{
			name: "illegal managed_root with shell metachar",
			in: server.CreateInput{
				Name:        "s1",
				Host:        "10.0.0.1",
				Username:    "root",
				AuthType:    remote.AuthTypePassword,
				SSHSecret:   "pw",
				ManagedRoot: strPtr("/opt/sp;id"),
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := svc.Create(ctx, tc.in)
			assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestService_DeleteBlockedWhenWorkloadsExist(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	svc := server.NewService(server.NewRepository(db), nil, 30, 10, nil)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:           "app-host",
		Host:           "192.0.2.50",
		Username:       "root",
		AuthType:       remote.AuthTypePassword,
		SSHSecret:      "secret-pw",
		MonitorEnabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("Create() failed: %v", err)
	}
	if srv.MonitorEnabled {
		t.Fatal("MonitorEnabled = true, want false when explicitly disabled")
	}

	// Simulate M3 workloads table foreign key constraint ON DELETE RESTRICT.
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE test_workloads (
			id        TEXT PRIMARY KEY,
			server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT
		);
		INSERT INTO test_workloads (id, server_id) VALUES ('wl-1', ?);
	`, srv.ID); err != nil {
		t.Fatalf("create referencing table: %v", err)
	}

	err = svc.Delete(ctx, srv.ID)
	appErr := assertAppError(t, err, http.StatusConflict, apperr.CodeServerHasWorkloads)
	details, ok := appErr.Details.(map[string]any)
	if !ok || details["server_id"] != srv.ID {
		t.Fatalf("SERVER_HAS_WORKLOADS details = %#v, want server_id=%q", appErr.Details, srv.ID)
	}

	// Server must still exist after blocked deletion.
	if _, err := svc.Get(ctx, srv.ID); err != nil {
		t.Fatalf("server should remain after blocked delete: %v", err)
	}
}
