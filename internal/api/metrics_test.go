package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/monitor"
	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

func buildRealisticMetricStdout(
	stat1 string,
	stat2 string,
	load1, load5, load15 float64,
	memTotalKiB, memAvailKiB int64,
	rootUsed, rootTotal, dataUsed, dataTotal int64,
	eth0Rx, eth0Tx, ens3Rx, ens3Tx uint64,
	uptimeSec float64,
) string {
	var b strings.Builder
	b.WriteString("===SP_STAT_1===\n")
	b.WriteString(stat1 + "\n")
	if stat2 != "" {
		b.WriteString("===SP_STAT_2===\n")
		b.WriteString(stat2 + "\n")
	}
	b.WriteString("===SP_LOADAVG===\n")
	fmt.Fprintf(&b, "%.2f %.2f %.2f 1/128 999\n", load1, load5, load15)
	b.WriteString("===SP_MEMINFO===\n")
	fmt.Fprintf(&b, "MemTotal:       %d kB\n", memTotalKiB)
	fmt.Fprintf(&b, "MemFree:        %d kB\n", memAvailKiB/2)
	fmt.Fprintf(&b, "MemAvailable:   %d kB\n", memAvailKiB)
	b.WriteString("===SP_DF===\n")
	b.WriteString("Filesystem     Type      1B-blocks        Used   Available Capacity Mounted on\n")
	b.WriteString("udev           devtmpfs 4294967296           0  4294967296       0% /dev\n")
	b.WriteString("tmpfs          tmpfs     858993459     1048576   857944883       1% /run\n")
	fmt.Fprintf(&b, "/dev/vda1      ext4    %d %d %d      40%% /\n", rootTotal, rootUsed, rootTotal-rootUsed)
	fmt.Fprintf(&b, "/dev/vdb1      xfs     %d %d %d      25%% /data\n", dataTotal, dataUsed, dataTotal-dataUsed)
	b.WriteString("overlay        overlay 100000000000 40000000000 60000000000      40% /var/lib/docker/overlay2/abc/merged\n")
	b.WriteString("/dev/loop0     squashfs  104857600   104857600           0     100% /snap/core/1\n")
	b.WriteString("proc           proc              0           0           0       0% /proc\n")
	b.WriteString("sysfs          sysfs             0           0           0       0% /sys\n")
	b.WriteString("cgroup2        cgroup2           0           0           0       0% /sys/fs/cgroup\n")
	b.WriteString("ramfs          ramfs      67108864     1048576    66060288       2% /mnt/ram\n")
	b.WriteString("===SP_NET_DEV===\n")
	b.WriteString("Inter-|   Receive                                                |  Transmit\n")
	b.WriteString(" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n")
	b.WriteString("    lo: 9999999   1000    0    0    0     0          0         0  9999999   1000    0    0    0     0       0          0\n")
	fmt.Fprintf(&b, "  eth0: %d    500    0    0    0     0          0         0  %d    400    0    0    0     0       0          0\n", eth0Rx, eth0Tx)
	fmt.Fprintf(&b, "  ens3: %d    300    0    0    0     0          0         0  %d    200    0    0    0     0       0          0\n", ens3Rx, ens3Tx)
	b.WriteString("===SP_UPTIME===\n")
	fmt.Fprintf(&b, "%.2f 12000.00\n", uptimeSec)
	return b.String()
}

func assertFloatNear(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.01 {
		t.Fatalf("%s = %.4f, want %.4f", label, got, want)
	}
}

