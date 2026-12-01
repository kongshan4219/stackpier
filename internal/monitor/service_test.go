package monitor_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/monitor"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
)

// fakeClock provides a concurrency-safe controllable clock anchored in Asia/Shanghai.
type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{cur: t.In(clock.Location())}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
	return c.cur
}

// syncBuffer is a concurrency-safe bytes.Buffer for capturing slog output across goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type mockExecutor struct {
	execFn func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
}

func (m *mockExecutor) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if m.execFn == nil {
		return remote.CommandResult{}, errors.New("mockExecutor.execFn not configured")
	}
	return m.execFn(ctx, target, cmd)
}

func (m *mockExecutor) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "", errors.New("unexpected FetchHostKey call in monitor test")
}

// buildProbeStdout constructs valid sectioned output matching monitor.ParseMetricOutput.
func buildProbeStdout(
	stat1 string,
	stat2 string,
	load1, load5, load15 float64,
	memTotalKiB, memAvailKiB int64,
	rxBytes, txBytes uint64,
	uptimeSec int64,
) string {
	var b strings.Builder
	b.WriteString("===SP_STAT_1===\n")
	b.WriteString(stat1)
	b.WriteString("\n")
	if stat2 != "" {
		b.WriteString("===SP_STAT_2===\n")
		b.WriteString(stat2)
		b.WriteString("\n")
	}
	b.WriteString("===SP_LOADAVG===\n")
	fmt.Fprintf(&b, "%.2f %.2f %.2f 1/120 1234\n", load1, load5, load15)
	b.WriteString("===SP_MEMINFO===\n")
	fmt.Fprintf(&b, "MemTotal:       %d kB\n", memTotalKiB)
	fmt.Fprintf(&b, "MemAvailable:   %d kB\n", memAvailKiB)
	b.WriteString("===SP_DF===\n")
	b.WriteString("Filesystem     Type     1B-blocks        Used   Available Capacity Mounted on\n")
	b.WriteString("/dev/vda1      ext4   40000000000 10000000000 30000000000      25% /\n")
	b.WriteString("tmpfs          tmpfs   2000000000   100000000  1900000000       5% /run\n")
	b.WriteString("/dev/vdb1      xfs   100000000000 50000000000 50000000000      50% /data\n")
	b.WriteString("===SP_NET_DEV===\n")
	b.WriteString("Inter-|   Receive                                                |  Transmit\n")
	b.WriteString(" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n")
	b.WriteString("    lo: 9999999 100 0 0 0 0 0 0 9999999 100 0 0 0 0 0 0\n")
	fmt.Fprintf(&b, "  eth0: %d 100 0 0 0 0 0 0 %d 100 0 0 0 0 0 0\n", rxBytes, txBytes)
	b.WriteString("===SP_UPTIME===\n")
	fmt.Fprintf(&b, "%d.42 9999.00\n", uptimeSec)
	return b.String()
}

