package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
)

func newTestSettingsServer(t *testing.T, updates *SystemUpdates) (http.Handler, string, config.Config, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg, _, err := config.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	settings := NewSystemSettings(cfgPath, cfg, updates, logger)
	var optUpdates []*SystemUpdates
	if updates != nil {
		optUpdates = append(optUpdates, updates)
	}
	h := NewRouter(cfg.MasterKey, logger, func(mux *http.ServeMux) {
		RegisterSystemSettingsRoutes(mux, settings)
	}, optUpdates...)
	return h, cfgPath, cfg, &logBuf
}

func doSettingsReq(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSystemSettingsAuthAndRedaction(t *testing.T) {
	h, _, cfg, logBuf := newTestSettingsServer(t, nil)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, systemSettingsPath},
		{http.MethodPut, systemSettingsPath},
		{http.MethodPost, systemSettingsPath + "/master-key"},
		{http.MethodPost, systemSettingsPath + "/restart"},
	} {
		rec := doSettingsReq(t, h, tc.method, tc.path, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: status=%d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	rec := doSettingsReq(t, h, http.MethodGet, systemSettingsPath, cfg.MasterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), cfg.MasterKey) {
		t.Fatalf("GET settings leaked master_key in response")
	}
	if strings.Contains(logBuf.String(), cfg.MasterKey) {
		t.Fatalf("GET settings leaked master_key in logs")
	}

	var env struct {
		Data systemSettingsResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if env.Data.Mode != "standalone" || !env.Data.CanWrite || env.Data.CanRestart {
		t.Fatalf("unexpected capabilities: %+v", env.Data)
	}
	if !env.Data.MasterKeyConfigured || env.Data.RestartRequired || env.Data.MasterKeyChangedPending {
		t.Fatalf("unexpected initial state: %+v", env.Data)
	}
}

func TestSystemSettingsStandaloneUpdateRevisionAndMasterKey(t *testing.T) {
	h, cfgPath, cfg, logBuf := newTestSettingsServer(t, nil)

	// Read current state.
	rec := doSettingsReq(t, h, http.MethodGet, systemSettingsPath, cfg.MasterKey, "")
	var initial struct {
		Data systemSettingsResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}

	// Reject unknown/protected fields in settings payload.
	badPayload, _ := json.Marshal(map[string]any{
		"revision": initial.Data.Revision,
		"restart":  false,
		"settings": map[string]any{
			"data_dir":   "/tmp/evil",
			"master_key": "override",
		},
	})
	rec = doSettingsReq(t, h, http.MethodPut, systemSettingsPath, cfg.MasterKey, string(badPayload))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for protected fields, got %d: %s", rec.Code, rec.Body.String())
	}

	// Reject restart=true in standalone mode.
	restartPayload, _ := json.Marshal(map[string]any{
		"revision": initial.Data.Revision,
		"restart":  true,
		"settings": initial.Data.Settings,
	})
	rec = doSettingsReq(t, h, http.MethodPut, systemSettingsPath, cfg.MasterKey, string(restartPayload))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for standalone restart, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doSettingsReq(t, h, http.MethodPost, systemSettingsPath+"/restart", cfg.MasterKey, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for standalone POST /restart, got %d", rec.Code)
	}

	// Apply valid update.
	edit := initial.Data.Settings
	edit.MonitorDefaultIntervalSec = 45
	edit.MonitorRetentionDays = 14
	edit.DeployTimeoutSec = 2100
	edit.BackupWebhooks = []config.BackupWebhook{{
		ID:           "alerts",
		URL:          "https://alerts.example.com/hook",
		AllowedCIDRs: []string{"203.0.113.0/24"},
	}}
	goodPayload, _ := json.Marshal(map[string]any{
		"revision": initial.Data.Revision,
		"restart":  false,
		"settings": edit,
	})
	rec = doSettingsReq(t, h, http.MethodPut, systemSettingsPath, cfg.MasterKey, string(goodPayload))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings failed: %d %s", rec.Code, rec.Body.String())
	}
	var updated struct {
		Data systemSettingsResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if !updated.Data.RestartRequired || updated.Data.Revision == initial.Data.Revision {
		t.Fatalf("expected restart_required=true and new revision: %+v", updated.Data)
	}
	for _, f := range []string{"monitor_default_interval_sec", "monitor_retention_days", "deploy_timeout_sec", "backup_webhooks"} {
		if !slices.Contains(updated.Data.PendingFields, f) {
			t.Fatalf("pending fields %v missing %q", updated.Data.PendingFields, f)
		}
	}

	// Stale revision must be rejected with 409.
	rec = doSettingsReq(t, h, http.MethodPut, systemSettingsPath, cfg.MasterKey, string(goodPayload))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "revision_changed") {
		t.Fatalf("expected 409 revision_changed, got %d: %s", rec.Code, rec.Body.String())
	}

	// Rotate master_key without leaking new or old secret.
	newSecret := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	keyPayload, _ := json.Marshal(map[string]any{
		"revision":       updated.Data.Revision,
		"new_master_key": newSecret,
		"restart":        false,
	})
	rec = doSettingsReq(t, h, http.MethodPost, systemSettingsPath+"/master-key", cfg.MasterKey, string(keyPayload))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST master-key failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), newSecret) || strings.Contains(rec.Body.String(), cfg.MasterKey) {
		t.Fatalf("POST master-key leaked secret in response")
	}
	if strings.Contains(logBuf.String(), newSecret) || strings.Contains(logBuf.String(), cfg.MasterKey) {
		t.Fatalf("logs leaked secret")
	}
	reloaded, _, err := config.LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("reload updated config: %v", err)
	}
	if reloaded.MasterKey != newSecret || reloaded.MonitorRetentionDays != 14 {
		t.Fatalf("disk config mismatch after updates")
	}
}