func TestMetricsRoutes_AuthNotFoundEmptyLatestAndHistoryQuery(t *testing.T) {
	t.Parallel()

	const (
		masterKey     = "metrics-api-master-key-0123456789abcdef"
		wrongToken    = "wrong-metrics-token-never-log-9a8b7c"
		sshSecret     = "metrics-ssh-secret-never-log-55aa11"
		sshPassphrase = "metrics-ssh-passphrase-never-log-22bb"
	)

	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "metrics-api.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	var logBuf apiSyncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	var (
		clockMu sync.Mutex
		nowTime = time.Date(2026, 12, 1, 10, 0, 10, 0, clock.Location())
	)
	setNow := func(ts time.Time) {
		clockMu.Lock()
		nowTime = ts
		clockMu.Unlock()
	}
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}

	execMock := &apiMockExecutor{}
	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(serverRepo, execMock, 30, 10, logger)
	monitorRepo := monitor.NewRepository(db)
	monitorSvc := monitor.NewService(monitorRepo, serverRepo, execMock, monitor.Options{
		SampleTimeout: 5 * time.Second,
		RetentionDays: 7,
		Now:           getNow,
		Logger:        logger,
	})

	router := api.NewRouter(masterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterMetricsRoutes(mux, monitorSvc)
	})

	// 1. Missing and wrong Bearer tokens must return 401 UNAUTHORIZED on both metrics routes.
	for _, path := range []string{
		"/api/v1/servers/any-id/metrics/latest",
		"/api/v1/servers/any-id/metrics",
	} {
		rec := doJSONRequest(t, router, http.MethodGet, path, "", "")
		decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)

		rec = doJSONRequest(t, router, http.MethodGet, path, wrongToken, "")
		decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)
		if strings.Contains(rec.Body.String(), wrongToken) || strings.Contains(rec.Body.String(), masterKey) {
			t.Fatalf("401 response for %s leaked token: %s", path, rec.Body.String())
		}
	}

	// 2. Non-existent server ID must return 404 NOT_FOUND on both metrics routes.
	for _, path := range []string{
		"/api/v1/servers/nonexistent-server/metrics/latest",
		"/api/v1/servers/nonexistent-server/metrics",
	} {
		rec := doJSONRequest(t, router, http.MethodGet, path, masterKey, "")
		details := decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)
		if details["resource"] != "server" || details["id"] != "nonexistent-server" {
			t.Fatalf("404 details for %s = %#v, want resource=server id=nonexistent-server", path, details)
		}
	}

	// 3. Create a server via HTTP; empty latest must return 200 {"data":null}, empty history 200 {"data":[],"meta":{"total":0}}.
	createBody := fmt.Sprintf(
		`{"name":"metrics-node","host":"192.0.2.50","port":22,"username":"root","auth_type":"private_key","ssh_secret":%q,"ssh_passphrase":%q}`,
		sshSecret,
		sshPassphrase,
	)
	rec := doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /servers status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	srvID := createResp.Data.ID

	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics/latest", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics/latest (empty) status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	if strings.TrimSpace(rec.Body.String()) != `{"data":null}` {
		t.Fatalf("GET /metrics/latest (empty) body = %s, want {\"data\":null}", strings.TrimSpace(rec.Body.String()))
	}

	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics (empty) status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	if strings.TrimSpace(rec.Body.String()) != `{"data":[],"meta":{"total":0}}` {
		t.Fatalf("GET /metrics (empty) body = %s, want empty list envelope", strings.TrimSpace(rec.Body.String()))
	}

	// 4. Write 4 Asia/Shanghai samples via monitor.Service.CollectOnce across two 60s buckets.
	t1 := time.Date(2026, 12, 1, 10, 0, 10, 0, clock.Location())
	t2 := time.Date(2026, 12, 1, 10, 0, 40, 0, clock.Location())
	t3 := time.Date(2026, 12, 1, 10, 1, 10, 0, clock.Location())
	t4 := time.Date(2026, 12, 1, 10, 1, 40, 0, clock.Location())

	sampleOutputs := []struct {
		at     time.Time
		stdout string
	}{
		{
			at: t1,
			stdout: buildRealisticMetricStdout(
				"cpu  1000 0 200 8800 0 0 0 0 0 0",
				"cpu  1020 0 210 8870 0 0 0 0 0 0",
				1.20, 0.90, 0.70,
				8388608, 6291456,
				40000000000, 100000000000, 50000000000, 200000000000,
				100000, 50000, 20000, 10000,
				3600.50,
			),
		},
		{
			at: t2,
			stdout: buildRealisticMetricStdout(
				"cpu  1060 0 220 8920 0 0 0 0 0 0",
				"",
				1.60, 1.10, 0.90,
				8388608, 4194304,
				42000000000, 100000000000, 52000000000, 200000000000,
				124000, 62000, 26000, 13000,
				3630.50,
			),
		},
		{
			at: t3,
			stdout: buildRealisticMetricStdout(
				"cpu  1075 0 225 9000 0 0 0 0 0 0",
				"",
				0.80, 0.90, 0.85,
				8388608, 6291456,
				44000000000, 100000000000, 54000000000, 200000000000,
				160000, 80000, 50000, 25000,
				3660.50,
			),
		},
		{
			at: t4,
			stdout: buildRealisticMetricStdout(
				"cpu  1115 0 245 9040 0 0 0 0 0 0",
				"",
				2.00, 1.50, 1.15,
				8388608, 4194304,
				46000000000, 100000000000, 56000000000, 200000000000,
				220000, 110000, 80000, 40000,
				3690.50,
			),
		},
	}

	for i, step := range sampleOutputs {
		setNow(step.at)
		out := step.stdout
		execMock.setExec(func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
			return remote.CommandResult{Stdout: out, ExitCode: 0}, nil
		})
		curSrv, err := serverRepo.GetByID(ctx, srvID)
		if err != nil {
			t.Fatalf("serverRepo.GetByID before sample %d: %v", i+1, err)
		}
		if err := monitorSvc.CollectOnce(ctx, curSrv); err != nil {
			t.Fatalf("CollectOnce sample %d failed: %v", i+1, err)
		}
	}
	setNow(time.Date(2026, 12, 1, 10, 2, 0, 0, clock.Location()))

	// 5. GET /metrics/latest returns the latest (4th) sample with complete fields and filtered disks.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics/latest", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics/latest status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var latestResp struct {
		Data *monitor.MetricSample `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("unmarshal latest response: %v (body=%s)", err, rec.Body.String())
	}
	if latestResp.Data == nil {
		t.Fatalf("expected non-nil latest sample, got null")
	}
	gotLatest := latestResp.Data
	if gotLatest.ServerID != srvID {
		t.Fatalf("latest.server_id = %q, want %q", gotLatest.ServerID, srvID)
	}
	if gotLatest.CollectedAt != "2026-12-01T10:01:40+08:00" {
		t.Fatalf("latest.collected_at = %q, want 2026-12-01T10:01:40+08:00", gotLatest.CollectedAt)
	}
	assertFloatNear(t, "latest.cpu_percent", gotLatest.CPUPercent, 60.0)
	assertFloatNear(t, "latest.load_1", gotLatest.Load1, 2.0)
	assertFloatNear(t, "latest.load_5", gotLatest.Load5, 1.5)
	assertFloatNear(t, "latest.load_15", gotLatest.Load15, 1.15)
	if gotLatest.MemUsedBytes != 4294967296 || gotLatest.MemTotalBytes != 8589934592 {
		t.Fatalf("latest mem = (%d/%d), want (4294967296/8589934592)", gotLatest.MemUsedBytes, gotLatest.MemTotalBytes)
	}
	if gotLatest.DiskUsedBytes != 46000000000 || gotLatest.DiskTotalBytes != 100000000000 {
		t.Fatalf("latest root disk = (%d/%d), want (46000000000/100000000000)", gotLatest.DiskUsedBytes, gotLatest.DiskTotalBytes)
	}
	assertFloatNear(t, "latest.net_rx_bytes_per_sec", gotLatest.NetRxBytesPerSec, 3000.0)
	assertFloatNear(t, "latest.net_tx_bytes_per_sec", gotLatest.NetTxBytesPerSec, 1500.0)
	if gotLatest.UptimeSec != 3690 {
		t.Fatalf("latest.uptime_sec = %d, want 3690", gotLatest.UptimeSec)
	}
	if len(gotLatest.Disks) != 2 {
		t.Fatalf("latest.disks len = %d (%+v), want 2 real mounts only", len(gotLatest.Disks), gotLatest.Disks)
	}
	if gotLatest.Disks[0].MountPoint != "/" || gotLatest.Disks[0].FSType != "ext4" ||
		gotLatest.Disks[1].MountPoint != "/data" || gotLatest.Disks[1].FSType != "xfs" {
		t.Fatalf("latest.disks = %+v, want / (ext4) and /data (xfs)", gotLatest.Disks)
	}

	// 6. GET /metrics?from=&to= returns ascending range list with meta.total.
	q := url.Values{}
	q.Set("from", "2026-12-01T10:00:10+08:00")
	q.Set("to", "2026-12-01T10:01:40+08:00")
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics?"+q.Encode(), masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics range status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var histResp struct {
		Data []monitor.MetricSample `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal history response: %v (body=%s)", err, rec.Body.String())
	}
	if histResp.Meta.Total != 4 || len(histResp.Data) != 4 {
		t.Fatalf("history range got total=%d len=%d, want 4", histResp.Meta.Total, len(histResp.Data))
	}
	wantTimestamps := []string{
		"2026-12-01T10:00:10+08:00",
		"2026-12-01T10:00:40+08:00",
		"2026-12-01T10:01:10+08:00",
		"2026-12-01T10:01:40+08:00",
	}
	for i, wantTS := range wantTimestamps {
		if histResp.Data[i].CollectedAt != wantTS {
			t.Fatalf("history[%d].collected_at = %q, want %q", i, histResp.Data[i].CollectedAt, wantTS)
		}
	}

	// Narrow sub-range [t2, t3] returns only middle 2 samples.
	qNarrow := url.Values{}
	qNarrow.Set("from", "2026-12-01T10:00:40+08:00")
	qNarrow.Set("to", "2026-12-01T10:01:10+08:00")
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics?"+qNarrow.Encode(), masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics narrow status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal narrow history response: %v", err)
	}
	if histResp.Meta.Total != 2 || len(histResp.Data) != 2 {
		t.Fatalf("narrow history got total=%d len=%d, want 2", histResp.Meta.Total, len(histResp.Data))
	}
	if histResp.Data[0].CollectedAt != "2026-12-01T10:00:40+08:00" || histResp.Data[1].CollectedAt != "2026-12-01T10:01:10+08:00" {
		t.Fatalf("narrow history timestamps = [%q, %q], want t2..t3", histResp.Data[0].CollectedAt, histResp.Data[1].CollectedAt)
	}

	// 7. GET /metrics with step=60s returns 2 properly downsampled buckets.
	qDown := url.Values{}
	qDown.Set("from", "2026-12-01T10:00:10+08:00")
	qDown.Set("to", "2026-12-01T10:01:40+08:00")
	qDown.Set("step", "60s")
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics?"+qDown.Encode(), masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics step=60s status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal downsampled response: %v", err)
	}
	if histResp.Meta.Total != 2 || len(histResp.Data) != 2 {
		t.Fatalf("downsampled got total=%d len=%d, want 2", histResp.Meta.Total, len(histResp.Data))
	}
	b0, b1 := histResp.Data[0], histResp.Data[1]
	if b0.CollectedAt != "2026-12-01T10:00:00+08:00" || b1.CollectedAt != "2026-12-01T10:01:00+08:00" {
		t.Fatalf("bucket timestamps = [%q, %q], want 10:00:00+08:00 and 10:01:00+08:00", b0.CollectedAt, b1.CollectedAt)
	}
	assertFloatNear(t, "b0.cpu_percent", b0.CPUPercent, 40.0)
	assertFloatNear(t, "b0.load_1", b0.Load1, 1.40)
	assertFloatNear(t, "b0.net_rx_bytes_per_sec", b0.NetRxBytesPerSec, 500.0)
	assertFloatNear(t, "b0.net_tx_bytes_per_sec", b0.NetTxBytesPerSec, 250.0)
	if b0.MemUsedBytes != 3221225472 || b0.DiskUsedBytes != 41000000000 || b0.UptimeSec != 3615 {
		t.Fatalf("b0 int averages = {mem:%d disk:%d uptime:%d}, want {3221225472 41000000000 3615}", b0.MemUsedBytes, b0.DiskUsedBytes, b0.UptimeSec)
	}
	if len(b0.Disks) != 2 || b0.Disks[0].UsedBytes != 42000000000 {
		t.Fatalf("b0.disks = %+v, want latest sample in bucket (42000000000)", b0.Disks)
	}
	assertFloatNear(t, "b1.cpu_percent", b1.CPUPercent, 40.0)
	assertFloatNear(t, "b1.net_rx_bytes_per_sec", b1.NetRxBytesPerSec, 2500.0)
	assertFloatNear(t, "b1.net_tx_bytes_per_sec", b1.NetTxBytesPerSec, 1250.0)
	if b1.UptimeSec != 3675 || len(b1.Disks) != 2 || b1.Disks[0].UsedBytes != 46000000000 {
		t.Fatalf("b1 = {uptime:%d disks:%+v}, want uptime=3675 and latest root used=46000000000", b1.UptimeSec, b1.Disks)
	}

	// 8. Invalid from/to/step or from > to must return 400 VALIDATION_ERROR.
	invalidQueries := []struct {
		name      string
		params    url.Values
		wantField string
	}{
		{
			name:      "invalid from",
			params:    url.Values{"from": {"not-a-timestamp"}},
			wantField: "from",
		},
		{
			name:      "invalid to",
			params:    url.Values{"to": {"2026-13-45T99:00:00Z"}},
			wantField: "to",
		},
		{
			name: "from after to",
			params: url.Values{
				"from": {"2026-12-01T10:05:00+08:00"},
				"to":   {"2026-12-01T10:00:00+08:00"},
			},
			wantField: "from",
		},
		{
			name:      "invalid step format",
			params:    url.Values{"step": {"notaduration"}},
			wantField: "step",
		},
		{
			name:      "zero step",
			params:    url.Values{"step": {"0s"}},
			wantField: "step",
		},
		{
			name:      "negative step",
			params:    url.Values{"step": {"-10s"}},
			wantField: "step",
		},
		{
			name:      "sub-second step",
			params:    url.Values{"step": {"500ms"}},
			wantField: "step",
		},
		{
			name:      "to extreme year overflows 4-digit RFC 3339 in +08:00",
			params:    url.Values{"to": {"9999-12-31T23:59:59Z"}},
			wantField: "to",
		},
		{
			name: "from extreme sub-second overflows 4-digit RFC 3339 after ceil",
			params: url.Values{
				"from": {"9999-12-31T23:59:59.5+08:00"},
				"to":   {"9999-12-31T23:59:59.9+08:00"},
			},
			wantField: "from",
		},
		{
			name:      "from year 0000 underflows 4-digit RFC 3339 in +08:00",
			params:    url.Values{"from": {"0000-01-01T00:00:00+09:00"}},
			wantField: "from",
		},
	}
	for _, tc := range invalidQueries {
		rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics?"+tc.params.Encode(), masterKey, "")
		details := decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		if details["field"] != tc.wantField {
			t.Fatalf("%s: error.details.field = %#v, want %q (body=%s)", tc.name, details["field"], tc.wantField, rec.Body.String())
		}
	}

	// 9. SEC-01: no secrets in captured logs.
	logs := logBuf.String()
	for _, secret := range []string{masterKey, wrongToken, sshSecret, sshPassphrase} {
		if strings.Contains(logs, secret) {
			t.Fatalf("logs leaked secret %q:\n%s", secret, logs)
		}
	}
}