func assertMonitorAppError(t *testing.T, err error, wantStatus int, wantCode string) *apperr.AppError {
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

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func TestServerRepository_MarkOnlineForEndpoint(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, _ := openMonitorTestDB(t)

	createdAt := "2026-12-01T09:00:00+08:00"
	srv := server.Server{
		ID:                 "srv-mark-online",
		Name:               "node-online",
		Host:               "192.0.2.50",
		Port:               2222,
		Username:           "ops",
		AuthType:           remote.AuthTypePassword,
		SSHSecret:          "secret-mark-online",
		HostKeyFingerprint: "SHA256:existing-fp",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 30,
		Status:             server.StatusOffline,
		LastError:          "previous connection refused",
		OSInfo:             "Ubuntu 24.04.1 LTS",
		Arch:               "x86_64",
		CPUCores:           8,
		MemoryTotalBytes:   16 * 1024 * 1024 * 1024,
		Capabilities: server.Capabilities{
			Sudo:          true,
			Systemd:       true,
			DockerCompose: true,
		},
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}
	if err := srvRepo.Create(ctx, srv); err != nil {
		t.Fatalf("srvRepo.Create failed: %v", err)
	}

	seenAt := "2026-12-01T10:00:00+08:00"
	if err := srvRepo.MarkOnlineForEndpoint(ctx, srv.ID, srv.Host, srv.Port, seenAt, seenAt); err != nil {
		t.Fatalf("MarkOnlineForEndpoint failed: %v", err)
	}

	got, err := srvRepo.GetByID(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if got.Status != server.StatusOnline {
		t.Errorf("Status = %q, want %q", got.Status, server.StatusOnline)
	}
	if got.LastError != "" {
		t.Errorf("LastError = %q, want empty", got.LastError)
	}
	if got.LastSeenAt == nil || *got.LastSeenAt != seenAt {
		t.Errorf("LastSeenAt = %v, want %q", got.LastSeenAt, seenAt)
	}
	if got.UpdatedAt != seenAt {
		t.Errorf("UpdatedAt = %q, want %q", got.UpdatedAt, seenAt)
	}
	if got.OSInfo != srv.OSInfo || got.Arch != srv.Arch || got.CPUCores != srv.CPUCores ||
		got.MemoryTotalBytes != srv.MemoryTotalBytes || got.Capabilities != srv.Capabilities ||
		got.HostKeyFingerprint != srv.HostKeyFingerprint {
		t.Errorf("MarkOnlineForEndpoint clobbered probe metadata/fingerprint: got=%+v", got)
	}

	// Mismatched host must return ErrEndpointChanged without altering record.
	later := "2026-12-01T10:05:00+08:00"
	if err := srvRepo.MarkOnlineForEndpoint(ctx, srv.ID, "192.0.2.99", srv.Port, later, later); !errors.Is(err, server.ErrEndpointChanged) {
		t.Fatalf("MarkOnlineForEndpoint with wrong host err = %v, want server.ErrEndpointChanged", err)
	}
	// Mismatched port must return ErrEndpointChanged without altering record.
	if err := srvRepo.MarkOnlineForEndpoint(ctx, srv.ID, srv.Host, 22, later, later); !errors.Is(err, server.ErrEndpointChanged) {
		t.Fatalf("MarkOnlineForEndpoint with wrong port err = %v, want server.ErrEndpointChanged", err)
	}
	// Missing server must return ErrNotFound.
	if err := srvRepo.MarkOnlineForEndpoint(ctx, "does-not-exist", srv.Host, srv.Port, later, later); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("MarkOnlineForEndpoint missing id err = %v, want server.ErrNotFound", err)
	}

	afterMismatch, err := srvRepo.GetByID(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetByID after mismatch failed: %v", err)
	}
	if afterMismatch.LastSeenAt == nil || *afterMismatch.LastSeenAt != seenAt {
		t.Fatalf("LastSeenAt changed after endpoint mismatch: got %v, want %q", afterMismatch.LastSeenAt, seenAt)
	}
}

func TestService_CollectOnce_InitialAndSubsequentDeltaAndPreservesProbeMetadata(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, monRepo := openMonitorTestDB(t)

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, clock.Location())
	clk := newFakeClock(t0)

	// Pre-seed a previously probed server with metadata/capabilities and empty host_key_fingerprint
	// (e.g. after endpoint change or initial first-trust via monitor).
	srv := server.Server{
		ID:                 "srv-delta-1",
		Name:               "delta-node",
		Host:               "192.0.2.11",
		Port:               22,
		Username:           "ops",
		AuthType:           remote.AuthTypePassword,
		SSHSecret:          "delta-secret-val",
		HostKeyFingerprint: "",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 30,
		Status:             server.StatusUnknown,
		LastError:          "stale error",
		OSInfo:             "Debian GNU/Linux 12",
		Arch:               "arm64",
		CPUCores:           4,
		MemoryTotalBytes:   8 * 1024 * 1024 * 1024,
		Capabilities: server.Capabilities{
			Sudo:          true,
			Systemd:       true,
			DockerCompose: false,
		},
		CreatedAt: clock.FormatRFC3339(t0.Add(-time.Hour)),
		UpdatedAt: clock.FormatRFC3339(t0.Add(-time.Hour)),
	}
	if err := srvRepo.Create(ctx, srv); err != nil {
		t.Fatalf("seed server failed: %v", err)
	}

	const learnedFP = "SHA256:first-trust-monitor-fp-01"
	var (
		mu      sync.Mutex
		cmds    []string
		targets []remote.Target
		callNum int
	)
	exec := &mockExecutor{
		execFn: func(cbCtx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			mu.Lock()
			callNum++
			n := callNum
			cmds = append(cmds, cmd)
			targets = append(targets, target)
			mu.Unlock()

			if n == 1 {
				if target.OnHostKeyLearned == nil {
					return remote.CommandResult{}, errors.New("expected non-nil OnHostKeyLearned callback")
				}
				if err := target.OnHostKeyLearned(cbCtx, learnedFP); err != nil {
					return remote.CommandResult{}, err
				}
				// CPU1: total=1000, idle=800; CPU2: total=1200, idle=950 -> deltaTotal=200, deltaIdle=150 -> busy=50 -> 25.00%
				stdout := buildProbeStdout(
					"cpu  200 0 0 800 0 0 0 0 0 0",
					"cpu  250 0 0 950 0 0 0 0 0 0",
					0.50, 0.40, 0.30,
					4096, 1024, // memUsed = 3072 KiB
					10000, 20000,
					3600,
				)
				return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
			}

			// Second call (30s later):
			// prevCPU = CPU2 (total=1200, idle=950).
			// curCPU  = CPU1 (total=2200, idle=1550) -> deltaTotal=1000, deltaIdle=600 -> busy=400 -> 40.00%.
			// Net delta over 30s: rx += 30000 -> 1000 B/s; tx += 15000 -> 500 B/s.
			stdout := buildProbeStdout(
				"cpu  650 0 0 1550 0 0 0 0 0 0",
				"",
				1.25, 0.90, 0.70,
				4096, 2048, // memUsed = 2048 KiB
				40000, 35000,
				3630,
			)
			return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
		},
	}

	var logBuf syncBuffer
	svc := monitor.NewService(monRepo, srvRepo, exec, monitor.Options{
		Now:    clk.Now,
		Logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	// 1st CollectOnce (initial double CPU sample + first-trust host key learning).
	if err := svc.CollectOnce(ctx, srv); err != nil {
		t.Fatalf("first CollectOnce failed: %v", err)
	}

	if len(cmds) != 1 {
		t.Fatalf("executed command count = %d, want 1", len(cmds))
	}
	if !strings.Contains(cmds[0], "sleep") || !strings.Contains(cmds[0], "===SP_STAT_2===") {
		t.Fatalf("first CollectOnce should send initial double-sample command with sleep, got:\n%s", cmds[0])
	}

	gotSrv1, err := srvRepo.GetByID(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetByID after first CollectOnce failed: %v", err)
	}
	if gotSrv1.HostKeyFingerprint != learnedFP {
		t.Errorf("HostKeyFingerprint = %q, want %q", gotSrv1.HostKeyFingerprint, learnedFP)
	}
	if gotSrv1.Status != server.StatusOnline {
		t.Errorf("Status = %q, want %q", gotSrv1.Status, server.StatusOnline)
	}
	if gotSrv1.LastError != "" {
		t.Errorf("LastError = %q, want empty", gotSrv1.LastError)
	}
	wantT0Str := clock.FormatRFC3339(t0)
	if gotSrv1.LastSeenAt == nil || *gotSrv1.LastSeenAt != wantT0Str {
		t.Errorf("LastSeenAt = %v, want %q", gotSrv1.LastSeenAt, wantT0Str)
	}
	if gotSrv1.OSInfo != srv.OSInfo || gotSrv1.Arch != srv.Arch || gotSrv1.CPUCores != srv.CPUCores ||
		gotSrv1.MemoryTotalBytes != srv.MemoryTotalBytes || gotSrv1.Capabilities != srv.Capabilities {
		t.Errorf("first CollectOnce clobbered existing probe metadata: got=%+v, want metadata from=%+v", gotSrv1, srv)
	}

	sample1, err := svc.GetLatest(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetLatest after first CollectOnce failed: %v", err)
	}
	if sample1 == nil {
		t.Fatal("GetLatest after first CollectOnce = nil, want sample")
	}
	if sample1.CollectedAt != wantT0Str {
		t.Errorf("sample1.CollectedAt = %q, want %q", sample1.CollectedAt, wantT0Str)
	}
	if sample1.CPUPercent != 25.0 {
		t.Errorf("sample1.CPUPercent = %.2f, want 25.00", sample1.CPUPercent)
	}
	if sample1.NetRxBytesPerSec != 0 || sample1.NetTxBytesPerSec != 0 {
		t.Errorf("sample1 net rates = (%.2f, %.2f), want (0, 0)", sample1.NetRxBytesPerSec, sample1.NetTxBytesPerSec)
	}
	if sample1.MemUsedBytes != 3072*1024 || sample1.MemTotalBytes != 4096*1024 {
		t.Errorf("sample1 mem = (%d, %d), want (%d, %d)", sample1.MemUsedBytes, sample1.MemTotalBytes, 3072*1024, 4096*1024)
	}
	if sample1.DiskUsedBytes != 10_000_000_000 || sample1.DiskTotalBytes != 40_000_000_000 || len(sample1.Disks) != 2 {
		t.Errorf("sample1 disk = (used=%d, total=%d, mounts=%d), want (10e9, 40e9, 2)",
			sample1.DiskUsedBytes, sample1.DiskTotalBytes, len(sample1.Disks))
	}

	// 2nd CollectOnce 30s later (lightweight command without sleep, cross-collection CPU + net delta).
	t1 := clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(ctx, gotSrv1); err != nil {
		t.Fatalf("second CollectOnce failed: %v", err)
	}

	if len(cmds) != 2 {
		t.Fatalf("executed command count = %d, want 2", len(cmds))
	}
	if strings.Contains(cmds[1], "sleep") || strings.Contains(cmds[1], "===SP_STAT_2===") {
		t.Fatalf("second CollectOnce must send lightweight command without sleep, got:\n%s", cmds[1])
	}
	if targets[1].HostKeyFingerprint != learnedFP {
		t.Errorf("second target HostKeyFingerprint = %q, want %q", targets[1].HostKeyFingerprint, learnedFP)
	}

	sample2, err := svc.GetLatest(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetLatest after second CollectOnce failed: %v", err)
	}
	if sample2 == nil {
		t.Fatal("GetLatest after second CollectOnce = nil")
	}
	wantT1Str := clock.FormatRFC3339(t1)
	if sample2.CollectedAt != wantT1Str {
		t.Errorf("sample2.CollectedAt = %q, want %q", sample2.CollectedAt, wantT1Str)
	}
	if sample2.CPUPercent != 40.0 {
		t.Errorf("sample2.CPUPercent = %.2f, want 40.00", sample2.CPUPercent)
	}
	if sample2.NetRxBytesPerSec != 1000.0 || sample2.NetTxBytesPerSec != 500.0 {
		t.Errorf("sample2 net rates = (rx=%.2f, tx=%.2f), want (1000.00, 500.00)", sample2.NetRxBytesPerSec, sample2.NetTxBytesPerSec)
	}
	if sample2.UptimeSec != 3630 {
		t.Errorf("sample2.UptimeSec = %d, want 3630", sample2.UptimeSec)
	}

	gotSrv2, err := srvRepo.GetByID(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetByID after second CollectOnce failed: %v", err)
	}
	if gotSrv2.LastSeenAt == nil || *gotSrv2.LastSeenAt != wantT1Str {
		t.Errorf("LastSeenAt after 2nd sample = %v, want %q", gotSrv2.LastSeenAt, wantT1Str)
	}
	if gotSrv2.OSInfo != srv.OSInfo || gotSrv2.Capabilities != srv.Capabilities {
		t.Errorf("second CollectOnce altered probe metadata: got=%+v", gotSrv2)
	}

	history, err := svc.QueryHistory(ctx, srv.ID, clock.FormatRFC3339(t0.Add(-time.Minute)), clock.FormatRFC3339(t1.Add(time.Minute)), "")
	if err != nil {
		t.Fatalf("QueryHistory failed: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("QueryHistory len = %d, want 2", len(history))
	}
}

func TestService_CollectOnce_OfflineAfterThreeFailuresAndRecovery(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, monRepo := openMonitorTestDB(t)

	const (
		secretVal     = "monitor-ssh-secret-DO-NOT-LOG-7788"
		passphraseVal = "monitor-ssh-passphrase-DO-NOT-LOG-9900"
	)

	t0 := time.Date(2026, 12, 1, 11, 0, 0, 0, clock.Location())
	clk := newFakeClock(t0)

	srv := server.Server{
		ID:                 "srv-offline-1",
		Name:               "flaky-node",
		Host:               "192.0.2.12",
		Port:               22,
		Username:           "ops",
		AuthType:           remote.AuthTypePrivateKey,
		SSHSecret:          secretVal,
		SSHPassphrase:      passphraseVal,
		HostKeyFingerprint: "SHA256:stable-fp",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 30,
		Status:             server.StatusOnline,
		CreatedAt:          clock.FormatRFC3339(t0.Add(-time.Hour)),
		UpdatedAt:          clock.FormatRFC3339(t0.Add(-time.Hour)),
	}
	if err := srvRepo.Create(ctx, srv); err != nil {
		t.Fatalf("seed server failed: %v", err)
	}

	var attempt int
	exec := &mockExecutor{
		execFn: func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
			attempt++
			switch attempt {
			case 1:
				return remote.CommandResult{}, &remote.ConnectError{
					Message: "dial failed with secret " + secretVal,
					Err:     errors.New("passphrase " + passphraseVal),
				}
			case 2:
				return remote.CommandResult{}, &remote.AuthError{
					Message: "auth rejected " + secretVal + " " + passphraseVal,
				}
			case 3:
				// Generic error carrying both secrets directly: must be redacted in last_error and logs.
				return remote.CommandResult{}, fmt.Errorf("unexpected transport failure secret=%s passphrase=%s", secretVal, passphraseVal)
			case 4:
				stdout := buildProbeStdout(
					"cpu  100 0 0 900 0 0 0 0 0 0",
					"cpu  150 0 0 950 0 0 0 0 0 0",
					0.10, 0.20, 0.30,
					4096, 2048,
					1000, 2000,
					7200,
				)
				return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
			default:
				return remote.CommandResult{}, &remote.TimeoutError{Message: "timed out"}
			}
		},
	}

	var logBuf syncBuffer
	svc := monitor.NewService(monRepo, srvRepo, exec, monitor.Options{
		OfflineFailureThreshold: 3,
		Now:                     clk.Now,
		Logger:                  slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	// Failure #1: remains online.
	if err := svc.CollectOnce(ctx, srv); err == nil {
		t.Fatal("failure #1 returned nil error, want non-nil")
	}
	got, _ := srvRepo.GetByID(ctx, srv.ID)
	if got.Status != server.StatusOnline {
		t.Fatalf("after failure #1 status = %q, want %q", got.Status, server.StatusOnline)
	}

	// Failure #2: still remains online.
	clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(ctx, srv); err == nil {
		t.Fatal("failure #2 returned nil error, want non-nil")
	}
	got, _ = srvRepo.GetByID(ctx, srv.ID)
	if got.Status != server.StatusOnline {
		t.Fatalf("after failure #2 status = %q, want %q", got.Status, server.StatusOnline)
	}

	// Failure #3: hits threshold -> marked offline with sanitized last_error.
	clk.Advance(30 * time.Second)
	err3 := svc.CollectOnce(ctx, srv)
	if err3 == nil {
		t.Fatal("failure #3 returned nil error, want non-nil")
	}
	got, _ = srvRepo.GetByID(ctx, srv.ID)
	if got.Status != server.StatusOffline {
		t.Fatalf("after failure #3 status = %q, want %q", got.Status, server.StatusOffline)
	}
	if strings.TrimSpace(got.LastError) == "" {
		t.Fatal("after failure #3 last_error is empty, want sanitized summary")
	}

	// Security assertion (SEC-01): neither last_error, returned error, nor slog buffer may contain secrets.
	for label, content := range map[string]string{
		"servers.last_error": got.LastError,
		"returned_error":     err3.Error(),
		"slog_output":        logBuf.String(),
	} {
		if strings.Contains(content, secretVal) {
			t.Errorf("%s leaked ssh_secret: %q", label, content)
		}
		if strings.Contains(content, passphraseVal) {
			t.Errorf("%s leaked ssh_passphrase: %q", label, content)
		}
	}

	// Attempt #4: recovery succeeds -> immediately online, last_error cleared, consecutiveFailures reset.
	tRec := clk.Advance(60 * time.Second)
	if err := svc.CollectOnce(ctx, srv); err != nil {
		t.Fatalf("recovery attempt #4 failed: %v", err)
	}
	got, _ = srvRepo.GetByID(ctx, srv.ID)
	if got.Status != server.StatusOnline {
		t.Fatalf("after recovery status = %q, want %q", got.Status, server.StatusOnline)
	}
	if got.LastError != "" {
		t.Fatalf("after recovery last_error = %q, want empty", got.LastError)
	}
	wantRecStr := clock.FormatRFC3339(tRec)
	if got.LastSeenAt == nil || *got.LastSeenAt != wantRecStr {
		t.Fatalf("after recovery last_seen_at = %v, want %q", got.LastSeenAt, wantRecStr)
	}

	// Attempt #5: single failure after recovery must NOT immediately flip back to offline.
	clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(ctx, srv); err == nil {
		t.Fatal("attempt #5 returned nil error, want non-nil")
	}
	got, _ = srvRepo.GetByID(ctx, srv.ID)
	if got.Status != server.StatusOnline {
		t.Fatalf("single failure after recovery marked status = %q, want %q", got.Status, server.StatusOnline)
	}
}

func TestService_CollectOnce_EndpointChangeResetsSnapshotsAndCancelDoesNotMarkOffline(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, monRepo := openMonitorTestDB(t)

	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, clock.Location())
	clk := newFakeClock(t0)

	srv := server.Server{
		ID:                 "srv-ep-1",
		Name:               "movable-node",
		Host:               "192.0.2.21",
		Port:               22,
		Username:           "ops",
		AuthType:           remote.AuthTypePassword,
		SSHSecret:          "ep-secret",
		HostKeyFingerprint: "SHA256:host-a",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 30,
		Status:             server.StatusOnline,
		CreatedAt:          clock.FormatRFC3339(t0.Add(-time.Hour)),
		UpdatedAt:          clock.FormatRFC3339(t0.Add(-time.Hour)),
	}
	if err := srvRepo.Create(ctx, srv); err != nil {
		t.Fatalf("seed server failed: %v", err)
	}

	var (
		mu           sync.Mutex
		lastCmd      string
		execBehavior func(execCtx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
	)
	exec := &mockExecutor{
		execFn: func(execCtx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			mu.Lock()
			lastCmd = cmd
			fn := execBehavior
			mu.Unlock()
			return fn(execCtx, target, cmd)
		},
	}

	var logBuf syncBuffer
	svc := monitor.NewService(monRepo, srvRepo, exec, monitor.Options{
		OfflineFailureThreshold: 3,
		Now:                     clk.Now,
		Logger:                  slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	// 1) Initial sample on old endpoint (192.0.2.21:22): sets prevCPU & prevNet.
	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		stdout := buildProbeStdout(
			"cpu  100 0 0 900 0 0 0 0 0 0",
			"cpu  200 0 0 1800 0 0 0 0 0 0", // CPU2: total=2000, idle=1800
			0.1, 0.1, 0.1,
			4096, 2048,
			1_000_000, 2_000_000, // high baseline net counters on old host
			5000,
		)
		return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
	}
	if err := svc.CollectOnce(ctx, srv); err != nil {
		t.Fatalf("initial CollectOnce on old host failed: %v", err)
	}

	// 2) Two failures on old host (consecutiveFailures == 2, one away from offline).
	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.ConnectError{Message: "host unreachable"}
	}
	clk.Advance(30 * time.Second)
	_ = svc.CollectOnce(ctx, srv)
	clk.Advance(30 * time.Second)
	_ = svc.CollectOnce(ctx, srv)

	// 3) Parent ctx canceled during CollectOnce must NOT count as the 3rd failure and must NOT mark offline!
	cancelParentCtx, cancelParent := context.WithCancel(ctx)
	execBehavior = func(execCtx context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		cancelParent()
		<-execCtx.Done()
		return remote.CommandResult{}, execCtx.Err()
	}
	clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(cancelParentCtx, srv); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled CollectOnce err = %v, want context.Canceled", err)
	}
	gotAfterCancel, err := srvRepo.GetByID(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetByID after cancel failed: %v", err)
	}
	if gotAfterCancel.Status != server.StatusOnline || gotAfterCancel.LastError != "" {
		t.Fatalf("parent ctx cancel wrongly modified server status: status=%q last_error=%q", gotAfterCancel.Status, gotAfterCancel.LastError)
	}

	// 4) Change server endpoint (host & port) in DB and collect on the new endpoint.
	// Snapshots (prevCPU/prevNet) and consecutiveFailures must reset!
	srvNew := gotAfterCancel
	srvNew.Host = "192.0.2.22"
	srvNew.Port = 2222
	srvNew.HostKeyFingerprint = ""
	srvNew.UpdatedAt = clock.FormatRFC3339(clk.Advance(10 * time.Second))
	if err := srvRepo.Update(ctx, srvNew); err != nil {
		t.Fatalf("update server endpoint failed: %v", err)
	}

	// Verify OnHostKeyLearned uses an independent DB context (not an exhausted sampleCtx)
	// and succeeds for the new endpoint while treating it as an initial sample (with sleep/STAT_2).
	execBehavior = func(_ context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
		// Pass an already-expired cbCtx to verify OnHostKeyLearned does NOT rely on exhausted sampleCtx.
		expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer expiredCancel()
		if err := target.OnHostKeyLearned(expiredCtx, "SHA256:host-b"); err != nil {
			return remote.CommandResult{}, err
		}
		// New host has higher net counters than old host (5_000_000 vs 1_000_000);
		// because prevNet must be reset on endpoint change, net rate MUST be 0 (not delta across hosts!).
		// CPU1->CPU2: deltaTotal=200, deltaIdle=100 -> 50.00% (if delta against old host 2000->1200 it would be 0%).
		stdout := buildProbeStdout(
			"cpu  500 0 0 500 0 0 0 0 0 0",
			"cpu  600 0 0 600 0 0 0 0 0 0",
			0.2, 0.2, 0.2,
			4096, 2048,
			5_000_000, 6_000_000,
			100,
		)
		return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
	}
	clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(ctx, srvNew); err != nil {
		t.Fatalf("CollectOnce on new endpoint failed: %v", err)
	}

	mu.Lock()
	cmdAfterEndpointChange := lastCmd
	mu.Unlock()
	if !strings.Contains(cmdAfterEndpointChange, "===SP_STAT_2===") || !strings.Contains(cmdAfterEndpointChange, "sleep") {
		t.Fatalf("expected initial double-sample command after endpoint change, got:\n%s", cmdAfterEndpointChange)
	}

	latest, err := svc.GetLatest(ctx, srv.ID)
	if err != nil {
		t.Fatalf("GetLatest after endpoint change failed: %v", err)
	}
	if latest.CPUPercent != 50.0 {
		t.Errorf("CPUPercent after endpoint change = %.2f, want 50.00 (initial STAT_1->STAT_2, not cross-host delta)", latest.CPUPercent)
	}
	if latest.NetRxBytesPerSec != 0 || latest.NetTxBytesPerSec != 0 {
		t.Errorf("net rates after endpoint change = (%.2f, %.2f), want (0, 0) (must not diff across hosts)", latest.NetRxBytesPerSec, latest.NetTxBytesPerSec)
	}

	// Verify failure count was also reset on endpoint change: 2 failures on new endpoint keep it online.
	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.ConnectError{Message: "transient failure"}
	}
	clk.Advance(30 * time.Second)
	_ = svc.CollectOnce(ctx, srvNew)
	clk.Advance(30 * time.Second)
	_ = svc.CollectOnce(ctx, srvNew)
	gotNew, _ := srvRepo.GetByID(ctx, srv.ID)
	if gotNew.Status != server.StatusOnline {
		t.Fatalf("status after 2 failures on new endpoint = %q, want %q (failure count must reset on endpoint change)", gotNew.Status, server.StatusOnline)
	}

	// 5) Concurrent endpoint change while CollectOnce is in-flight:
	// must NOT insert stale sample from old host and must NOT overwrite new host state.
	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		// Simulate concurrent PATCH changing host while Exec is in flight.
		switched := gotNew
		switched.Host = "192.0.2.23"
		switched.Port = 2223
		switched.Status = server.StatusUnknown
		switched.HostKeyFingerprint = ""
		switched.UpdatedAt = clock.FormatRFC3339(clk.Now())
		if err := srvRepo.Update(ctx, switched); err != nil {
			return remote.CommandResult{}, err
		}
		stdout := buildProbeStdout(
			"cpu  900 0 0 900 0 0 0 0 0 0",
			"",
			9.99, 9.99, 9.99,
			4096, 1024,
			9_000_000, 9_000_000,
			999,
		)
		return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
	}
	clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(ctx, srvNew); !errors.Is(err, server.ErrEndpointChanged) {
		t.Fatalf("in-flight endpoint change err = %v, want server.ErrEndpointChanged", err)
	}
	gotSwitched, _ := srvRepo.GetByID(ctx, srv.ID)
	if gotSwitched.Status != server.StatusUnknown {
		t.Fatalf("concurrent endpoint change corrupted new endpoint status: got %q, want %q", gotSwitched.Status, server.StatusUnknown)
	}
	latestAfterSwitch, _ := svc.GetLatest(ctx, srv.ID)
	if latestAfterSwitch.Load1 == 9.99 {
		t.Fatalf("stale sample from old endpoint was inserted after concurrent endpoint change: %+v", latestAfterSwitch)
	}

	// 6) OnHostKeyLearned callback failure (non-cancel) must propagate error and abort command execution.
	execBehavior = func(_ context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
		// Use wrong endpoint so LearnHostKeyFingerprint returns ErrEndpointChanged -> callback MUST fail.
		if err := target.OnHostKeyLearned(ctx, "SHA256:should-fail"); err != nil {
			return remote.CommandResult{}, err
		}
		t.Error("command execution should have been aborted after OnHostKeyLearned failed")
		return remote.CommandResult{}, nil
	}
	if err := svc.CollectOnce(ctx, srvNew); !errors.Is(err, server.ErrEndpointChanged) {
		t.Fatalf("OnHostKeyLearned ErrEndpointChanged err = %v, want server.ErrEndpointChanged", err)
	}
	gotAfterLearnErr, _ := srvRepo.GetByID(ctx, srv.ID)
	if gotAfterLearnErr.Status != server.StatusUnknown || gotAfterLearnErr.HostKeyFingerprint != "" {
		t.Fatalf("failed OnHostKeyLearned polluted new endpoint record: status=%q fp=%q", gotAfterLearnErr.Status, gotAfterLearnErr.HostKeyFingerprint)
	}

	// 7) Concurrent endpoint change on the 3rd consecutive failure must hit MarkOfflineForEndpoint
	// ErrEndpointChanged and NEVER mark the new endpoint offline.
	srvC := gotAfterLearnErr // host=192.0.2.23, port=2223, status=unknown
	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{ExitCode: 2}, nil
	}
	clk.Advance(30 * time.Second)
	_ = svc.CollectOnce(ctx, srvC) // failure #1 (non-zero exit code)
	clk.Advance(30 * time.Second)
	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{Stdout: "corrupt output", ExitCode: 0}, nil
	}
	_ = svc.CollectOnce(ctx, srvC) // failure #2 (parse error)

	execBehavior = func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		// Switch endpoint concurrently before failure #3 tries to MarkOfflineForEndpoint.
		nextEP := srvC
		nextEP.Host = "192.0.2.24"
		nextEP.Port = 2224
		nextEP.Status = server.StatusOnline
		nextEP.LastError = ""
		nextEP.UpdatedAt = clock.FormatRFC3339(clk.Now())
		if err := srvRepo.Update(ctx, nextEP); err != nil {
			return remote.CommandResult{}, err
		}
		return remote.CommandResult{}, &remote.ConnectError{Message: "old host down"}
	}
	clk.Advance(30 * time.Second)
	if err := svc.CollectOnce(ctx, srvC); !errors.Is(err, server.ErrEndpointChanged) {
		t.Fatalf("3rd failure concurrent endpoint change err = %v, want server.ErrEndpointChanged", err)
	}
	gotD, _ := srvRepo.GetByID(ctx, srv.ID)
	if gotD.Status != server.StatusOnline || gotD.LastError != "" {
		t.Fatalf("3rd failure on old endpoint wrongly marked new endpoint offline: status=%q last_error=%q", gotD.Status, gotD.LastError)
	}
}

