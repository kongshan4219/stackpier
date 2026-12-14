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
	"sync"
	"sync/atomic"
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
	db, err := store.OpenM5Fixture(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.OpenM5Fixture(%q) failed: %v", dbPath, err)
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

type mockExecutor struct {
	execFn         func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
	fetchHostKeyFn func(ctx context.Context, target remote.Target) (string, error)
	execCalls      atomic.Int64
	fetchCalls     atomic.Int64
}

func (m *mockExecutor) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	m.execCalls.Add(1)
	if m.execFn != nil {
		return m.execFn(ctx, target, cmd)
	}
	return remote.CommandResult{}, nil
}

func (m *mockExecutor) FetchHostKey(ctx context.Context, target remote.Target) (string, error) {
	m.fetchCalls.Add(1)
	if m.fetchHostKeyFn != nil {
		return m.fetchHostKeyFn(ctx, target)
	}
	return "", nil
}

func TestBuildProbeCommandAndParseProbeOutput(t *testing.T) {
	t.Parallel()

	cmdNoSudo := server.BuildProbeCommand(false)
	cmdWithSudo := server.BuildProbeCommand(true)
	for _, key := range []string{
		"OS_PRETTY_NAME=",
		"ARCH=",
		"CPU_CORES=",
		"MEM_TOTAL_BYTES=",
		"CAP_SUDO=",
		"CAP_SYSTEMD=",
		"CAP_DOCKER_COMPOSE=",
	} {
		if !strings.Contains(cmdNoSudo, key) {
			t.Fatalf("BuildProbeCommand(false) missing key %q", key)
		}
		if !strings.Contains(cmdWithSudo, key) {
			t.Fatalf("BuildProbeCommand(true) missing key %q", key)
		}
	}
	if !strings.Contains(cmdWithSudo, "sudo -n docker compose version") {
		t.Fatalf("BuildProbeCommand(true) missing sudo docker compose fallback: %s", cmdWithSudo)
	}

	raw := strings.Join([]string{
		"Welcome to Ubuntu MOTD noise line",
		"OS_PRETTY_NAME=Ubuntu 24.04.1 LTS",
		"ARCH=x86_64",
		"CPU_CORES=8",
		"MEM_TOTAL_BYTES=17179869184",
		"CAP_SUDO=true",
		"CAP_SYSTEMD=true",
		"CAP_DOCKER_COMPOSE=false",
	}, "\r\n")

	info, err := server.ParseProbeOutput(raw)
	if err != nil {
		t.Fatalf("ParseProbeOutput failed: %v", err)
	}
	if info.OSInfo != "Ubuntu 24.04.1 LTS" || info.Arch != "x86_64" || info.CPUCores != 8 || info.MemoryTotalBytes != 17179869184 {
		t.Fatalf("parsed host info = %+v", info)
	}
	if !info.Capabilities.Sudo || !info.Capabilities.Systemd || info.Capabilities.DockerCompose {
		t.Fatalf("parsed capabilities = %+v, want sudo=true systemd=true docker_compose=false", info.Capabilities)
	}

	if _, err := server.ParseProbeOutput("totally unrelated output\n"); err == nil {
		t.Fatal("ParseProbeOutput on output without probe keys = nil, want error")
	}
}

func TestService_Probe_FullAndPartialCapabilities(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)

	execMock := &mockExecutor{}
	svc := server.NewService(server.NewRepository(db), execMock, 30, 10, nil)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:      "node-cap",
		Host:      "192.0.2.100",
		Username:  "ops",
		AuthType:  remote.AuthTypePassword,
		SSHSecret: "probe-secret-111",
		UseSudo:   boolPtr(true),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// 1. First probe with empty fingerprint -> OnHostKeyLearned persists fingerprint, full capabilities returned.
	execMock.execFn = func(cbCtx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		if target.HostKeyFingerprint != "" {
			t.Fatalf("expected empty initial HostKeyFingerprint, got %q", target.HostKeyFingerprint)
		}
		if target.OnHostKeyLearned == nil {
			t.Fatal("expected non-nil OnHostKeyLearned callback")
		}
		if err := target.OnHostKeyLearned(cbCtx, "SHA256:first"); err != nil {
			return remote.CommandResult{}, err
		}
		return remote.CommandResult{
			Stdout: "OS_PRETTY_NAME=Debian GNU/Linux 12 (bookworm)\n" +
				"ARCH=aarch64\n" +
				"CPU_CORES=4\n" +
				"MEM_TOTAL_BYTES=4294967296\n" +
				"CAP_SUDO=true\n" +
				"CAP_SYSTEMD=true\n" +
				"CAP_DOCKER_COMPOSE=true\n",
			ExitCode: 0,
		}, nil
	}

	probed, err := svc.Probe(ctx, srv.ID)
	if err != nil {
		t.Fatalf("first Probe failed: %v", err)
	}
	if probed.Status != server.StatusOnline {
		t.Fatalf("Status = %q, want %q", probed.Status, server.StatusOnline)
	}
	if probed.HostKeyFingerprint != "SHA256:first" {
		t.Fatalf("HostKeyFingerprint = %q, want %q", probed.HostKeyFingerprint, "SHA256:first")
	}
	if probed.OSInfo != "Debian GNU/Linux 12 (bookworm)" || probed.Arch != "aarch64" || probed.CPUCores != 4 || probed.MemoryTotalBytes != 4294967296 {
		t.Fatalf("unexpected probed host info: %+v", probed)
	}
	if !probed.Capabilities.Sudo || !probed.Capabilities.Systemd || !probed.Capabilities.DockerCompose {
		t.Fatalf("unexpected full capabilities: %+v", probed.Capabilities)
	}
	if probed.LastSeenAt == nil {
		t.Fatal("LastSeenAt = nil, want +08:00 timestamp")
	}
	assertShanghaiTimestamp(t, "probed.LastSeenAt", *probed.LastSeenAt)

	// 2. Partial capabilities (missing sudo and docker_compose) -> still succeeds with accurate flags.
	execMock.execFn = func(_ context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
		if target.HostKeyFingerprint != "SHA256:first" {
			t.Fatalf("second probe HostKeyFingerprint = %q, want %q", target.HostKeyFingerprint, "SHA256:first")
		}
		return remote.CommandResult{
			Stdout: "OS_PRETTY_NAME=Ubuntu 22.04 LTS\n" +
				"ARCH=x86_64\n" +
				"CPU_CORES=2\n" +
				"MEM_TOTAL_BYTES=2147483648\n" +
				"CAP_SUDO=false\n" +
				"CAP_SYSTEMD=true\n" +
				"CAP_DOCKER_COMPOSE=false\n",
			ExitCode: 0,
		}, nil
	}

	partial, err := svc.Probe(ctx, srv.ID)
	if err != nil {
		t.Fatalf("partial capabilities Probe failed: %v", err)
	}
	if partial.Status != server.StatusOnline {
		t.Fatalf("Status = %q, want %q", partial.Status, server.StatusOnline)
	}
	if partial.Capabilities.Sudo || !partial.Capabilities.Systemd || partial.Capabilities.DockerCompose {
		t.Fatalf("partial capabilities = %+v, want sudo=false systemd=true docker_compose=false", partial.Capabilities)
	}
}

