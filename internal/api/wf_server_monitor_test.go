package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/monitor"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

func wfGetData[T any](t *testing.T, router http.Handler, token, path string) T {
	t.Helper()
	rec := doJSONRequest(t, router, http.MethodGet, path, token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d", path, rec.Code)
	}
	var envelope struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return envelope.Data
}

// WF-02: use the scheduler (not manual CollectOnce calls) as the only sample writer.
func TestMetricsRoutes_ScheduledRecoveryWhilePeerKeepsSampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const token = "monitor-test-token"
		db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "monitor.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		exec := &apiMockExecutor{}
		repo := server.NewRepository(db)
		servers := server.NewService(repo, exec, 30, 10, nil)
		create := func(name string, interval *int) server.Server {
			t.Helper()
			srv, err := servers.Create(t.Context(), server.CreateInput{
				Name: name, Host: name + ".example", Username: "root", AuthType: remote.AuthTypePassword,
				SSHSecret: "fixture", MonitorIntervalSec: interval,
			})
			if err != nil {
				t.Fatal(err)
			}
			return srv
		}
		a := create("flaky", nil) // default 30s
		peerInterval := 5
		b := create("healthy", &peerInterval)
		aPath, bPath := "/api/v1/servers/"+a.ID, "/api/v1/servers/"+b.ID

		var attempts atomic.Int32
		releaseRetry := make(chan struct{})
		exec.setExec(func(ctx context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
			load := 2.0 // distinct per-host readings, including at the shared +155s timestamp
			if target.ServerID == a.ID {
				load = 1.0
				switch attempts.Add(1) {
				case 2, 3, 4:
					return remote.CommandResult{}, &remote.ConnectError{Message: "disconnected"}
				case 5:
					select {
					case <-releaseRetry:
					case <-ctx.Done():
						return remote.CommandResult{}, ctx.Err()
					}
				}
			}
			out := buildRealisticMetricStdout("cpu 10 0 0 90", "cpu 15 0 0 95",
				load, load, load, 4096, 1024, 20, 100, 10, 50, 100, 50, 20, 10, 3600)
			return remote.CommandResult{Stdout: out}, nil
		})
		metrics := monitor.NewService(monitor.NewRepository(db), repo, exec, monitor.Options{})
		router := api.NewRouter(token, nil, func(mux *http.ServeMux) {
			api.RegisterServerRoutes(mux, servers)
			api.RegisterMetricsRoutes(mux, metrics)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); metrics.Run(ctx) }()
		defer func() { cancel(); <-done }()
		advance := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		synctest.Wait() // scheduler tickers are armed
		advance(monitor.DefaultTickInterval)
		first := time.Now()
		stamp := func(s int) string { return clock.FormatRFC3339(first.Add(time.Duration(s) * time.Second)) }

		advance(90 * time.Second) // A succeeded at +0, failed at +30, +60 and +90
		offline := wfGetData[server.Server](t, router, token, aPath)
		if offline.Status != server.StatusOffline || offline.LastError == "" || offline.LastSeenAt == nil || *offline.LastSeenAt != stamp(0) {
			t.Fatalf("after 3 failures: status=%q last_error=%q last_seen_at=%v", offline.Status, offline.LastError, offline.LastSeenAt)
		}
		advance(59 * time.Second)
		if got := attempts.Load(); got != 4 {
			t.Fatalf("A attempts before 60s backoff elapsed = %d, want 4", got)
		}
		advance(time.Second)
		if got := attempts.Load(); got != 5 {
			t.Fatalf("A attempts when retry due = %d, want 5", got)
		}
		advance(5 * time.Second) // A's retry is still waiting; B must publish another sample
		peer := wfGetData[monitor.MetricSample](t, router, token, bPath+"/metrics/latest")
		if peer.ServerID != b.ID || peer.CollectedAt != stamp(155) || peer.Load1 != 2 {
			t.Fatalf("latest peer sample during A retry = (%q, %q, %v), want (%q, %q, 2)", peer.ServerID, peer.CollectedAt, peer.Load1, b.ID, stamp(155))
		}
		close(releaseRetry)
		synctest.Wait()
		recovered := wfGetData[server.Server](t, router, token, aPath)
		if recovered.Status != server.StatusOnline || recovered.LastError != "" || recovered.LastSeenAt == nil || *recovered.LastSeenAt != stamp(155) {
			t.Fatalf("after scheduled retry: status=%q last_error=%q last_seen_at=%v", recovered.Status, recovered.LastError, recovered.LastSeenAt)
		}
		advance(30 * time.Second)
		history := wfGetData[[]monitor.MetricSample](t, router, token, aPath+"/metrics")
		want := []string{stamp(0), stamp(155), stamp(185)}
		if len(history) != len(want) {
			t.Fatalf("A history has %d samples, want only initial, recovery and next normal sample", len(history))
		}
		for i, sample := range history {
			if sample.ServerID != a.ID || sample.CollectedAt != want[i] || sample.Load1 != 1 {
				t.Fatalf("A history[%d] = (%q, %q, %v), want (%q, %q, 1)", i, sample.ServerID, sample.CollectedAt, sample.Load1, a.ID, want[i])
			}
		}
	})
}