func TestService_QueryMethods_NotFoundAndEmptyLatest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, monRepo := openMonitorTestDB(t)

	t0 := time.Date(2026, 12, 1, 13, 0, 0, 0, clock.Location())
	clk := newFakeClock(t0)
	svc := monitor.NewService(monRepo, srvRepo, &mockExecutor{}, monitor.Options{
		Now: clk.Now,
	})

	// Non-existent server returns 404 NOT_FOUND for both GetLatest and QueryHistory.
	_, err := svc.GetLatest(ctx, "missing-server")
	assertMonitorAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)

	_, err = svc.QueryHistory(ctx, "missing-server", "", "", "")
	assertMonitorAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)

	// Existing server without samples: GetLatest returns (nil, nil), QueryHistory returns empty non-nil slice.
	seedTestServer(t, ctx, srvRepo, "srv-empty")

	latest, err := svc.GetLatest(ctx, "srv-empty")
	if err != nil {
		t.Fatalf("GetLatest on existing empty server failed: %v", err)
	}
	if latest != nil {
		t.Fatalf("GetLatest on existing empty server = %+v, want nil", latest)
	}

	hist, err := svc.QueryHistory(ctx, "srv-empty", "", "", "")
	if err != nil {
		t.Fatalf("QueryHistory on existing empty server failed: %v", err)
	}
	if hist == nil || len(hist) != 0 {
		t.Fatalf("QueryHistory on existing empty server = %#v, want empty non-nil slice", hist)
	}

	// Invalid query parameters return 400 VALIDATION_ERROR.
	_, err = svc.QueryHistory(ctx, "srv-empty", "not-a-time", "", "")
	assertMonitorAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	_, err = svc.QueryHistory(ctx, "srv-empty", "", "", "500ms")
	assertMonitorAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	// Insert two samples and verify sub-second empty bounds, raw query, and downsampled query.
	for _, s := range []monitor.MetricSample{
		{
			ServerID:      "srv-empty",
			CollectedAt:   "2026-12-01T12:30:10+08:00",
			CPUPercent:    10.0,
			MemUsedBytes:  1000,
			MemTotalBytes: 4000,
			UptimeSec:     100,
		},
		{
			ServerID:      "srv-empty",
			CollectedAt:   "2026-12-01T12:30:40+08:00",
			CPUPercent:    30.0,
			MemUsedBytes:  3000,
			MemTotalBytes: 4000,
			UptimeSec:     130,
		},
	} {
		if _, err := monRepo.InsertSample(ctx, s); err != nil {
			t.Fatalf("InsertSample failed: %v", err)
		}
	}

	// Sub-second window containing no whole second -> empty non-nil slice, no error.
	emptySubSec, err := svc.QueryHistory(ctx, "srv-empty", "2026-12-01T12:30:10.200+08:00", "2026-12-01T12:30:10.900+08:00", "")
	if err != nil {
		t.Fatalf("QueryHistory sub-second empty window failed: %v", err)
	}
	if emptySubSec == nil || len(emptySubSec) != 0 {
		t.Fatalf("QueryHistory sub-second empty window = %#v, want empty non-nil slice", emptySubSec)
	}

	// Raw query with default [now-1h, now] returns both samples.
	rawHist, err := svc.QueryHistory(ctx, "srv-empty", "", "", "")
	if err != nil {
		t.Fatalf("QueryHistory default window failed: %v", err)
	}
	if len(rawHist) != 2 {
		t.Fatalf("QueryHistory default window len = %d, want 2", len(rawHist))
	}

	// Downsampled query with step=60s collapses both samples into one bucket with mean CPU 20.0.
	dsHist, err := svc.QueryHistory(ctx, "srv-empty", "", "", "60s")
	if err != nil {
		t.Fatalf("QueryHistory downsampled failed: %v", err)
	}
	if len(dsHist) != 1 {
		t.Fatalf("QueryHistory downsampled len = %d, want 1", len(dsHist))
	}
	if dsHist[0].CPUPercent != 20.0 || dsHist[0].MemUsedBytes != 2000 || dsHist[0].CollectedAt != "2026-12-01T12:30:00+08:00" {
		t.Errorf("QueryHistory downsampled bucket = %+v, want cpu=20 mem=2000 ts=12:30:00+08:00", dsHist[0])
	}
}