func TestMetricsRoutes_RealSSHServerEndToEndLifecycle(t *testing.T) {
	t.Parallel()

	const (
		masterKey     = "e2e-metrics-master-key-fedcba9876543210"
		sshUser       = "root"
		sshPassphrase = "e2e-ssh-passphrase-never-leak-7744"
	)

	// Generate Ed25519 host key and passphrase-protected Ed25519 client key.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host ed25519 key: %v", err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("create host signer: %v", err)
	}
	expectedFP := gossh.FingerprintSHA256(hostSigner.PublicKey())

	clientPubRaw, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client ed25519 key: %v", err)
	}
	clientAuthPub, err := gossh.NewPublicKey(clientPubRaw)
	if err != nil {
		t.Fatalf("create client ssh public key: %v", err)
	}
	encBlock, err := gossh.MarshalPrivateKeyWithPassphrase(clientPriv, "stackpier-e2e", []byte(sshPassphrase))
	if err != nil {
		t.Fatalf("marshal encrypted client private key: %v", err)
	}
	clientPrivPEM := string(pem.EncodeToMemory(encBlock))

	type execReply struct {
		stdout   string
		stderr   string
		exitCode uint32
	}

	var (
		mu          sync.Mutex
		activeConns = make(map[net.Conn]struct{})
		srvClosed   bool
		execHandler func(cmd string) execReply
		acceptCount atomic.Int64
		execCount   atomic.Int64
		wg          sync.WaitGroup
	)
	setExecHandler := func(fn func(cmd string) execReply) {
		mu.Lock()
		execHandler = fn
		mu.Unlock()
	}
	closeActiveConns := func() {
		mu.Lock()
		conns := make([]net.Conn, 0, len(activeConns))
		for c := range activeConns {
			conns = append(conns, c)
		}
		mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("atoi port: %v", err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if srvClosed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			activeConns[conn] = struct{}{}
			mu.Unlock()
			acceptCount.Add(1)

			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(activeConns, c)
					mu.Unlock()
					_ = c.Close()
				}()

				cfg := &gossh.ServerConfig{
					PublicKeyCallback: func(meta gossh.ConnMetadata, pub gossh.PublicKey) (*gossh.Permissions, error) {
						if meta.User() == sshUser && bytes.Equal(pub.Marshal(), clientAuthPub.Marshal()) {
							return &gossh.Permissions{}, nil
						}
						return nil, errors.New("unauthorized public key")
					},
				}
				cfg.AddHostKey(hostSigner)

				sshConn, chans, reqs, err := gossh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer func() { _ = sshConn.Close() }()
				go gossh.DiscardRequests(reqs)

				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(gossh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						return
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						defer func() { _ = ch.Close() }()
						for req := range chReqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var payload struct {
								Command string
							}
							if err := gossh.Unmarshal(req.Payload, &payload); err != nil {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								return
							}
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							if payload.Command == "LC_ALL=C id -u" {
								_, _ = io.WriteString(ch, "0\n")
								_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							execCount.Add(1)
							mu.Lock()
							handler := execHandler
							mu.Unlock()
							reply := execReply{}
							if handler != nil {
								reply = handler(payload.Command)
							}
							if reply.stdout != "" {
								_, _ = io.WriteString(ch, reply.stdout)
							}
							if reply.stderr != "" {
								_, _ = io.WriteString(ch.Stderr(), reply.stderr)
							}
							_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{Status: reply.exitCode}))
							return
						}
					}()
				}
			}(conn)
		}
	}()

	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "e2e-metrics-ssh.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	// Register cleanups in reverse teardown order (LIFO):
	// 1st to run: sshClient.Close(), 2nd: SSH server stop & wg.Wait(), 3rd: db.Close().
	t.Cleanup(func() {
		_ = db.Close()
	})
	t.Cleanup(func() {
		mu.Lock()
		srvClosed = true
		mu.Unlock()
		_ = ln.Close()
		closeActiveConns()
		wg.Wait()
	})

	var logBuf apiSyncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	var (
		clockMu sync.Mutex
		nowTime = time.Date(2026, 12, 1, 14, 0, 0, 0, clock.Location())
	)
	setNow := func(ts time.Time) {
		clockMu.Lock()
		nowTime = ts
		clockMu.Unlock()
	}
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}

	sshClient := remotessh.NewClient()
	t.Cleanup(func() {
		_ = sshClient.Close()
	})

	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(serverRepo, sshClient, 30, 5, logger)
	serverSvc.SetConnectionInvalidator(sshClient)

	monitorRepo := monitor.NewRepository(db)
	monitorSvc := monitor.NewService(monitorRepo, serverRepo, sshClient, monitor.Options{
		SampleTimeout:           5 * time.Second,
		RetentionDays:           7,
		OfflineFailureThreshold: 3,
		Now:                     getNow,
		Logger:                  logger,
	})

	router := api.NewRouter(masterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterMetricsRoutes(mux, monitorSvc)
	})

	// 1. Create server via HTTP pointing to the in-process real Go SSH Server.
	createPayload, err := json.Marshal(map[string]any{
		"name":           "real-ssh-mon",
		"host":           host,
		"port":           port,
		"username":       sshUser,
		"auth_type":      remote.AuthTypePrivateKey,
		"ssh_secret":     clientPrivPEM,
		"ssh_passphrase": sshPassphrase,
	})
	if err != nil {
		t.Fatalf("marshal create payload: %v", err)
	}
	rec := doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, string(createPayload))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /servers status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var srvResp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &srvResp); err != nil {
		t.Fatalf("unmarshal created server: %v", err)
	}
	srvID := srvResp.Data.ID
	if srvResp.Data.HostKeyFingerprint != "" || srvResp.Data.Status != server.StatusUnknown {
		t.Fatalf("initial server = {fp:%q status:%q}, want empty fp and unknown status", srvResp.Data.HostKeyFingerprint, srvResp.Data.Status)
	}

	// 2. First metric collection: auto-learns & persists HostKey fingerprint, collects initial sample.
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, clock.Location())
	setNow(t0)
	setExecHandler(func(cmd string) execReply {
		if !strings.Contains(cmd, "===SP_STAT_1===") || !strings.Contains(cmd, "===SP_STAT_2===") {
			return execReply{stderr: "expected initial dual-stat metric script", exitCode: 2}
		}
		return execReply{
			stdout: buildRealisticMetricStdout(
				"cpu  2000 0 500 7500 0 0 0 0 0 0",
				"cpu  2030 0 510 7560 0 0 0 0 0 0",
				0.75, 0.65, 0.55,
				16777216, 12582912,
				30000000000, 100000000000, 80000000000, 200000000000,
				500000, 250000, 100000, 50000,
				86400.25,
			),
			exitCode: 0,
		}
	})

	srvBefore1, err := serverRepo.GetByID(ctx, srvID)
	if err != nil {
		t.Fatalf("GetByID before 1st collect: %v", err)
	}
	if err := monitorSvc.CollectOnce(ctx, srvBefore1); err != nil {
		t.Fatalf("1st CollectOnce failed: %v", err)
	}

	// Verify HostKey auto-learning persisted and status became online.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID, masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /servers/{id} after 1st collect status = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &srvResp); err != nil {
		t.Fatalf("unmarshal server after 1st collect: %v", err)
	}
	if srvResp.Data.HostKeyFingerprint != expectedFP {
		t.Fatalf("learned host_key_fingerprint = %q, want %q", srvResp.Data.HostKeyFingerprint, expectedFP)
	}
	if srvResp.Data.Status != server.StatusOnline || srvResp.Data.LastError != "" {
		t.Fatalf("server after 1st collect = {status:%q last_error:%q}, want online & empty", srvResp.Data.Status, srvResp.Data.LastError)
	}
	if acceptCount.Load() != 1 {
		t.Fatalf("AcceptCount after 1st collect = %d, want 1", acceptCount.Load())
	}

	// 3. Second metric collection (30s later): must reuse the SAME underlying SSH TCP connection (AcceptCount == 1).
	t1 := t0.Add(30 * time.Second)
	setNow(t1)
	setExecHandler(func(cmd string) execReply {
		if !strings.Contains(cmd, "===SP_STAT_1===") || strings.Contains(cmd, "===SP_STAT_2===") {
			return execReply{stderr: "expected subsequent single-stat metric script", exitCode: 2}
		}
		return execReply{
			stdout: buildRealisticMetricStdout(
				"cpu  2080 0 520 7600 0 0 0 0 0 0",
				"",
				1.35, 0.95, 0.70,
				16777216, 10485760,
				32000000000, 100000000000, 82000000000, 200000000000,
				590000, 295000, 130000, 65000,
				86430.75,
			),
			exitCode: 0,
		}
	})

	srvBefore2, err := serverRepo.GetByID(ctx, srvID)
	if err != nil {
		t.Fatalf("GetByID before 2nd collect: %v", err)
	}
	if err := monitorSvc.CollectOnce(ctx, srvBefore2); err != nil {
		t.Fatalf("2nd CollectOnce failed: %v", err)
	}
	if acceptCount.Load() != 1 {
		t.Fatalf("AcceptCount after 2nd collect = %d, want 1 (connection must be reused)", acceptCount.Load())
	}
	if execCount.Load() != 2 {
		t.Fatalf("ExecCount after 2nd collect = %d, want 2", execCount.Load())
	}

	// Query GET /metrics/latest and verify accurate delta metrics + virtual FS filtering.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics/latest", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics/latest status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var latestResp struct {
		Data *monitor.MetricSample `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("unmarshal latest sample: %v", err)
	}
	if latestResp.Data == nil {
		t.Fatal("latest sample is nil, want non-nil")
	}
	// prevCPU = (10100, 7560), curCPU = (10200, 7600) => deltaTotal=100, deltaIdle=40 => 60.0%
	assertFloatNear(t, "e2e latest cpu_percent", latestResp.Data.CPUPercent, 60.0)
	// prevNet = (600000, 300000), curNet = (720000, 360000), dt=30s => rx=4000 B/s, tx=2000 B/s
	assertFloatNear(t, "e2e latest net_rx_bytes_per_sec", latestResp.Data.NetRxBytesPerSec, 4000.0)
	assertFloatNear(t, "e2e latest net_tx_bytes_per_sec", latestResp.Data.NetTxBytesPerSec, 2000.0)
	if latestResp.Data.CollectedAt != "2026-12-01T14:00:30+08:00" {
		t.Fatalf("e2e latest collected_at = %q, want 2026-12-01T14:00:30+08:00", latestResp.Data.CollectedAt)
	}
	if latestResp.Data.MemUsedBytes != 6291456*1024 || latestResp.Data.MemTotalBytes != 16777216*1024 {
		t.Fatalf("e2e latest mem = (%d/%d), want (%d/%d)", latestResp.Data.MemUsedBytes, latestResp.Data.MemTotalBytes, 6291456*1024, 16777216*1024)
	}
	if latestResp.Data.DiskUsedBytes != 32000000000 || latestResp.Data.DiskTotalBytes != 100000000000 {
		t.Fatalf("e2e latest root disk = (%d/%d), want (32000000000/100000000000)", latestResp.Data.DiskUsedBytes, latestResp.Data.DiskTotalBytes)
	}
	if latestResp.Data.UptimeSec != 86430 {
		t.Fatalf("e2e latest uptime_sec = %d, want 86430", latestResp.Data.UptimeSec)
	}
	if len(latestResp.Data.Disks) != 2 {
		t.Fatalf("e2e latest disks len = %d (%+v), want 2 real mounts", len(latestResp.Data.Disks), latestResp.Data.Disks)
	}

	// Query GET /metrics?from=&to= and verify both samples returned in order.
	q := url.Values{}
	q.Set("from", clock.FormatRFC3339(t0))
	q.Set("to", clock.FormatRFC3339(t1))
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics?"+q.Encode(), masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var histResp struct {
		Data []monitor.MetricSample `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	if histResp.Meta.Total != 2 || len(histResp.Data) != 2 {
		t.Fatalf("e2e history got total=%d len=%d, want 2", histResp.Meta.Total, len(histResp.Data))
	}
	if histResp.Data[0].CollectedAt != "2026-12-01T14:00:00+08:00" || histResp.Data[1].CollectedAt != "2026-12-01T14:00:30+08:00" {
		t.Fatalf("e2e history timestamps = [%q, %q]", histResp.Data[0].CollectedAt, histResp.Data[1].CollectedAt)
	}

	// Non-connection PATCH (e.g. name only) must NOT invalidate the active pooled SSH connection.
	rec = doJSONRequest(t, router, http.MethodPatch, "/api/v1/servers/"+srvID, masterKey, `{"name":"real-ssh-mon-renamed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /servers/{id} (name only) status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// 4. Simulate 3 consecutive SSH failures -> status transitions to offline with non-empty last_error.
	setExecHandler(func(_ string) execReply {
		return execReply{
			stderr:   "simulated probe error containing " + sshPassphrase,
			exitCode: 1,
		}
	})

	srvForFail, err := serverRepo.GetByID(ctx, srvID)
	if err != nil {
		t.Fatalf("GetByID before failures: %v", err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		setNow(t1.Add(time.Duration(attempt) * 30 * time.Second))
		if err := monitorSvc.CollectOnce(ctx, srvForFail); err == nil {
			t.Fatalf("failure attempt %d unexpectedly succeeded", attempt)
		}
		rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID, masterKey, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /servers/{id} after failure %d status = %d", attempt, rec.Code)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &srvResp); err != nil {
			t.Fatalf("unmarshal server after failure %d: %v", attempt, err)
		}
		if attempt < 3 && srvResp.Data.Status != server.StatusOnline {
			t.Fatalf("after %d failures status = %q, want still online before threshold 3", attempt, srvResp.Data.Status)
		}
	}
	if srvResp.Data.Status != server.StatusOffline {
		t.Fatalf("after 3 failures status = %q, want offline", srvResp.Data.Status)
	}
	if strings.TrimSpace(srvResp.Data.LastError) == "" {
		t.Fatal("after 3 failures last_error is empty, want non-empty reason")
	}
	offlineLastError := srvResp.Data.LastError

	// 5. Recover SSH server -> next collection restores status to online and clears last_error.
	tRecover := t1.Add(3 * time.Minute)
	setNow(tRecover)
	setExecHandler(func(_ string) execReply {
		return execReply{
			stdout: buildRealisticMetricStdout(
				"cpu  2100 0 530 7670 0 0 0 0 0 0",
				"",
				0.50, 0.60, 0.65,
				16777216, 12582912,
				32500000000, 100000000000, 82500000000, 200000000000,
				620000, 310000, 140000, 70000,
				86580.00,
			),
			exitCode: 0,
		}
	})
	srvForRecover, err := serverRepo.GetByID(ctx, srvID)
	if err != nil {
		t.Fatalf("GetByID before recovery: %v", err)
	}
	if err := monitorSvc.CollectOnce(ctx, srvForRecover); err != nil {
		t.Fatalf("recovery CollectOnce failed: %v", err)
	}
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID, masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /servers/{id} after recovery status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &srvResp); err != nil {
		t.Fatalf("unmarshal server after recovery: %v", err)
	}
	if srvResp.Data.Status != server.StatusOnline || srvResp.Data.LastError != "" {
		t.Fatalf("server after recovery = {status:%q last_error:%q}, want online & empty", srvResp.Data.Status, srvResp.Data.LastError)
	}
	if srvResp.Data.LastSeenAt == nil || *srvResp.Data.LastSeenAt != clock.FormatRFC3339(tRecover) {
		t.Fatalf("server.last_seen_at after recovery = %v, want %q", srvResp.Data.LastSeenAt, clock.FormatRFC3339(tRecover))
	}
	if acceptCount.Load() != 1 {
		t.Fatalf("AcceptCount after non-connection PATCH + failures + recovery = %d, want 1", acceptCount.Load())
	}

	// 6. AT-07 retention cleanup check: expired (>7d) sample is purged while recent samples remain queryable.
	expiredAt := clock.FormatRFC3339(tRecover.Add(-8 * 24 * time.Hour))
	if _, err := monitorRepo.InsertSample(ctx, monitor.MetricSample{
		ServerID:    srvID,
		CollectedAt: expiredAt,
		CPUPercent:  12.34,
		UptimeSec:   100,
	}); err != nil {
		t.Fatalf("insert expired sample: %v", err)
	}
	deleted, err := monitorSvc.PurgeExpired(ctx)
	if err != nil {
		t.Fatalf("PurgeExpired failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("PurgeExpired deleted = %d, want 1", deleted)
	}
	qAll := url.Values{}
	qAll.Set("from", expiredAt)
	qAll.Set("to", clock.FormatRFC3339(tRecover))
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srvID+"/metrics?"+qAll.Encode(), masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics after purge status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal history after purge: %v", err)
	}
	if histResp.Meta.Total != 3 {
		t.Fatalf("remaining samples after purge = %d, want 3 (t0, t1, tRecover)", histResp.Meta.Total)
	}

	// 7. SEC-01: neither runtime logs nor offline last_error may ever contain master_key, ssh_secret, or ssh_passphrase.
	// slog.TextHandler escapes multiline strings via strconv.AppendQuote (turning 0x0A into literal `\n`),
	// so checking only raw clientPrivPEM can yield false negatives; assert against full, quoted/escaped,
	// header/footer markers, and every non-empty Base64 payload line.
	logs := logBuf.String()
	trimmedPEM := strings.TrimSpace(clientPrivPEM)
	quotedPEM := strconv.Quote(clientPrivPEM)
	quotedTrimmedPEM := strconv.Quote(trimmedPEM)
	forbiddenSecrets := []string{
		masterKey,
		sshPassphrase,
		clientPrivPEM,
		trimmedPEM,
		quotedPEM,
		strings.Trim(quotedPEM, `"`),
		quotedTrimmedPEM,
		strings.Trim(quotedTrimmedPEM, `"`),
		"BEGIN OPENSSH PRIVATE KEY",
		"END OPENSSH PRIVATE KEY",
	}
	var pemHeaderSeen, pemFooterSeen bool
	pemPayloadLines := 0
	for _, rawLine := range strings.Split(clientPrivPEM, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		forbiddenSecrets = append(forbiddenSecrets, line)
		switch {
		case strings.Contains(line, "BEGIN OPENSSH PRIVATE KEY"):
			pemHeaderSeen = true
		case strings.Contains(line, "END OPENSSH PRIVATE KEY"):
			pemFooterSeen = true
		default:
			pemPayloadLines++
		}
	}
	if !pemHeaderSeen || !pemFooterSeen || pemPayloadLines == 0 {
		t.Fatalf("unexpected clientPrivPEM structure: header=%v footer=%v payloadLines=%d", pemHeaderSeen, pemFooterSeen, pemPayloadLines)
	}
	for _, secret := range forbiddenSecrets {
		if strings.Contains(logs, secret) {
			t.Fatalf("runtime logs leaked secret fragment %q:\n%s", secret, logs)
		}
		if strings.Contains(offlineLastError, secret) {
			t.Fatalf("offline last_error leaked secret fragment %q: %q", secret, offlineLastError)
		}
	}
}