func TestService_Probe_Deadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		configuredSec int
		wantLimitSec  int
		callerTimeout time.Duration
	}{
		{"protocol cap", 30, 10, 0},
		{"shorter config", 3, 3, 0},
		{"earlier caller deadline", 30, 10, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var deadline, observedAt time.Time
			exec := &mockExecutor{execFn: func(execCtx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
				deadline, _ = execCtx.Deadline()
				observedAt = time.Now()
				return remote.CommandResult{}, context.DeadlineExceeded
			}}
			svc := server.NewService(server.NewRepository(openTestDB(t)), exec, 30, tc.configuredSec, nil)
			srv, err := svc.Create(ctx, server.CreateInput{Name: "node", Host: "192.0.2.1", Username: "ops", AuthType: remote.AuthTypePassword, SSHSecret: "test"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.callerTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.callerTimeout)
				defer cancel()
			}
			start := time.Now()
			_, err = svc.Probe(ctx, srv.ID)
			appErr := assertAppError(t, err, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
			if parent, ok := ctx.Deadline(); ok {
				if !deadline.Equal(parent) {
					t.Errorf("Exec deadline = %v, want caller deadline %v", deadline, parent)
				}
			} else {
				limit := time.Duration(tc.wantLimitSec) * time.Second
				if deadline.Before(start.Add(limit)) || deadline.After(observedAt.Add(limit)) {
					t.Errorf("Exec deadline remaining at entry = %v, want %v budget", deadline.Sub(observedAt), limit)
				}
				if details, ok := appErr.Details.(map[string]any); !ok || details["timeout_sec"] != tc.wantLimitSec {
					t.Errorf("SSH_TIMEOUT details = %#v, want timeout_sec=%d", appErr.Details, tc.wantLimitSec)
				}
			}
		})
	}
}