func TestService_Run_ConcurrentIsolationBackoffAndCleanup(t *testing.T) {
	t.Parallel()

	db, srvRepo, monRepo := openMonitorTestDB(t)
	setupCtx := context.Background()

	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, clock.Location())
	clk := newFakeClock(t0)

	seedSrv := func(id, host string, enabled bool) server.Server {
		nowStr := clock.FormatRFC3339(t0.Add(-time.Hour))
		srv := server.Server{
			ID:                 id,
			Name:               "node-" + id,
			Host:               host,
			Port:               22,
			Username:           "ops",
			AuthType:           remote.AuthTypePassword,
			SSHSecret:          "secret-" + id,
			HostKeyFingerprint: "SHA256:fp-" + id,
			ManagedRoot:        "/opt/stackpier",
			MonitorEnabled:     enabled,
			MonitorIntervalSec: 30,
			Status:             server.StatusOnline,
			CreatedAt:          nowStr,
			UpdatedAt:          nowStr,
		}
		if err := srvRepo.Create(setupCtx, srv); err != nil {
			t.Fatalf("seed server %s failed: %v", id, err)
		}
		return srv
	}

	srvA := seedSrv("srv-a-slow", "192.0.2.101", true)
	srvB := seedSrv("srv-b-fast", "192.0.2.102", true)
	srvC := seedSrv("srv-c-disabled", "192.0.2.103", false)

	// Pre-seed 1 expired sample (> 7 days old) and 1 within-retention sample (1h old).
	expiredTS := clock.FormatRFC3339(t0.Add(-8 * 24 * time.Hour))
	recentTS := clock.FormatRFC3339(t0.Add(-1 * time.Hour))
	if _, err := monRepo.InsertSample(setupCtx, monitor.MetricSample{
		ServerID:    srvB.ID,
		CollectedAt: expiredTS,
		CPUPercent:  11.0,
	}); err != nil {
		t.Fatalf("seed expired sample failed: %v", err)
	}
	if _, err := monRepo.InsertSample(setupCtx, monitor.MetricSample{
		ServerID:    srvB.ID,
		CollectedAt: recentTS,
		CPUPercent:  22.0,
	}); err != nil {
		t.Fatalf("seed recent sample failed: %v", err)
	}

	var (
		aCalls          atomic.Int64
		aInFlight       atomic.Int64
		aMaxConcurrent  atomic.Int64
		bCalls          atomic.Int64
		cCalls          atomic.Int64
		aBlockFirstDone = make(chan struct{})
		aFirstStarted   = make(chan struct{})
		aFirstStartOnce sync.Once
	)

	exec := &mockExecutor{
		execFn: func(execCtx context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
			switch target.ServerID {
			case srvA.ID:
				n := aCalls.Add(1)
				cur := aInFlight.Add(1)
				for {
					prevMax := aMaxConcurrent.Load()
					if cur <= prevMax || aMaxConcurrent.CompareAndSwap(prevMax, cur) {
						break
					}
				}
				defer aInFlight.Add(-1)

				if n == 1 {
					aFirstStartOnce.Do(func() { close(aFirstStarted) })
					// Hold first call open until test verifies B runs concurrently, or ctx ends.
					select {
					case <-aBlockFirstDone:
					case <-execCtx.Done():
						return remote.CommandResult{}, execCtx.Err()
					}
				}
				// Wait for SampleTimeout to trigger timeout failure.
				<-execCtx.Done()
				return remote.CommandResult{}, execCtx.Err()

			case srvB.ID:
				cnt := bCalls.Add(1)
				stdout := buildProbeStdout(
					fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0", 100*cnt, 900*cnt),
					fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0", 100*cnt+50, 900*cnt+150),
					0.25, 0.20, 0.15,
					4096, 2048,
					uint64(1000*cnt), uint64(500*cnt),
					3600+cnt*30,
				)
				return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil

			case srvC.ID:
				cCalls.Add(1)
				return remote.CommandResult{}, errors.New("disabled server C must never be collected")
			default:
				return remote.CommandResult{}, fmt.Errorf("unexpected server %q", target.ServerID)
			}
		},
	}

	sampleCountFor := func(serverID string) int {
		var count int
		if err := db.QueryRowContext(setupCtx, `SELECT COUNT(*) FROM metric_samples WHERE server_id = ?`, serverID).Scan(&count); err != nil {
			return -1
		}
		return count
	}

	var logBuf syncBuffer
	svc := monitor.NewService(monRepo, srvRepo, exec, monitor.Options{
		SampleTimeout:           120 * time.Millisecond,
		RetentionDays:           7,
		OfflineFailureThreshold: 3,
		MaxBackoff:              120 * time.Second,
		TickInterval:            10 * time.Millisecond,
		CleanupInterval:         15 * time.Millisecond,
		Now:                     clk.Now,
		Logger:                  slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		svc.Run(runCtx)
	}()

	// 1) Wait until A starts blocking on attempt #1 and B finishes persisting attempt #1.
	select {
	case <-aFirstStarted:
	case <-time.After(2 * time.Second):
		cancelRun()
		<-runDone
		t.Fatal("timed out waiting for server A first collection to start")
	}

	// While A is blocked in flight, B must collect repeatedly across clock advances without waiting for A.
	// Waiting on persisted metric_samples ensures B has already captured collectedAt before advancing clk.
	waitUntil(t, 2*time.Second, "B first sample persisted while A blocked", func() bool {
		latest, err := monRepo.GetLatest(setupCtx, srvB.ID)
		return err == nil && latest != nil && latest.CollectedAt == clock.FormatRFC3339(t0)
	})
	tB2 := clk.Advance(30 * time.Second)
	waitUntil(t, 2*time.Second, "B second sample persisted while A still blocked", func() bool {
		latest, err := monRepo.GetLatest(setupCtx, srvB.ID)
		return err == nil && latest != nil && latest.CollectedAt == clock.FormatRFC3339(tB2)
	})
	if aCalls.Load() != 1 {
		t.Errorf("A calls while still in-flight = %d, want 1 (inFlight guard must prevent overlap)", aCalls.Load())
	}

	// Release A's first block so A hits SampleTimeout for failure #1.
	close(aBlockFirstDone)
	waitUntil(t, 2*time.Second, "A first timeout recorded", func() bool {
		return strings.Count(logBuf.String(), "server metric collection failed") >= 1
	})

	// 2) Drive A through failure #2 (normal 30s interval) and failure #3 (offline + 60s backoff).
	clk.Advance(30 * time.Second)
	waitUntil(t, 2*time.Second, "A second timeout recorded", func() bool {
		return strings.Count(logBuf.String(), "server metric collection failed") >= 2
	})
	gotA2, err := srvRepo.GetByID(setupCtx, srvA.ID)
	if err != nil {
		t.Fatalf("GetByID(A) after 2 failures failed: %v", err)
	}
	if gotA2.Status != server.StatusOnline {
		t.Fatalf("A status after 2 failures = %q, want %q", gotA2.Status, server.StatusOnline)
	}

	clk.Advance(30 * time.Second)
	waitUntil(t, 2*time.Second, "A third timeout marks server offline", func() bool {
		if strings.Count(logBuf.String(), "server metric collection failed") < 3 {
			return false
		}
		cur, err := srvRepo.GetByID(setupCtx, srvA.ID)
		return err == nil && cur.Status == server.StatusOffline
	})

	// 3) Verify exponential backoff for A:
	// After 3rd failure (interval=30s, threshold=3), next backoff delay is 30s * 2^1 = 60s.
	// Advancing 45s (> 30s normal interval, < 60s backoff) must trigger B, but MUST NOT trigger A!
	tBackoffCheck1 := clk.Advance(45 * time.Second)
	waitUntil(t, 2*time.Second, "B runs at normal 30s interval while A is in 60s backoff", func() bool {
		latest, err := monRepo.GetLatest(setupCtx, srvB.ID)
		return err == nil && latest != nil && latest.CollectedAt == clock.FormatRFC3339(tBackoffCheck1)
	})
	// Give scheduler a few extra ticks to prove A stays quiet during backoff.
	time.Sleep(40 * time.Millisecond)
	if gotCalls := aCalls.Load(); gotCalls != 3 {
		t.Fatalf("A calls during 60s backoff (at +45s) = %d, want 3", gotCalls)
	}

	// Advancing another 20s (total +65s >= 60s) must trigger A's 4th attempt.
	clk.Advance(20 * time.Second)
	waitUntil(t, 2*time.Second, "A fourth attempt runs and records after 60s backoff elapses", func() bool {
		return strings.Count(logBuf.String(), "server metric collection failed") >= 4
	})

	// After 4th failure, backoff is min(30s * 2^2 = 120s, MaxBackoff=120s) = 120s.
	// Advancing 90s must NOT trigger A's 5th attempt.
	tBackoffCheck2 := clk.Advance(90 * time.Second)
	waitUntil(t, 2*time.Second, "B runs while A is in 120s backoff", func() bool {
		latest, err := monRepo.GetLatest(setupCtx, srvB.ID)
		return err == nil && latest != nil && latest.CollectedAt == clock.FormatRFC3339(tBackoffCheck2)
	})
	time.Sleep(40 * time.Millisecond)
	if gotCalls := aCalls.Load(); gotCalls != 4 {
		t.Fatalf("A calls during 120s backoff (at +90s) = %d, want 4", gotCalls)
	}
	if sampleCountFor(srvB.ID) < 4 {
		t.Fatalf("expected B to persist multiple samples during test, got count=%d", sampleCountFor(srvB.ID))
	}

	// 4) Verify automatic 7-day retention cleanup deleted expired sample while retaining recent + collected samples.
	waitUntil(t, 2*time.Second, "expired sample deleted by cleanup loop", func() bool {
		var count int
		err := db.QueryRowContext(setupCtx, `SELECT COUNT(*) FROM metric_samples WHERE server_id = ? AND collected_at = ?`, srvB.ID, expiredTS).Scan(&count)
		return err == nil && count == 0
	})
	var recentCount int
	if err := db.QueryRowContext(setupCtx, `SELECT COUNT(*) FROM metric_samples WHERE server_id = ? AND collected_at = ?`, srvB.ID, recentTS).Scan(&recentCount); err != nil {
		t.Fatalf("query recent sample count failed: %v", err)
	}
	if recentCount != 1 {
		t.Fatalf("recent sample count = %d, want 1 (must not be deleted)", recentCount)
	}

	// 5) Verify B persisted collected samples and C was never collected.
	bLatest, err := svc.GetLatest(setupCtx, srvB.ID)
	if err != nil || bLatest == nil {
		t.Fatalf("GetLatest(B) = (%+v, %v), want non-nil sample", bLatest, err)
	}
	if cCalls.Load() != 0 {
		t.Fatalf("disabled server C calls = %d, want 0", cCalls.Load())
	}
	if aMaxConcurrent.Load() > 1 {
		t.Fatalf("server A max concurrent collections = %d, want <= 1", aMaxConcurrent.Load())
	}

	// 6) Cancel ctx and confirm Run waits for all in-flight goroutines and exits cleanly,
	// so immediately closing SQLite afterwards has zero concurrent writes.
	cancelRun()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run(ctx) did not exit promptly after context cancellation")
	}
	if aInFlight.Load() != 0 {
		t.Fatalf("Run returned while A still had %d in-flight goroutines", aInFlight.Load())
	}

	// Verify DB can be queried/closed cleanly right after Run returns (no stray goroutine writes).
	if err := db.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("db.Close() after Run returned failed: %v", err)
	}
}