func TestSystemSettingsManagedModeWithUpdater(t *testing.T) {
	managed := &SystemUpdates{
		root:         "/opt/stackpier-server",
		ready:        func() bool { return true },
		configManage: func(context.Context) bool { return false },
	}
	h, _, cfg, _ := newTestSettingsServer(t, managed)

	// Old updater without config_manage reports read-only and rejects writes with 503.
	rec := doSettingsReq(t, h, http.MethodGet, systemSettingsPath, cfg.MasterKey, "")
	var resp struct {
		Data systemSettingsResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.Mode != "managed" || resp.Data.CanWrite || resp.Data.CanRestart || resp.Data.ReadOnlyReason == "" {
		t.Fatalf("expected managed read-only when updater lacks config_manage: %+v", resp.Data)
	}
	payload, _ := json.Marshal(map[string]any{
		"revision": resp.Data.Revision,
		"restart":  false,
		"settings": resp.Data.Settings,
	})
	rec = doSettingsReq(t, h, http.MethodPut, systemSettingsPath, cfg.MasterKey, string(payload))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when updater lacks config_manage, got %d", rec.Code)
	}

	// Enable config_manage and verify save+restart returns 202 and invokes updater hook.
	var gotReq configApplyRequest
	managed.configManage = func(context.Context) bool { return true }
	managed.applyConfig = func(_ context.Context, req configApplyRequest) (configApplyReply, error) {
		gotReq = req
		return configApplyReply{
			OK:         true,
			Restarting: req.Restart,
			Revision:   "newrev",
			Operation:  &ConfigOperation{Action: "apply_config", Status: "restarting", Message: "restarting"},
		}, nil
	}
	managed.restartSvc = func(context.Context) (configApplyReply, error) {
		return configApplyReply{
			OK:         true,
			Restarting: true,
			Operation:  &ConfigOperation{Action: "restart", Status: "restarting", Message: "restarting"},
		}, nil
	}

	edit := resp.Data.Settings
	edit.TaskMaxConcurrency = 8
	payload, _ = json.Marshal(map[string]any{
		"revision": resp.Data.Revision,
		"restart":  true,
		"settings": edit,
	})
	rec = doSettingsReq(t, h, http.MethodPut, systemSettingsPath, cfg.MasterKey, string(payload))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for managed save+restart, got %d: %s", rec.Code, rec.Body.String())
	}
	if !gotReq.Restart || gotReq.ExpectedRevision != resp.Data.Revision || !strings.Contains(gotReq.ConfigJSON, `"task_max_concurrency": 8`) {
		t.Fatalf("unexpected updater applyConfig request: %+v", gotReq)
	}

	rec = doSettingsReq(t, h, http.MethodPost, systemSettingsPath+"/restart", cfg.MasterKey, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for managed POST /restart, got %d: %s", rec.Code, rec.Body.String())
	}
}