func TestExpiredProbePreservesNewObservation(t *testing.T) {
	for _, change := range []string{"same-second success", "endpoint change"} {
		t.Run(change, func(t *testing.T) {
			repo := server.NewRepository(openTestDB(t))
			entered := make(chan struct{})
			release := make(chan struct{})
			exec := &mockExecutor{execFn: func(ctx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
				close(entered)
				<-release
				<-ctx.Done()
				return remote.CommandResult{}, ctx.Err()
			}}
			svc := server.NewService(repo, exec, 30, 1, nil)
			srv, err := svc.Create(t.Context(), server.CreateInput{Name: "node", Host: "192.0.2.1", Username: "ops", AuthType: "password", SSHSecret: "test"})
			if err != nil {
				t.Fatal(err)
			}
			stamp := "2026-06-01T00:00:00+08:00"
			success := func() {
				if err := repo.MarkOnlineForEndpoint(t.Context(), srv.ID, srv.Host, srv.Port, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			success()
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := svc.Probe(ctx, srv.ID); done <- err }()
			<-entered
			want := server.StatusOnline
			if change == "endpoint change" {
				_, err = svc.Patch(t.Context(), srv.ID, server.PatchInput{Host: strPtr("192.0.2.2")})
				if err != nil {
					t.Fatal(err)
				}
				want = server.StatusUnknown
			} else {
				success()
			}
			close(release)
			assertAppError(t, <-done, 504, apperr.CodeSSHTimeout)
			until := time.Now().Add(150 * time.Millisecond)
			for time.Now().Before(until) {
				got, err := svc.Get(t.Context(), srv.ID)
				if err != nil || got.Status != want {
					t.Fatalf("stale offline write: %s %v", got.Status, err)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestService_Probe_DeadlineWithOccupiedDB(t *testing.T) {
	for _, stage := range []string{"lookup", "success write", "timeout write"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := openTestDB(t)
			occupy := func() {
				conn, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
			}
			exec := &mockExecutor{execFn: func(execCtx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
				if stage == "lookup" {
					t.Fatal("Exec reached while lookup blocked")
				}
				occupy()
				if stage == "timeout write" {
					<-execCtx.Done()
					return remote.CommandResult{}, execCtx.Err()
				}
				return remote.CommandResult{Stdout: "ARCH=test"}, nil
			}}
			svc := server.NewService(server.NewRepository(db), exec, 30, 1, nil)
			srv, err := svc.Create(ctx, server.CreateInput{Name: "node", Host: "192.0.2.1", Username: "ops", AuthType: remote.AuthTypePassword, SSHSecret: "test"})
			if err != nil {
				t.Fatal(err)
			}
			if stage == "lookup" {
				occupy()
			}
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			start := time.Now()
			_, err = svc.Probe(ctx, srv.ID)
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf("Probe took %v with a 1s budget", elapsed)
			}
			assertAppError(t, err, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
		})
	}
}

func TestM4ProbeDrain(t *testing.T) {
	t.Run("admitted producer has not enqueued yet", func(t *testing.T) {
		t.Parallel()
		entered, release := make(chan struct{}), make(chan struct{})
		svc := server.NewService(server.NewRepository(openTestDB(t)), &mockExecutor{execFn: func(ctx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
			close(entered)
			<-release
			<-ctx.Done()
			return remote.CommandResult{}, ctx.Err()
		}}, 30, 1, nil)
		srv, err := svc.Create(t.Context(), server.CreateInput{Name: "node", Host: "127.0.0.1", Username: "ops", AuthType: "password", SSHSecret: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		probed := make(chan error, 1)
		go func() { _, err := svc.Probe(t.Context(), srv.ID); probed <- err }()
		select {
		case <-entered:
		case err := <-probed:
			t.Fatalf("probe never entered executor: %v", err)
		}
		short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err = svc.Shutdown(short)
		close(release)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("shutdown with admitted producer = %v, want deadline exceeded", err)
		}
		assertAppError(t, <-probed, 504, apperr.CodeSSHTimeout)
		budget, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := svc.Shutdown(budget); err != nil {
			t.Fatal(err)
		}
		got, err := svc.Get(budget, srv.ID)
		if err != nil || got.Status != server.StatusOffline {
			t.Fatalf("late enqueue lost: status=%s err=%v", got.Status, err)
		}
	})
	for _, newerSuccess := range []bool{false, true} {
		name := "persist offline"
		if newerSuccess {
			name = "preserve newer success"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "drain.db")
			db, err := store.OpenM5Fixture(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			entered := make(chan struct{})
			exec := &mockExecutor{execFn: func(ctx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
				close(entered)
				<-ctx.Done()
				return remote.CommandResult{}, ctx.Err()
			}}
			repo := server.NewRepository(db)
			svc := server.NewService(repo, exec, 30, 1, nil)
			srv, err := svc.Create(ctx, server.CreateInput{Name: "node", Host: "127.0.0.1", Username: "ops", AuthType: "password", SSHSecret: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			probed := make(chan error, 1)
			go func() { _, err := svc.Probe(ctx, srv.ID); probed <- err }()
			select {
			case <-entered:
			case err := <-probed:
				t.Fatalf("probe never entered executor: %v", err)
			}
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			select {
			case err := <-probed:
				assertAppError(t, err, 504, apperr.CodeSSHTimeout)
			case <-time.After(2 * time.Second):
				t.Fatal("1s probe blocked on deferred write")
			}

			short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			if err := svc.Shutdown(short); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("shutdown with held connection = %v, want deadline exceeded", err)
			}
			if newerSuccess {
				// Publish through the reserved connection before the queued UPDATE can run.
				if _, err := conn.ExecContext(ctx, `UPDATE servers SET status='online', last_error='', last_seen_at=? WHERE id=?`, "2026-06-01T00:00:00+08:00", srv.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			budget, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			for range 2 {
				if err := svc.Shutdown(budget); err != nil {
					t.Fatal(err)
				}
			}
			exec.execFn = nil
			if _, err := svc.Probe(ctx, srv.ID); err == nil || exec.execCalls.Load() != 1 {
				t.Fatalf("admitted a probe after shutdown: err=%v calls=%d", err, exec.execCalls.Load())
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.OpenM5Fixture(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			got, err := server.NewRepository(reopened).GetByID(ctx, srv.ID)
			if err != nil {
				t.Fatal(err)
			}
			if newerSuccess {
				if got.Status != server.StatusOnline || got.LastError != "" {
					t.Fatalf("new success overwritten: %s %q", got.Status, got.LastError)
				}
			} else if got.Status != server.StatusOffline || !strings.Contains(got.LastError, "timed out") {
				t.Fatalf("lost offline observation: %s %q", got.Status, got.LastError)
			}
		})
	}
}

func TestService_Probe_TimeoutAndMismatchAndAuthError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	execMock := &mockExecutor{}
	repo := server.NewRepository(db)
	// Configure short 1s probe timeout to also verify hard context timeout enforcement.
	svc := server.NewService(repo, execMock, 30, 1, logger)

	const (
		secretVal     = "probe-very-secret-password-8842"
		passphraseVal = "probe-very-secret-passphrase-3319"
	)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:          "node-err",
		Host:          "192.0.2.101",
		Username:      "ops",
		AuthType:      remote.AuthTypePrivateKey,
		SSHSecret:     secretVal,
		SSHPassphrase: passphraseVal,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := repo.UpdateHostKeyFingerprint(ctx, srv.ID, "SHA256:old", srv.UpdatedAt); err != nil {
		t.Fatalf("seed fingerprint failed: %v", err)
	}

	// 1. Timeout error -> 504 SSH_TIMEOUT, status=offline, last_error non-empty.
	execMock.execFn = func(execCtx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		if _, hasDeadline := execCtx.Deadline(); !hasDeadline {
			t.Fatal("Probe must pass a context with hard deadline to Executor.Exec")
		}
		return remote.CommandResult{}, &remote.TimeoutError{Message: "timed out"}
	}
	_, err = svc.Probe(ctx, srv.ID)
	timeoutAppErr := assertAppError(t, err, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
	if details, ok := timeoutAppErr.Details.(map[string]any); !ok || details["timeout_sec"] != 1 {
		t.Fatalf("SSH_TIMEOUT details = %#v, want timeout_sec=1", timeoutAppErr.Details)
	}
	afterTimeout, err := svc.Get(ctx, srv.ID)
	if err != nil {
		t.Fatalf("Get after timeout failed: %v", err)
	}
	if afterTimeout.Status != server.StatusOffline || strings.TrimSpace(afterTimeout.LastError) == "" {
		t.Fatalf("after timeout server = {status:%q last_error:%q}, want offline with non-empty last_error", afterTimeout.Status, afterTimeout.LastError)
	}

	// 2. HostKeyMismatchError -> 409 SSH_HOSTKEY_MISMATCH with dual fingerprints; stored fingerprint untouched.
	execMock.execFn = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.HostKeyMismatchError{
			ExpectedFingerprint: "SHA256:old",
			ObservedFingerprint: "SHA256:new",
		}
	}
	_, err = svc.Probe(ctx, srv.ID)
	mismatchAppErr := assertAppError(t, err, http.StatusConflict, apperr.CodeSSHHostKeyMismatch)
	details, ok := mismatchAppErr.Details.(map[string]any)
	if !ok || details["expected_fingerprint"] != "SHA256:old" || details["observed_fingerprint"] != "SHA256:new" {
		t.Fatalf("SSH_HOSTKEY_MISMATCH details = %#v, want expected=SHA256:old observed=SHA256:new", mismatchAppErr.Details)
	}
	afterMismatch, err := svc.Get(ctx, srv.ID)
	if err != nil {
		t.Fatalf("Get after mismatch failed: %v", err)
	}
	if afterMismatch.HostKeyFingerprint != "SHA256:old" {
		t.Fatalf("HostKeyFingerprint after mismatch = %q, want unchanged %q", afterMismatch.HostKeyFingerprint, "SHA256:old")
	}

	// 3. AuthError -> 502 SSH_AUTH_FAILED; last_error and logs never contain ssh_secret or ssh_passphrase.
	execMock.execFn = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.AuthError{
			Message: "ssh authentication failed (unexpected echo: " + secretVal + " " + passphraseVal + ")",
		}
	}
	_, err = svc.Probe(ctx, srv.ID)
	authAppErr := assertAppError(t, err, http.StatusBadGateway, apperr.CodeSSHAuthFailed)
	if strings.Contains(authAppErr.Error(), secretVal) || strings.Contains(authAppErr.Error(), passphraseVal) {
		t.Fatalf("AuthError response leaked secret: %s", authAppErr.Error())
	}
	afterAuth, err := svc.Get(ctx, srv.ID)
	if err != nil {
		t.Fatalf("Get after auth failure failed: %v", err)
	}
	if afterAuth.Status != server.StatusOffline || strings.TrimSpace(afterAuth.LastError) == "" {
		t.Fatalf("after auth failure status=%q last_error=%q", afterAuth.Status, afterAuth.LastError)
	}
	if strings.Contains(afterAuth.LastError, secretVal) || strings.Contains(afterAuth.LastError, passphraseVal) {
		t.Fatalf("last_error leaked credentials: %q", afterAuth.LastError)
	}
	if strings.Contains(logBuf.String(), secretVal) || strings.Contains(logBuf.String(), passphraseVal) {
		t.Fatalf("service logs leaked credentials:\n%s", logBuf.String())
	}

	// 4. Blocking executor honors hard probe timeout context and returns 504 SSH_TIMEOUT.
	execMock.execFn = func(execCtx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		<-execCtx.Done()
		return remote.CommandResult{}, execCtx.Err()
	}
	_, err = svc.Probe(ctx, srv.ID)
	assertAppError(t, err, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
}

func TestService_TrustHostKey_RequiresConfirmBoolAndUpdatesFingerprint(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	execMock := &mockExecutor{
		fetchHostKeyFn: func(_ context.Context, _ remote.Target) (string, error) {
			return "SHA256:rotated", nil
		},
	}
	repo := server.NewRepository(db)
	svc := server.NewService(repo, execMock, 30, 10, nil)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:      "node-trust",
		Host:      "192.0.2.102",
		Username:  "ops",
		AuthType:  remote.AuthTypePassword,
		SSHSecret: "trust-secret",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := repo.UpdateHostKeyFingerprint(ctx, srv.ID, "SHA256:initial", srv.UpdatedAt); err != nil {
		t.Fatalf("seed fingerprint failed: %v", err)
	}

	// confirm_change == false -> 400 VALIDATION_ERROR, FetchHostKey never called, fingerprint unchanged.
	_, err = svc.TrustHostKey(ctx, srv.ID, false)
	assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
	if got := execMock.fetchCalls.Load(); got != 0 {
		t.Fatalf("FetchHostKey calls = %d, want 0 when confirmChange is false", got)
	}
	unchanged, err := svc.Get(ctx, srv.ID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if unchanged.HostKeyFingerprint != "SHA256:initial" {
		t.Fatalf("HostKeyFingerprint = %q, want unchanged %q", unchanged.HostKeyFingerprint, "SHA256:initial")
	}

	// confirm_change == true -> FetchHostKey called once and DB updated to SHA256:rotated.
	updated, err := svc.TrustHostKey(ctx, srv.ID, true)
	if err != nil {
		t.Fatalf("TrustHostKey(true) failed: %v", err)
	}
	if got := execMock.fetchCalls.Load(); got != 1 {
		t.Fatalf("FetchHostKey calls = %d, want 1", got)
	}
	if updated.HostKeyFingerprint != "SHA256:rotated" {
		t.Fatalf("updated.HostKeyFingerprint = %q, want %q", updated.HostKeyFingerprint, "SHA256:rotated")
	}
	persisted, err := svc.Get(ctx, srv.ID)
	if err != nil {
		t.Fatalf("Get after TrustHostKey failed: %v", err)
	}
	if persisted.HostKeyFingerprint != "SHA256:rotated" {
		t.Fatalf("persisted.HostKeyFingerprint = %q, want %q", persisted.HostKeyFingerprint, "SHA256:rotated")
	}
}

func TestProbeImmediateFailurePreservesNewerSuccess(t *testing.T) {
	for _, failure := range []string{"ssh", "exit", "parse"} {
		t.Run(failure, func(t *testing.T) {
			repo := server.NewRepository(openTestDB(t))
			svc := server.NewService(repo, &mockExecutor{execFn: func(ctx context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
				if err := repo.MarkOnlineForEndpoint(ctx, target.ServerID, target.Host, target.Port, "2026-12-02T00:00:00Z", "2026-12-02T00:00:00Z"); err != nil {
					t.Fatal(err)
				}
				switch failure {
				case "ssh":
					return remote.CommandResult{}, &remote.ConnectError{Message: "connection failed"}
				case "exit":
					return remote.CommandResult{ExitCode: 1}, nil
				default:
					return remote.CommandResult{Stdout: "invalid"}, nil
				}
			}}, 30, 10, nil)
			srv, err := svc.Create(t.Context(), server.CreateInput{Name: "node", Host: "192.0.2.5", Username: "ops", AuthType: remote.AuthTypePassword, SSHSecret: "pw"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Probe(t.Context(), srv.ID); err == nil {
				t.Fatal("expected probe failure")
			}
			after, err := svc.Get(t.Context(), srv.ID)
			if err != nil || after.Status != server.StatusOnline || after.LastError != "" {
				t.Fatalf("after newer success: status=%s err=%v", after.Status, err)
			}
		})
	}
}

func TestService_Probe_CallerCancelDoesNotMarkOnlineServerOffline(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	repo := server.NewRepository(db)

	started := make(chan struct{})
	execMock := &mockExecutor{
		execFn: func(execCtx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
			close(started)
			<-execCtx.Done()
			return remote.CommandResult{}, execCtx.Err()
		},
	}
	svc := server.NewService(repo, execMock, 30, 10, nil)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:      "healthy-node",
		Host:      "192.0.2.150",
		Username:  "ops",
		AuthType:  remote.AuthTypePassword,
		SSHSecret: "pw",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := repo.UpdateProbeResult(ctx, srv.ID, server.ProbeUpdate{
		OSInfo:       "Ubuntu 24.04",
		Arch:         "x86_64",
		Capabilities: server.Capabilities{Systemd: true},
		LastSeenAt:   srv.CreatedAt,
		UpdatedAt:    srv.CreatedAt,
	}); err != nil {
		t.Fatalf("seed online state failed: %v", err)
	}

	reqCtx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, err := svc.Probe(reqCtx, srv.ID)
		errCh <- err
	}()

	<-started
	cancel()

	probeErr := <-errCh
	if !errors.Is(probeErr, context.Canceled) {
		t.Fatalf("Probe after caller cancel err = %v, want context.Canceled", probeErr)
	}

	after, err := svc.Get(ctx, srv.ID)
	if err != nil {
		t.Fatalf("Get after canceled probe failed: %v", err)
	}
	if after.Status != server.StatusOnline {
		t.Fatalf("status after caller-canceled probe = %q, want unchanged %q", after.Status, server.StatusOnline)
	}
	if after.LastError != "" {
		t.Fatalf("last_error after caller-canceled probe = %q, want empty", after.LastError)
	}
}

func TestService_ConcurrentPatchAndProbeNoCrossEndpointPollution(t *testing.T) {
	t.Parallel()

	t.Run("in-flight Probe for host A does not pollute host B after Patch changes host", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		db := openTestDB(t)
		repo := server.NewRepository(db)

		probeStarted := make(chan struct{})
		releaseProbe := make(chan struct{})
		var learnErr error
		execMock := &mockExecutor{
			execFn: func(cbCtx context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
				close(probeStarted)
				<-releaseProbe
				if target.OnHostKeyLearned != nil {
					learnErr = target.OnHostKeyLearned(cbCtx, "SHA256:host-a-key")
					if learnErr != nil {
						return remote.CommandResult{}, learnErr
					}
				}
				return remote.CommandResult{
					Stdout: "OS_PRETTY_NAME=HostA Linux\nARCH=x86_64\nCPU_CORES=2\nMEM_TOTAL_BYTES=1024\nCAP_SUDO=true\nCAP_SYSTEMD=true\nCAP_DOCKER_COMPOSE=false\n",
				}, nil
			},
		}
		svc := server.NewService(repo, execMock, 30, 10, nil)

		srv, err := svc.Create(ctx, server.CreateInput{
			Name:      "switchable",
			Host:      "192.0.2.10",
			Username:  "ops",
			AuthType:  remote.AuthTypePassword,
			SSHSecret: "pw",
		})
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.Probe(ctx, srv.ID)
			errCh <- err
		}()

		<-probeStarted
		// User realizes host IP was wrong and patches host to Host B before Host A probe finishes.
		if _, err := svc.Patch(ctx, srv.ID, server.PatchInput{Host: strPtr("192.0.2.20")}); err != nil {
			t.Fatalf("Patch(host) failed: %v", err)
		}
		close(releaseProbe)

		probeErr := <-errCh
		assertAppError(t, probeErr, http.StatusConflict, apperr.CodeConflict)
		if learnErr == nil {
			t.Fatal("expected OnHostKeyLearned for stale endpoint host A to fail, got nil")
		}

		current, err := svc.Get(ctx, srv.ID)
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if current.Host != "192.0.2.20" {
			t.Fatalf("Host = %q, want 192.0.2.20", current.Host)
		}
		if current.HostKeyFingerprint != "" {
			t.Fatalf("Host B polluted with stale Host A fingerprint %q", current.HostKeyFingerprint)
		}
		if current.Status != server.StatusUnknown {
			t.Fatalf("Host B status = %q, want unchanged %q", current.Status, server.StatusUnknown)
		}
		if current.OSInfo != "" {
			t.Fatalf("Host B os_info polluted with %q", current.OSInfo)
		}
	})

	t.Run("in-flight Probe completion for host A after Patch does not write online or offline onto host B", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		db := openTestDB(t)
		repo := server.NewRepository(db)

		probeStarted := make(chan struct{})
		releaseProbe := make(chan struct{})
		execMock := &mockExecutor{
			execFn: func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
				close(probeStarted)
				<-releaseProbe
				return remote.CommandResult{
					Stdout: "OS_PRETTY_NAME=HostA Linux\nARCH=x86_64\nCPU_CORES=2\nMEM_TOTAL_BYTES=1024\nCAP_SUDO=true\nCAP_SYSTEMD=true\nCAP_DOCKER_COMPOSE=false\n",
				}, nil
			},
		}
		svc := server.NewService(repo, execMock, 30, 10, nil)

		srv, err := svc.Create(ctx, server.CreateInput{
			Name:      "switchable-2",
			Host:      "192.0.2.11",
			Username:  "ops",
			AuthType:  remote.AuthTypePassword,
			SSHSecret: "pw",
		})
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}
		if err := repo.UpdateHostKeyFingerprint(ctx, srv.ID, "SHA256:known-a", srv.UpdatedAt); err != nil {
			t.Fatalf("seed fingerprint failed: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.Probe(ctx, srv.ID)
			errCh <- err
		}()

		<-probeStarted
		if _, err := svc.Patch(ctx, srv.ID, server.PatchInput{Host: strPtr("192.0.2.21")}); err != nil {
			t.Fatalf("Patch(host) failed: %v", err)
		}
		close(releaseProbe)

		probeErr := <-errCh
		assertAppError(t, probeErr, http.StatusConflict, apperr.CodeConflict)

		current, err := svc.Get(ctx, srv.ID)
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if current.Status != server.StatusUnknown || current.OSInfo != "" || current.HostKeyFingerprint != "" {
			t.Fatalf("Host B polluted by in-flight Host A probe: %+v", current)
		}
	})

	t.Run("in-flight TrustHostKey for host A does not write fingerprint onto host B", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		db := openTestDB(t)
		repo := server.NewRepository(db)

		fetchStarted := make(chan struct{})
		releaseFetch := make(chan struct{})
		execMock := &mockExecutor{
			fetchHostKeyFn: func(_ context.Context, _ remote.Target) (string, error) {
				close(fetchStarted)
				<-releaseFetch
				return "SHA256:host-a-rotated", nil
			},
		}
		svc := server.NewService(repo, execMock, 30, 10, nil)

		srv, err := svc.Create(ctx, server.CreateInput{
			Name:      "switchable-trust",
			Host:      "192.0.2.12",
			Username:  "ops",
			AuthType:  remote.AuthTypePassword,
			SSHSecret: "pw",
		})
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.TrustHostKey(ctx, srv.ID, true)
			errCh <- err
		}()

		<-fetchStarted
		if _, err := svc.Patch(ctx, srv.ID, server.PatchInput{Port: intPtr(2222)}); err != nil {
			t.Fatalf("Patch(port) failed: %v", err)
		}
		close(releaseFetch)

		trustErr := <-errCh
		assertAppError(t, trustErr, http.StatusConflict, apperr.CodeConflict)

		current, err := svc.Get(ctx, srv.ID)
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if current.Port != 2222 || current.HostKeyFingerprint != "" || current.Status != server.StatusUnknown {
			t.Fatalf("Host B (port 2222) polluted by in-flight TrustHostKey for port 22: %+v", current)
		}
	})
}

type recordingInvalidator struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingInvalidator) Invalidate(serverID string) {
	r.mu.Lock()
	r.calls = append(r.calls, serverID)
	r.mu.Unlock()
}

func (r *recordingInvalidator) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.calls...)
	r.calls = nil
	return out
}

func TestService_ConnectionInvalidator_PreciseTriggerSemantics(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openTestDB(t)
	repo := server.NewRepository(db)

	var fetchErr error
	fetchFP := "SHA256:trusted-new-fingerprint"
	execMock := &mockExecutor{
		fetchHostKeyFn: func(_ context.Context, _ remote.Target) (string, error) {
			if fetchErr != nil {
				return "", fetchErr
			}
			return fetchFP, nil
		},
	}

	svc := server.NewService(repo, execMock, 30, 10, nil)
	inv := &recordingInvalidator{}
	svc.SetConnectionInvalidator(inv)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:               "conn-inv-node",
		Host:               "192.0.2.30",
		Port:               intPtr(22),
		Username:           "ops",
		AuthType:           remote.AuthTypePrivateKey,
		SSHSecret:          "private-key-v1",
		SSHPassphrase:      "passphrase-v1",
		UseSudo:            boolPtr(false),
		ManagedRoot:        strPtr("/opt/stackpier"),
		MonitorEnabled:     boolPtr(true),
		MonitorIntervalSec: intPtr(30),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if calls := inv.take(); len(calls) != 0 {
		t.Fatalf("Create should not invalidate connections, got %v", calls)
	}

	// 1. Non-connection field patches must NOT trigger Invalidate.
	if _, err := svc.Patch(ctx, srv.ID, server.PatchInput{
		Name:               strPtr("conn-inv-renamed"),
		MonitorEnabled:     boolPtr(false),
		MonitorIntervalSec: intPtr(60),
		UseSudo:            boolPtr(true),
		ManagedRoot:        strPtr("/srv/stackpier"),
	}); err != nil {
		t.Fatalf("Patch(non-connection fields) failed: %v", err)
	}
	if calls := inv.take(); len(calls) != 0 {
		t.Fatalf("Patch(non-connection fields) must not invalidate, got %v", calls)
	}

	// 2. Patch passing identical values for connection fields (including trimmed host/username) must NOT trigger Invalidate.
	if _, err := svc.Patch(ctx, srv.ID, server.PatchInput{
		Host:          strPtr(" 192.0.2.30 "),
		Port:          intPtr(22),
		Username:      strPtr(" ops "),
		AuthType:      strPtr(remote.AuthTypePrivateKey),
		SSHSecret:     strPtr("private-key-v1"),
		SSHPassphrase: strPtr("passphrase-v1"),
	}); err != nil {
		t.Fatalf("Patch(identical connection fields) failed: %v", err)
	}
	if calls := inv.take(); len(calls) != 0 {
		t.Fatalf("Patch(identical connection fields) must not invalidate, got %v", calls)
	}

	// 3. Failed Patch (validation error / not found) must NOT trigger Invalidate.
	if _, err := svc.Patch(ctx, srv.ID, server.PatchInput{
		Host: strPtr("192.0.2.31"),
		Port: intPtr(70000),
	}); err == nil {
		t.Fatal("expected validation error for invalid port")
	}
	if _, err := svc.Patch(ctx, "missing-id", server.PatchInput{Host: strPtr("192.0.2.31")}); err == nil {
		t.Fatal("expected not found error for missing server")
	}
	if calls := inv.take(); len(calls) != 0 {
		t.Fatalf("failed Patch must not invalidate, got %v", calls)
	}

	// 4. Each actual connection field change MUST trigger Invalidate(srv.ID) exactly once.
	connPatches := []struct {
		name string
		in   server.PatchInput
	}{
		{name: "host", in: server.PatchInput{Host: strPtr("192.0.2.31")}},
		{name: "port", in: server.PatchInput{Port: intPtr(2222)}},
		{name: "username", in: server.PatchInput{Username: strPtr("deploy")}},
		{name: "ssh_secret", in: server.PatchInput{SSHSecret: strPtr("private-key-v2")}},
		{name: "ssh_passphrase", in: server.PatchInput{SSHPassphrase: strPtr("passphrase-v2")}},
		{name: "auth_type", in: server.PatchInput{AuthType: strPtr(remote.AuthTypePassword)}},
	}
	for _, tc := range connPatches {
		if _, err := svc.Patch(ctx, srv.ID, tc.in); err != nil {
			t.Fatalf("Patch(%s) failed: %v", tc.name, err)
		}
		calls := inv.take()
		if len(calls) != 1 || calls[0] != srv.ID {
			t.Fatalf("Patch(%s) invalidate calls = %v, want [%s]", tc.name, calls, srv.ID)
		}
	}

	// 5. TrustHostKey: rejected/failed calls must NOT invalidate; successful call MUST invalidate once.
	if _, err := svc.TrustHostKey(ctx, srv.ID, false); err == nil {
		t.Fatal("expected validation error when confirm_change=false")
	}
	fetchErr = &remote.ConnectError{Message: "dial failed"}
	if _, err := svc.TrustHostKey(ctx, srv.ID, true); err == nil {
		t.Fatal("expected connect error when FetchHostKey fails")
	}
	if calls := inv.take(); len(calls) != 0 {
		t.Fatalf("failed TrustHostKey must not invalidate, got %v", calls)
	}

	fetchErr = nil
	if _, err := svc.TrustHostKey(ctx, srv.ID, true); err != nil {
		t.Fatalf("TrustHostKey(true) failed: %v", err)
	}
	if calls := inv.take(); len(calls) != 1 || calls[0] != srv.ID {
		t.Fatalf("TrustHostKey(true) invalidate calls = %v, want [%s]", calls, srv.ID)
	}

	// 6. Delete: blocked or not-found delete must NOT invalidate; successful delete MUST invalidate once.
	if err := svc.Delete(ctx, "missing-id"); err == nil {
		t.Fatal("expected not found on Delete(missing-id)")
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE test_workloads (
			id        TEXT PRIMARY KEY,
			server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT
		);
		INSERT INTO test_workloads (id, server_id) VALUES ('w-inv-1', ?);
	`, srv.ID); err != nil {
		t.Fatalf("insert blocking workload: %v", err)
	}
	if err := svc.Delete(ctx, srv.ID); err == nil {
		t.Fatal("expected SERVER_HAS_WORKLOADS error on Delete")
	}
	if calls := inv.take(); len(calls) != 0 {
		t.Fatalf("failed/blocked Delete must not invalidate, got %v", calls)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM test_workloads WHERE id = 'w-inv-1'`); err != nil {
		t.Fatalf("cleanup blocking workload: %v", err)
	}
	if err := svc.Delete(ctx, srv.ID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if calls := inv.take(); len(calls) != 1 || calls[0] != srv.ID {
		t.Fatalf("Delete invalidate calls = %v, want [%s]", calls, srv.ID)
	}

	// 7. Clearing invalidator to nil remains safe.
	svc.SetConnectionInvalidator(nil)
	srv2, err := svc.Create(ctx, server.CreateInput{
		Name:      "no-inv",
		Host:      "192.0.2.32",
		Username:  "ops",
		AuthType:  remote.AuthTypePassword,
		SSHSecret: "pw",
	})
	if err != nil {
		t.Fatalf("Create srv2 failed: %v", err)
	}
	if _, err := svc.Patch(ctx, srv2.ID, server.PatchInput{Host: strPtr("192.0.2.33")}); err != nil {
		t.Fatalf("Patch srv2 without invalidator failed: %v", err)
	}
	if err := svc.Delete(ctx, srv2.ID); err != nil {
		t.Fatalf("Delete srv2 without invalidator failed: %v", err)
	}
}

func TestService_MappingTargetHistoryAllowsManagedRootUpdateAndServerDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)
	mockExec := &mockExecutor{}
	svc := server.NewService(server.NewRepository(db), mockExec, 30, 10, nil)

	srv, err := svc.Create(ctx, server.CreateInput{
		Name:           "history-host",
		Host:           "192.0.2.91",
		Username:       "root",
		AuthType:       remote.AuthTypePassword,
		SSHSecret:      "secret-pw",
		ManagedRoot:    strPtr("/opt/stackpier"),
		MonitorEnabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("Create server failed: %v", err)
	}

	// Seed leftover mapping target & ref history with zero workloads and zero active tasks.
	now := "2026-04-01T10:00:00+08:00"
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workload_mapping_targets (
			id, server_id, target_path, kind, workload_slug,
			sync_state, first_seen_at, last_synced_at, last_delete_result, last_delete_at
		) VALUES ('mt-hist-1', ?, '/opt/stackpier/workloads/old/config/app.toml', 'file', 'old', 'synced', ?, ?, '', NULL)
	`, srv.ID, now, now); err != nil {
		t.Fatalf("seed workload_mapping_targets: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workload_mapping_refs (
			target_id, workload_id, workload_slug, workload_name, raw_mapping, active, detached, updated_at
		) VALUES ('mt-hist-1', 'wl-removed', 'old', 'Old App', 'app.toml:config/app.toml', 0, 0, ?)
	`, now); err != nil {
		t.Fatalf("seed workload_mapping_refs: %v", err)
	}

	// 1. Updating managed_root is allowed when no workloads or active tasks exist.
	updated, err := svc.Patch(ctx, srv.ID, server.PatchInput{ManagedRoot: strPtr("/srv/stackpier")})
	if err != nil {
		t.Fatalf("Patch managed_root with leftover mapping history failed: %v", err)
	}
	if updated.ManagedRoot != "/srv/stackpier" {
		t.Fatalf("ManagedRoot = %q, want /srv/stackpier", updated.ManagedRoot)
	}

	// 2. Deleting server succeeds, cascades local mapping history, and issues zero SSH calls.
	if err := svc.Delete(ctx, srv.ID); err != nil {
		t.Fatalf("Delete server with leftover mapping history failed: %v", err)
	}
	if mockExec.execCalls.Load() != 0 {
		t.Fatalf("Delete server with mapping history must not touch remote host, got %d exec calls", mockExec.execCalls.Load())
	}
	var targetCount, refCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_targets WHERE server_id = ?`, srv.ID).Scan(&targetCount); err != nil {
		t.Fatalf("count targets: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_refs WHERE target_id = 'mt-hist-1'`).Scan(&refCount); err != nil {
		t.Fatalf("count refs: %v", err)
	}
	if targetCount != 0 || refCount != 0 {
		t.Fatalf("expected cascaded local mapping history cleanup, got targets=%d refs=%d", targetCount, refCount)
	}
}