func TestService_BackoffOverflowProtectionAndDisabledStateEviction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, monRepo := openMonitorTestDB(t)

	t0 := time.Date(2026, 12, 1, 15, 0, 0, 0, clock.Location())
	clk := newFakeClock(t0)

	srv := server.Server{
		ID:                 "srv-evict-1",
		Name:               "evict-node",
		Host:               "192.0.2.201",
		Port:               22,
		Username:           "ops",
		AuthType:           remote.AuthTypePassword,
		SSHSecret:          "secret-evict",
		HostKeyFingerprint: "SHA256:fp-evict",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 30,
		Status:             server.StatusOnline,
		CreatedAt:          clock.FormatRFC3339(t0.Add(-time.Hour)),
		UpdatedAt:          clock.FormatRFC3339(t0.Add(-time.Hour)),
	}
	if err := srvRepo.Create(ctx, srv); err != nil {
		t.Fatalf("seed server failed: %v", err)
	}

	var (
		mu       sync.Mutex
		failMode = true
		cmds     []string
	)
	exec := &mockExecutor{
		execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
			mu.Lock()
			cmds = append(cmds, cmd)
			shouldFail := failMode
			mu.Unlock()
			if shouldFail {
				return remote.CommandResult{}, &remote.ConnectError{Message: "down"}
			}
			stdout := buildProbeStdout(
				"cpu  100 0 0 900 0 0 0 0 0 0",
				"cpu  120 0 0 980 0 0 0 0 0 0",
				0.1, 0.1, 0.1,
				4096, 2048,
				5000, 5000,
				1000,
			)
			return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
		},
	}

	var logBuf syncBuffer
	svc := monitor.NewService(monRepo, srvRepo, exec, monitor.Options{
		OfflineFailureThreshold: 3,
		MaxBackoff:              5 * time.Minute,
		TickInterval:            10 * time.Millisecond,
		CleanupInterval:         time.Hour,
		Now:                     clk.Now,
		Logger:                  slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	// Trigger 70 consecutive failures to ensure shift/multiplication never overflows int64/Duration.
	for i := 0; i < 70; i++ {
		if err := svc.CollectOnce(ctx, srv); err == nil {
			t.Fatalf("failure #%d unexpectedly succeeded", i+1)
		}
	}

	// Start Run(ctx): if nextRunAt overflowed to a negative duration/past time, Run would immediately dispatch.
	// With valid MaxBackoff (5m), advancing 4m must NOT dispatch, and advancing past 5m MUST dispatch.
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		svc.Run(runCtx)
	}()

	mu.Lock()
	failMode = false
	beforeCount := len(cmds)
	mu.Unlock()

	clk.Advance(4 * time.Minute)
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	after4m := len(cmds)
	mu.Unlock()
	if after4m != beforeCount {
		cancel()
		<-runDone
		t.Fatalf("server dispatched before MaxBackoff (5m) elapsed: got %d extra calls (possible overflow)", after4m-beforeCount)
	}

	// Advance past 5m -> recovers cleanly and persists sample.
	tRecover := clk.Advance(2 * time.Minute)
	waitUntil(t, 2*time.Second, "server recovers after MaxBackoff", func() bool {
		latest, err := monRepo.GetLatest(ctx, srv.ID)
		return err == nil && latest != nil && latest.CollectedAt == clock.FormatRFC3339(tRecover)
	})

	// Disable monitoring -> wait a couple ticks for state eviction -> re-enable monitoring.
	disabledSrv, _ := srvRepo.GetByID(ctx, srv.ID)
	disabledSrv.MonitorEnabled = false
	disabledSrv.UpdatedAt = clock.FormatRFC3339(clk.Advance(5 * time.Second))
	if err := srvRepo.Update(ctx, disabledSrv); err != nil {
		cancel()
		<-runDone
		t.Fatalf("disable server failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	mu.Lock()
	countBeforeReenable := len(cmds)
	mu.Unlock()

	enabledSrv := disabledSrv
	enabledSrv.MonitorEnabled = true
	enabledSrv.UpdatedAt = clock.FormatRFC3339(clk.Advance(5 * time.Second))
	if err := srvRepo.Update(ctx, enabledSrv); err != nil {
		cancel()
		<-runDone
		t.Fatalf("re-enable server failed: %v", err)
	}

	waitUntil(t, 2*time.Second, "re-enabled server runs immediately on next tick", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(cmds) > countBeforeReenable
	})

	cancel()
	<-runDone

	mu.Lock()
	reEnableCmd := cmds[len(cmds)-1]
	mu.Unlock()
	if !strings.Contains(reEnableCmd, "===SP_STAT_2===") {
		t.Fatalf("re-enabled server reused stale snapshot instead of fresh initial sample:\n%s", reEnableCmd)
	}
	if strings.Contains(logBuf.String(), srv.SSHSecret) {
		t.Fatalf("logs leaked ssh_secret: %s", logBuf.String())
	}
}

func TestService_PurgeExpiredBoundaryAndLongIntervalBackoffCap(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, monRepo := openMonitorTestDB(t)

	now := time.Date(2026, 12, 8, 10, 0, 0, 0, clock.Location())
	clk := newFakeClock(now)

	// Server with interval (600s = 10m) larger than MaxBackoff (5m):
	// backoff must cap at max(interval, MaxBackoff) = 10m, never shorter than interval.
	srvLong := server.Server{
		ID:                 "srv-long-interval",
		Name:               "long-interval-node",
		Host:               "192.0.2.210",
		Port:               22,
		Username:           "ops",
		AuthType:           remote.AuthTypePassword,
		SSHSecret:          "secret-long",
		HostKeyFingerprint: "SHA256:fp-long",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 600,
		Status:             server.StatusOnline,
		CreatedAt:          clock.FormatRFC3339(now.Add(-time.Hour)),
		UpdatedAt:          clock.FormatRFC3339(now.Add(-time.Hour)),
	}
	if err := srvRepo.Create(ctx, srvLong); err != nil {
		t.Fatalf("seed srvLong failed: %v", err)
	}

	// Exact 7-day retention boundary: cutoff = 2026-12-01T10:00:00+08:00.
	// 09:59:59 is strictly older -> deleted; 10:00:00 is equal -> retained; 10:00:01 -> retained.
	for _, ts := range []string{
		"2026-12-01T09:59:59+08:00",
		"2026-12-01T10:00:00+08:00",
		"2026-12-01T10:00:01+08:00",
	} {
		if _, err := monRepo.InsertSample(ctx, monitor.MetricSample{
			ServerID:    srvLong.ID,
			CollectedAt: ts,
			CPUPercent:  15.0,
		}); err != nil {
			t.Fatalf("InsertSample(%s) failed: %v", ts, err)
		}
	}

	var calls atomic.Int64
	exec := &mockExecutor{
		execFn: func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
			calls.Add(1)
			return remote.CommandResult{}, &remote.ConnectError{Message: "offline"}
		},
	}

	var logBuf syncBuffer
	svc := monitor.NewService(monRepo, srvRepo, exec, monitor.Options{
		RetentionDays:           7,
		OfflineFailureThreshold: 3,
		MaxBackoff:              5 * time.Minute,
		TickInterval:            10 * time.Millisecond,
		CleanupInterval:         time.Hour,
		Now:                     clk.Now,
		Logger:                  slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	deleted, err := svc.PurgeExpired(ctx)
	if err != nil {
		t.Fatalf("PurgeExpired failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("PurgeExpired deleted = %d, want 1", deleted)
	}
	remaining, err := svc.QueryHistory(ctx, srvLong.ID, "2026-12-01T00:00:00+08:00", "2026-12-08T23:59:59+08:00", "")
	if err != nil {
		t.Fatalf("QueryHistory after purge failed: %v", err)
	}
	if len(remaining) != 2 || remaining[0].CollectedAt != "2026-12-01T10:00:00+08:00" || remaining[1].CollectedAt != "2026-12-01T10:00:01+08:00" {
		t.Fatalf("remaining samples after purge = %+v, want [10:00:00, 10:00:01]", remaining)
	}

	// Trigger 3 consecutive failures on srvLong -> offline with backoff = max(10m, 5m) = 10m.
	for i := 0; i < 3; i++ {
		_ = svc.CollectOnce(ctx, srvLong)
	}
	beforeRunCalls := calls.Load()

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		svc.Run(runCtx)
	}()

	// Advancing 8m (> 5m MaxBackoff, < 10m interval) must NOT dispatch.
	clk.Advance(8 * time.Minute)
	time.Sleep(40 * time.Millisecond)
	if calls.Load() != beforeRunCalls {
		cancel()
		<-runDone
		t.Fatalf("long-interval server dispatched at +8m (shorter than 10m interval): calls=%d want=%d", calls.Load(), beforeRunCalls)
	}

	// Advancing another 3m (total +11m >= 10m) must dispatch.
	clk.Advance(3 * time.Minute)
	waitUntil(t, 2*time.Second, "long-interval server dispatches after 10m cap", func() bool {
		return calls.Load() > beforeRunCalls
	})

	cancel()
	<-runDone
}
