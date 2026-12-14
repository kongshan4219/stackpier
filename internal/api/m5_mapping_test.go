package api_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

var (
	m5StageDirRe      = regexp.MustCompile(`/tmp/stackpier-stage-[A-Za-z0-9._-]+`)
	m5ApplyDstRe      = regexp.MustCompile(`DST='\\''([^']+)`)
	m5ApplyRunUserRe  = regexp.MustCompile(`RUN_USER='\\''([^']*)`)
	m5CheckTargetRe   = regexp.MustCompile(`sh '(/[^']+)' '(/[^']+)' '(/[^']+)' '(file|directory)'$`)
	m5DeleteTargetRe  = regexp.MustCompile(`sh '(/[^']+)' '(/[^']+)' '(file|directory)'$`)
	m5CheckDirEmptyRe = regexp.MustCompile(`sh '(/[^']+)'$`)
	m5DiffEnumWdRe    = regexp.MustCompile(`sh '(/[^']+)'`)
)

// m5MappingHost wraps m4DualDriverHost to simulate M5 data_mappings sync,
// diff-cleanup, mapping-target deletion, and bound Compose Engine duplex queries.
type m5MappingHost struct {
	*m4DualDriverHost

	m5Mu sync.Mutex

	remoteTargets   map[string]map[string]string // serverID -> absPath -> kind ("file"|"directory")
	extraResiduals  map[string]map[string]bool   // serverID -> absPath -> exists
	nonRootSudo     map[string]bool              // serverID -> simulate non-root login with passwordless sudo
	applyCommands   []string
	deleteCmdCalls  int
	diffDeleteCalls int

	stage1FailLine    string // e.g. "STACKPIER_STAGE1_ERR|symlink_target|/opt/stackpier/workloads/app/conf/app.yaml"
	failApplyPath     string // returns exit 1 on matching DST
	transportApplyErr string // returns transport error on matching DST
	deleteConflict    string // e.g. "STACKPIER_MAPPING_CONFLICT|mount_point|/opt/stackpier/workloads/app/data"
	deleteTransport   bool   // transport error during STACKPIER_DELETE_MAPPING_TARGET
	deleteUnconfirmed bool   // exit 0 without confirmation marker
	engineStreamID    string
	volumeBindDevices map[string]string // local volume name -> host device path
}

func newM5MappingHost() *m5MappingHost {
	return &m5MappingHost{
		m4DualDriverHost:  newM4DualDriverHost(),
		remoteTargets:     make(map[string]map[string]string),
		extraResiduals:    make(map[string]map[string]bool),
		nonRootSudo:       make(map[string]bool),
		engineStreamID:    "fixture",
		volumeBindDevices: make(map[string]string),
	}
}

func (h *m5MappingHost) setRemoteTarget(serverID, absPath, kind string) {
	h.m5Mu.Lock()
	defer h.m5Mu.Unlock()
	if h.remoteTargets[serverID] == nil {
		h.remoteTargets[serverID] = make(map[string]string)
	}
	h.remoteTargets[serverID][absPath] = kind
}

func (h *m5MappingHost) removeRemoteTarget(serverID, absPath string) {
	h.m5Mu.Lock()
	defer h.m5Mu.Unlock()
	delete(h.remoteTargets[serverID], absPath)
}

func (h *m5MappingHost) hasRemoteTarget(serverID, absPath string) bool {
	h.m5Mu.Lock()
	defer h.m5Mu.Unlock()
	_, ok := h.remoteTargets[serverID][absPath]
	return ok
}

func (h *m5MappingHost) commandCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.commands)
}

func (h *m5MappingHost) Upload(ctx context.Context, target remote.Target, remotePath string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := ctx.Deadline(); !ok {
		h.missingDeadline = true
	}
	h.uploadCalls[target.ServerID]++
	cleaned := path.Clean(remotePath)
	if cleaned != remotePath {
		return fmt.Errorf("unclean upload path: %s", remotePath)
	}
	allowed := false
	for key := range h.activeStageDirs {
		prefix := target.ServerID + ":"
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		stageDir := strings.TrimPrefix(key, prefix)
		if strings.HasPrefix(remotePath, stageDir+"/") {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("upload outside active staging directory: %s", remotePath)
	}
	if h.uploads[target.ServerID] == nil {
		h.uploads[target.ServerID] = make(map[string]string)
	}
	h.uploads[target.ServerID][remotePath] = string(data)
	return nil
}

func (h *m5MappingHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	h.m5Mu.Lock()
	nonRoot := h.nonRootSudo[target.ServerID]
	stage1Fail := h.stage1FailLine
	failApplyPath := h.failApplyPath
	transportApplyErr := h.transportApplyErr
	deleteConflict := h.deleteConflict
	deleteTransport := h.deleteTransport
	deleteUnconfirmed := h.deleteUnconfirmed
	h.m5Mu.Unlock()

	recordCmd := func() {
		h.mu.Lock()
		h.commands = append(h.commands, m4RecordedCommand{ServerID: target.ServerID, Cmd: cmd})
		h.mu.Unlock()
	}

	switch {
	case strings.Contains(cmd, "STACKPIER_SYNC_PROBE"):
		recordCmd()
		if nonRoot {
			return remote.CommandResult{Stdout: "UID=1000\nUSER=ops\nSUDO_OK=true\n"}, nil
		}
		return remote.CommandResult{Stdout: "UID=0\nUSER=root\nSUDO_OK=true\n"}, nil

	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT"):
		recordCmd()
		m := m5CheckDirEmptyRe.FindStringSubmatch(cmd)
		if len(m) != 2 {
			return remote.CommandResult{}, fmt.Errorf("missing workload directory in probe")
		}
		if h.hasRemoteTarget(target.ServerID, m[1]) || len(h.residualsUnder(target.ServerID, m[1])) > 0 {
			return remote.CommandResult{Stdout: "STACKPIER_DIR_EXISTS\n"}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, nil

	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY"):
		recordCmd()
		wd := ""
		if m := m5CheckDirEmptyRe.FindStringSubmatch(cmd); len(m) == 2 {
			wd = m[1]
		}
		residuals := h.residualsUnder(target.ServerID, wd)
		if len(residuals) > 0 {
			var out strings.Builder
			for _, p := range residuals {
				fmt.Fprintf(&out, "STACKPIER_DIR_RESIDUAL|%s\n", p)
			}
			return remote.CommandResult{Stdout: out.String()}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_EMPTY\n"}, nil

	case strings.Contains(cmd, "STACKPIER_STAGE1_CHECK"):
		recordCmd()
		if stage1Fail != "" {
			return remote.CommandResult{ExitCode: 1, Stdout: stage1Fail + "\n"}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_STAGE1_OK\n"}, nil

	case strings.Contains(cmd, "STACKPIER_APPLY_TARGET"):
		recordCmd()
		// Support blocking gate from m4DualDriverHost for concurrency/workload_busy tests.
		h.mu.Lock()
		if h.blockSubstr != "" && strings.Contains(cmd, h.blockSubstr) {
			gate := h.blockGate
			if h.blockEntered != nil {
				close(h.blockEntered)
				h.blockEntered = nil
			}
			h.mu.Unlock()
			select {
			case <-gate:
			case <-ctx.Done():
				return remote.CommandResult{}, ctx.Err()
			}
		} else {
			h.mu.Unlock()
		}

		dst := ""
		if m := m5ApplyDstRe.FindStringSubmatch(cmd); len(m) == 2 {
			dst = m[1]
		}
		h.m5Mu.Lock()
		h.applyCommands = append(h.applyCommands, cmd)
		h.m5Mu.Unlock()

		if transportApplyErr != "" && dst == transportApplyErr {
			return remote.CommandResult{}, errors.New("simulated SSH connection reset during target apply")
		}
		if failApplyPath != "" && dst == failApplyPath {
			return remote.CommandResult{ExitCode: 1, Stderr: "simulated disk write failure on " + dst}, nil
		}

		kind := workload.MappingKindFile
		if strings.Contains(cmd, "KEEP_DIRS=") {
			kind = workload.MappingKindDirectory
		}
		if dst != "" {
			h.setRemoteTarget(target.ServerID, dst, kind)
		}
		return remote.CommandResult{Stdout: "STACKPIER_TARGET_OK\n"}, nil

	case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
		recordCmd()
		wd := ""
		if m := m5DiffEnumWdRe.FindStringSubmatch(cmd); len(m) == 2 {
			wd = m[1]
		}
		entries := h.enumerateDirectChildren(target.ServerID, wd)
		var buf bytes.Buffer
		for _, e := range entries {
			buf.WriteString(e)
			buf.WriteByte(0)
		}
		buf.WriteString("STACKPIER_DIFF_OK")
		buf.WriteByte(0)
		return remote.CommandResult{Stdout: buf.String()}, nil

	case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
		recordCmd()
		return remote.CommandResult{}, nil

	case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
		recordCmd()
		h.m5Mu.Lock()
		h.diffDeleteCalls++
		h.m5Mu.Unlock()
		// Remove non-mapped installed files under the workload directory while preserving remoteTargets.
		h.mu.Lock()
		if m := m5DiffEnumWdRe.FindStringSubmatch(cmd); len(m) == 2 {
			wd := m[1]
			for dest := range h.installedFiles[target.ServerID] {
				if dest == wd || strings.HasPrefix(dest, wd+"/") {
					if !h.hasRemoteTarget(target.ServerID, dest) {
						delete(h.installedFiles[target.ServerID], dest)
					}
				}
			}
		}
		h.mu.Unlock()
		return remote.CommandResult{}, nil

	case strings.Contains(cmd, "STACKPIER_CHECK_MAPPING_TARGET"):
		recordCmd()
		if deleteConflict != "" {
			return remote.CommandResult{ExitCode: 1, Stderr: deleteConflict + "\n"}, nil
		}
		tp := ""
		if m := m5CheckTargetRe.FindStringSubmatch(cmd); len(m) == 5 {
			tp = m[3]
		}
		if !h.hasRemoteTarget(target.ServerID, tp) {
			return remote.CommandResult{Stdout: "STACKPIER_MAPPING_ABSENT\n"}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_MAPPING_READY\n"}, nil

	case strings.Contains(cmd, "STACKPIER_DELETE_MAPPING_TARGET"):
		recordCmd()
		h.m5Mu.Lock()
		h.deleteCmdCalls++
		h.m5Mu.Unlock()
		if deleteTransport {
			return remote.CommandResult{}, errors.New("simulated SSH disconnect during mapping target delete")
		}
		if deleteUnconfirmed {
			return remote.CommandResult{ExitCode: 0, Stdout: ""}, nil
		}
		tp := ""
		if m := m5DeleteTargetRe.FindStringSubmatch(cmd); len(m) == 4 {
			tp = m[2]
		}
		if !h.hasRemoteTarget(target.ServerID, tp) {
			return remote.CommandResult{Stdout: "STACKPIER_MAPPING_ABSENT\n"}, nil
		}
		h.removeRemoteTarget(target.ServerID, tp)
		return remote.CommandResult{Stdout: "STACKPIER_MAPPING_DELETED\n"}, nil
	}

	return h.m4DualDriverHost.Exec(ctx, target, cmd)
}

func (h *m5MappingHost) residualsUnder(serverID, wd string) []string {
	if wd == "" {
		return nil
	}
	prefix := wd + "/"
	found := make(map[string]struct{})
	h.m5Mu.Lock()
	for p := range h.remoteTargets[serverID] {
		if strings.HasPrefix(p, prefix) {
			rel := strings.TrimPrefix(p, prefix)
			top := strings.SplitN(rel, "/", 2)[0]
			if top != "" {
				found[path.Join(wd, top)] = struct{}{}
			}
		}
	}
	for p := range h.extraResiduals[serverID] {
		if p == wd || strings.HasPrefix(p, prefix) {
			found[p] = struct{}{}
		}
	}
	h.m5Mu.Unlock()
	out := make([]string, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func (h *m5MappingHost) enumerateDirectChildren(serverID, wd string) []string {
	if wd == "" {
		return nil
	}
	prefix := wd + "/"
	entries := make(map[string]struct{})
	h.mu.Lock()
	for p := range h.installedFiles[serverID] {
		if strings.HasPrefix(p, prefix) {
			cur := p
			for cur != wd && strings.HasPrefix(cur, prefix) {
				entries[cur] = struct{}{}
				cur = path.Dir(cur)
			}
		}
	}
	h.mu.Unlock()
	h.m5Mu.Lock()
	for p := range h.remoteTargets[serverID] {
		if strings.HasPrefix(p, prefix) {
			cur := p
			for cur != wd && strings.HasPrefix(cur, prefix) {
				entries[cur] = struct{}{}
				cur = path.Dir(cur)
			}
		}
	}
	h.m5Mu.Unlock()
	out := make([]string, 0, len(entries))
	for p := range entries {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// ExecDuplex serves minimal Docker Engine HTTP-over-stdio endpoints for Compose
// directory / mapping target occupancy verification.
func (h *m5MappingHost) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	h.mu.Lock()
	h.commands = append(h.commands, m4RecordedCommand{ServerID: target.ServerID, Cmd: cmd})
	h.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	stream := &m5EngineStream{
		reply: func(req *http.Request) (int, any) {
			h.m5Mu.Lock()
			engineID := h.engineStreamID
			binds := make(map[string]string, len(h.volumeBindDevices))
			for k, v := range h.volumeBindDevices {
				binds[k] = v
			}
			h.m5Mu.Unlock()

			switch req.URL.Path {
			case "/version":
				return http.StatusOK, map[string]string{"ApiVersion": "1.48", "MinAPIVersion": "1.41"}
			case "/v1.48/info":
				return http.StatusOK, map[string]string{"ID": engineID}
			case "/v1.48/containers/json":
				return http.StatusOK, []any{}
			case "/v1.48/networks":
				return http.StatusOK, []any{}
			case "/v1.48/volumes":
				rows := make([]any, 0, len(binds))
				for name, dev := range binds {
					rows = append(rows, map[string]any{
						"Name":       name,
						"Driver":     "local",
						"Scope":      "local",
						"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
						"Options":    map[string]string{"type": "none", "device": dev, "o": "bind"},
					})
				}
				return http.StatusOK, map[string]any{"Volumes": rows, "Warnings": nil}
			default:
				if name, ok := strings.CutPrefix(req.URL.Path, "/v1.48/volumes/"); ok {
					if dev, exists := binds[name]; exists {
						return http.StatusOK, map[string]any{
							"Name":       name,
							"Driver":     "local",
							"Scope":      "local",
							"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
							"Options":    map[string]string{"type": "none", "device": dev, "o": "bind"},
						}
					}
					return http.StatusNotFound, map[string]string{"message": "no such volume"}
				}
				return http.StatusBadRequest, map[string]string{"message": "unexpected path " + req.URL.Path}
			}
		},
	}
	return exchange(stream)
}

type m5EngineStream struct {
	request  bytes.Buffer
	response bytes.Buffer
	reply    func(*http.Request) (int, any)
}

func (s *m5EngineStream) Read(p []byte) (int, error) {
	return s.response.Read(p)
}

func (s *m5EngineStream) Write(p []byte) (int, error) {
	s.request.Write(p)
	if !bytes.Contains(s.request.Bytes(), []byte("\r\n\r\n")) {
		return len(p), nil
	}
	r := bufio.NewReader(&s.request)
	req, err := http.ReadRequest(r)
	if err != nil {
		return 0, err
	}
	code, val := s.reply(req)
	body, err := json.Marshal(val)
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(&s.response, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", code, http.StatusText(code), len(body))
	s.response.Write(body)
	return len(p), nil
}

type m5APIEnv struct {
	handler http.Handler
	db      *sql.DB
	logs    *apiSyncBuffer
	host    *m5MappingHost
	runtime *systemd.Runtime
	srcRoot string
}

func setupM5APIEnv(t *testing.T) *m5APIEnv {
	t.Helper()

	dir := t.TempDir()
	srcRoot := filepath.Join(dir, "sources")
	if err := os.MkdirAll(srcRoot, 0o755); err != nil {
		t.Fatalf("mkdir srcRoot: %v", err)
	}
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(dir, "m5-api.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &apiSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))
	host := newM5MappingHost()

	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(serverRepo, host, 30, 10, logger)
	rt := systemd.NewM5Fixture(
		db,
		config.Config{
			DataDir:              dir,
			MasterKey:            m4TestMasterKey,
			MaxArtifactSizeBytes: 1024 * 1024,
			ProbeTimeoutSec:      10,
			TaskMaxConcurrency:   2,
		},
		serverRepo,
		host,
		logger,
	)
	rt.Operations.SetSourceRoot(srcRoot)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("runtime.Start failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Tasks.Stop(context.Background()) })

	router := api.NewRouter(m4TestMasterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterSystemdRoutes(mux, rt)
	})
	httpServer := httptest.NewServer(router)
	t.Cleanup(httpServer.Close)

	endpoint, err := url.Parse(httpServer.URL)
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}
	return &m5APIEnv{
		handler: httputil.NewSingleHostReverseProxy(endpoint),
		db:      db,
		logs:    logBuf,
		host:    host,
		runtime: rt,
		srcRoot: srcRoot,
	}
}

func (e *m5APIEnv) writeSourceFile(t *testing.T, rel, content string, mode os.FileMode) string {
	t.Helper()
	full := filepath.Join(e.srcRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir parent for %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		t.Fatalf("write source file %s: %v", rel, err)
	}
	return full
}

func (e *m5APIEnv) createServer(t *testing.T, name, hostAddr, username string, useSudo bool) server.Server {
	t.Helper()
	body := fmt.Sprintf(`{
		"name": %q,
		"host": %q,
		"username": %q,
		"auth_type": "private_key",
		"ssh_secret": %q,
		"ssh_passphrase": %q,
		"use_sudo": %t,
		"managed_root": "/opt/stackpier"
	}`, name, hostAddr, username, m4TestSSHSecret, m4TestSSHPassphrase, useSudo)
	rec := doJSONRequest(t, e.handler, http.MethodPost, "/api/v1/servers", m4TestMasterKey, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/servers = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal server: %v", err)
	}
	return resp.Data
}

func (e *m5APIEnv) probeServerOK(t *testing.T, serverID string) {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodPost, "/api/v1/servers/"+serverID+"/probe", m4TestMasterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /probe = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

func (e *m5APIEnv) createWorkload(t *testing.T, body string) workload.Workload {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodPost, workloadsURL, m4TestMasterKey, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /workloads = %d %s, want 201", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data workload.Workload `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal workload: %v", err)
	}
	return resp.Data
}

func (e *m5APIEnv) enqueueAction(t *testing.T, workloadID, action, body string) task.Task {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodPost, workloadsURL+"/"+workloadID+"/actions/"+action, m4TestMasterKey, body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /actions/%s = %d %s, want 202", action, rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data task.Task `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal task: %v", err)
	}
	return resp.Data
}

func (e *m5APIEnv) waitTask(t *testing.T, taskID, wantStatus string) task.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rec := doJSONRequest(t, e.handler, http.MethodGet, tasksURL+"/"+taskID, m4TestMasterKey, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /tasks/%s = %d %s", taskID, rec.Code, rec.Body.String())
		}
		var resp struct {
			Data task.Task `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal task: %v", err)
		}
		if resp.Data.Status == task.StatusSucceeded || resp.Data.Status == task.StatusFailed {
			if wantStatus != "" && resp.Data.Status != wantStatus {
				t.Fatalf("task %s status = %q (error_code=%q error_message=%q output=%q), want %q",
					taskID, resp.Data.Status, resp.Data.ErrorCode, resp.Data.ErrorMessage, resp.Data.Output, wantStatus)
			}
			return resp.Data
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s", taskID)
	return task.Task{}
}

type mappingTargetAPIResponse struct {
	ID               string  `json:"id"`
	ServerID         string  `json:"server_id"`
	TargetPath       string  `json:"target_path"`
	Kind             string  `json:"kind"`
	ReferenceState   string  `json:"reference_state"`
	SyncState        string  `json:"sync_state"`
	FirstSeenAt      string  `json:"first_seen_at"`
	LastSyncedAt     *string `json:"last_synced_at"`
	LastDeleteResult string  `json:"last_delete_result"`
	LastDeleteAt     *string `json:"last_delete_at"`
	References       []struct {
		WorkloadID   string `json:"workload_id"`
		WorkloadSlug string `json:"workload_slug"`
		WorkloadName string `json:"workload_name"`
		RawMapping   string `json:"raw_mapping"`
		Active       bool   `json:"active"`
		Detached     bool   `json:"detached"`
		UpdatedAt    string `json:"updated_at"`
	} `json:"references"`
}

func (e *m5APIEnv) listMappingTargets(t *testing.T, serverID string) ([]mappingTargetAPIResponse, int) {
	t.Helper()
	before := e.host.commandCount()
	rec := doJSONRequest(t, e.handler, http.MethodGet, "/api/v1/servers/"+serverID+"/mapping-targets", m4TestMasterKey, "")
	if e.host.commandCount() != before {
		t.Fatalf("GET /mapping-targets must be local read-only, executed %d remote commands", e.host.commandCount()-before)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /mapping-targets = %d %s, want 200", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data []mappingTargetAPIResponse `json:"data"`
		Meta struct {
			Total *int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal mapping targets: %v (body=%s)", err, rec.Body.String())
	}
	if resp.Data == nil || resp.Meta.Total == nil || *resp.Meta.Total != len(resp.Data) {
		t.Fatalf("invalid list envelope: data=%v meta.total=%v", resp.Data, resp.Meta.Total)
	}
	return resp.Data, *resp.Meta.Total
}

func findAPIMappingTarget(t *testing.T, items []mappingTargetAPIResponse, targetPath string) mappingTargetAPIResponse {
	t.Helper()
	for _, it := range items {
		if it.TargetPath == targetPath {
			return it
		}
	}
	t.Fatalf("mapping target %q not found in %+v", targetPath, items)
	return mappingTargetAPIResponse{}
}

func TestM5_MappingTargetEndpointsAuthAndStrictProtocol(t *testing.T) {
	env := setupM5APIEnv(t)
	srv := env.createServer(t, "m5-auth", "192.0.2.51", "root", false)
	env.probeServerOK(t, srv.ID)

	w := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "auth-app",
		"name": "Auth App",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"},
		"data_mappings": {"file": ["conf/app.toml:conf/app.toml"]}
	}`, srv.ID))
	_ = w

	items, total := env.listMappingTargets(t, srv.ID)
	if total != 1 || len(items) != 1 {
		t.Fatalf("expected 1 mapping target, got total=%d len=%d", total, len(items))
	}
	target := items[0]
	base := "/api/v1/servers/" + srv.ID + "/mapping-targets"

	// 1. AT-02: Missing or wrong Bearer Token on all three endpoints -> 401 UNAUTHORIZED and zero remote commands.
	beforeCmds := env.host.commandCount()
	authChecks := []struct {
		method, path, body string
	}{
		{http.MethodGet, base, ""},
		{http.MethodDelete, base + "/" + target.ID, fmt.Sprintf(`{"confirm_target_path":%q}`, target.TargetPath)},
		{http.MethodDelete, base + "/" + target.ID + "/record", ""},
	}
	for _, tc := range authChecks {
		for _, tok := range []string{"", "wrong-master-key"} {
			rec := doJSONRequest(t, env.handler, tc.method, tc.path, tok, tc.body)
			decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)
		}
	}
	if env.host.commandCount() != beforeCmds {
		t.Fatalf("unauthorized requests executed remote commands: %d", env.host.commandCount()-beforeCmds)
	}

	// 2. GET /mapping-targets rejects query params and non-empty body.
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, base+"?page=1", m4TestMasterKey, ""), http.StatusBadRequest, apperr.CodeValidationError)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, base, m4TestMasterKey, `{}`), http.StatusBadRequest, apperr.CodeValidationError)

	// 3. DELETE /record rejects query params and non-empty body.
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+target.ID+"/record?force=true", m4TestMasterKey, ""), http.StatusBadRequest, apperr.CodeValidationError)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+target.ID+"/record", m4TestMasterKey, `{}`), http.StatusBadRequest, apperr.CodeValidationError)

	// 4. DELETE /{target_id} rejects query params, missing/wrong Content-Type, empty/null/unknown/wrong-case/mismatch body.
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+target.ID+"?force=true", m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, target.TargetPath)), http.StatusBadRequest, apperr.CodeValidationError)

	// Missing Content-Type even with JSON body.
	reqNoCT := httptest.NewRequest(http.MethodDelete, base+"/"+target.ID, strings.NewReader(fmt.Sprintf(`{"confirm_target_path":%q}`, target.TargetPath)))
	reqNoCT.Header.Set("Authorization", "Bearer "+m4TestMasterKey)
	recNoCT := httptest.NewRecorder()
	env.handler.ServeHTTP(recNoCT, reqNoCT)
	decodeAPIError(t, recNoCT, http.StatusBadRequest, apperr.CodeValidationError)

	// Wrong Content-Type (text/plain).
	reqWrongCT := httptest.NewRequest(http.MethodDelete, base+"/"+target.ID, strings.NewReader(fmt.Sprintf(`{"confirm_target_path":%q}`, target.TargetPath)))
	reqWrongCT.Header.Set("Authorization", "Bearer "+m4TestMasterKey)
	reqWrongCT.Header.Set("Content-Type", "text/plain")
	recWrongCT := httptest.NewRecorder()
	env.handler.ServeHTTP(recWrongCT, reqWrongCT)
	decodeAPIError(t, recWrongCT, http.StatusBadRequest, apperr.CodeValidationError)

	// Invalid JSON payloads with application/json Content-Type.
	invalidBodies := []string{
		``,
		`null`,
		`{}`,
		`{"confirm_target_path": null}`,
		`{"confirm_target_path": ""}`,
		`{"confirm_target_path": 123}`,
		`{"Confirm_Target_Path": "/opt/stackpier/workloads/auth-app/conf/app.toml"}`,
		`{"confirm_target_path": "/opt/stackpier/workloads/auth-app/conf/app.toml", "force": true}`,
		`{"confirm_target_path": "/opt/stackpier/workloads/auth-app/conf/wrong.toml"}`,
	}
	for _, body := range invalidBodies {
		req := httptest.NewRequest(http.MethodDelete, base+"/"+target.ID, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+m4TestMasterKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
	}

	// 5. 404 NOT_FOUND for unknown server or cross-server target_id.
	srv2 := env.createServer(t, "m5-other", "192.0.2.52", "root", false)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, "/api/v1/servers/nonexistent/mapping-targets", m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, "/api/v1/servers/"+srv2.ID+"/mapping-targets/"+target.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, target.TargetPath)), http.StatusNotFound, apperr.CodeNotFound)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, "/api/v1/servers/"+srv2.ID+"/mapping-targets/"+target.ID+"/record", m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)

	if env.host.commandCount() != beforeCmds {
		t.Fatalf("rejected protocol/scope checks executed remote commands: %d", env.host.commandCount()-beforeCmds)
	}
}

func TestDraftNamespaceCreateAndPatchHTTP(t *testing.T) {
	env := setupM5APIEnv(t)
	srv := env.createServer(t, "primary", "192.0.2.53", "root", false)
	peer := env.createServer(t, "peer", "192.0.2.54", "root", false)
	const body = `{"server_id":%q,"slug":"draft","name":"Display Name","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["src:data"]}}`
	const dir = "/opt/stackpier/workloads/draft"
	env.host.setRemoteTarget(srv.ID, dir, workload.MappingKindDirectory)
	post := func() *httptest.ResponseRecorder {
		return doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, m4TestMasterKey, fmt.Sprintf(body, srv.ID))
	}
	assertOccupied := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		details := decodeAPIError(t, rec, http.StatusConflict, apperr.CodeConflict)
		paths, _ := details["paths"].([]any)
		if details["reason"] != "namespace_residuals_exist" || len(paths) != 1 || paths[0] != dir {
			t.Fatalf("occupied directory details = %#v", details)
		}
	}
	assertOccupied(post())
	env.createWorkload(t, fmt.Sprintf(body, peer.ID))
	env.host.removeRemoteTarget(srv.ID, dir)
	w := decodeWorkloadData(t, post(), http.StatusCreated)
	env.host.setRemoteTarget(srv.ID, dir, workload.MappingKindDirectory)
	before := env.host.commandCount()
	dup := decodeAPIError(t, post(), http.StatusConflict, apperr.CodeConflict)
	if dup["field"] != "slug" || env.host.commandCount() != before {
		t.Fatalf("local duplicate should precede SSH: %#v", dup)
	}
	patch := func() *httptest.ResponseRecorder {
		return doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"name":"renamed","data_mappings":{}}`)
	}
	assertOccupied(patch())
	got := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+w.ID, m4TestMasterKey, ""), http.StatusOK)
	if got.ConfigRevision != 1 || got.Name != w.Name || !slices.Equal(got.DataMappings.File, w.DataMappings.File) {
		t.Fatalf("failed save modified draft: %+v", got)
	}
	targets, _ := env.listMappingTargets(t, srv.ID)
	if len(targets) != 1 || targets[0].ReferenceState != workload.MappingRefStateReferenced {
		t.Fatalf("failed save modified mapping references: %+v", targets)
	}
	if _, err := env.db.Exec(`UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID); err != nil {
		t.Fatal(err)
	}
	before = env.host.commandCount()
	updated := decodeWorkloadData(t, patch(), http.StatusOK)
	if updated.ConfigRevision != 2 || updated.DeployedRevision != 0 || env.host.commandCount() != before {
		t.Fatalf("touched draft save = %+v, remote calls = %d", updated, env.host.commandCount()-before)
	}
}

func TestFirstDeployRejectsEmptyDirectoryCreatedAfterDraftSave(t *testing.T) {
	env := setupM5APIEnv(t)
	srv := env.createServer(t, "draft-host", "192.0.2.54", "root", false)
	env.probeServerOK(t, srv.ID)
	env.writeSourceFile(t, "src", "fixture", 0o600)
	w := env.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"draft","name":"Draft","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["src:data"]}}`, srv.ID))
	const dir = "/opt/stackpier/workloads/draft"
	env.host.setRemoteTarget(srv.ID, dir, workload.MappingKindDirectory)
	before := env.host.commandCount()
	queued := env.enqueueAction(t, w.ID, task.ActionDeploy, "")
	done := env.waitTask(t, queued.ID, task.StatusFailed)
	if done.ErrorCode != apperr.CodeConflict || !strings.Contains(done.ErrorMessage, "namespace_residuals_exist") || !strings.Contains(done.ErrorMessage, dir) {
		t.Fatalf("task error = %s %s, want conflict identifying %s", done.ErrorCode, done.ErrorMessage, dir)
	}
	if done.SyncFailureStage != task.SyncFailureStagePrepare || len(done.MappingResults) != 1 || done.MappingResults[0].Result != task.MappingResultNotStarted {
		t.Fatalf("stage = %q, results = %+v", done.SyncFailureStage, done.MappingResults)
	}
	var revision, touched int
	if err := env.db.QueryRow(`SELECT deployed_revision, remote_touched FROM workloads WHERE id = ?`, w.ID).Scan(&revision, &touched); err != nil {
		t.Fatal(err)
	}
	if revision != 0 || touched != 0 || env.host.hasRemoteTarget(srv.ID, dir+"/data") {
		t.Fatalf("blocked deploy changed state: revision=%d touched=%d target exists=%t", revision, touched, env.host.hasRemoteTarget(srv.ID, dir+"/data"))
	}
	cmds := env.host.commandsFor(srv.ID)[before:]
	if len(cmds) == 0 || !strings.Contains(cmds[0], "STACKPIER_CHECK_DIR_ABSENT") {
		t.Fatalf("missing first-deploy directory check: %v", cmds)
	}
	for _, cmd := range cmds[1:] {
		if !strings.Contains(cmd, "systemctl show") {
			t.Fatalf("unexpected command after prepare failure: %s", cmd)
		}
	}
}

func TestM5_SEC05_WorkloadDataMappingsValidationAndStrictJSON(t *testing.T) {
	env := setupM5APIEnv(t)
	srv := env.createServer(t, "m5-sec05", "192.0.2.53", "root", false)
	env.probeServerOK(t, srv.ID)

	beforeCmds := env.host.commandCount()

	// Reject data_mappings_json alias and explicit null on POST.
	badCreatePayloads := []struct {
		name string
		body string
	}{
		{
			"unknown_data_mappings_json",
			fmt.Sprintf(`{"server_id":%q,"slug":"s1","name":"S1","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings_json":{"file":["a:b"]}}`, srv.ID),
		},
		{
			"explicit_null",
			fmt.Sprintf(`{"server_id":%q,"slug":"s2","name":"S2","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":null}`, srv.ID),
		},
		{
			"missing_colon",
			fmt.Sprintf(`{"server_id":%q,"slug":"s3","name":"S3","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["conf/app.toml"]}}`, srv.ID),
		},
		{
			"multiple_colons",
			fmt.Sprintf(`{"server_id":%q,"slug":"s4","name":"S4","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["a:b:c"]}}`, srv.ID),
		},
		{
			"remote_absolute_path",
			fmt.Sprintf(`{"server_id":%q,"slug":"s5","name":"S5","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["conf/app.toml:/etc/app.toml"]}}`, srv.ID),
		},
		{
			"dotdot_in_remote",
			fmt.Sprintf(`{"server_id":%q,"slug":"s6","name":"S6","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["conf/app.toml:../escape"]}}`, srv.ID),
		},
		{
			"collide_dotenv",
			fmt.Sprintf(`{"server_id":%q,"slug":"s7","name":"S7","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"file":["conf/a:.env"]}}`, srv.ID),
		},
		{
			"collide_compose_yaml",
			fmt.Sprintf(`{"server_id":%q,"slug":"s8","name":"S8","type":"docker_compose","spec":{"compose_yaml":"services: {web: {image: nginx}}"},"data_mappings":{"file":["conf/a:compose.yaml"]}}`, srv.ID),
		},
		{
			"collide_timer_run_sh",
			fmt.Sprintf(`{"server_id":%q,"slug":"s9","name":"S9","type":"systemd_timer","spec":{"script_content":"#!/bin/sh\necho ok","schedule_type":"cron","schedule":"0 * * * *"},"data_mappings":{"file":["conf/a:run.sh"]}}`, srv.ID),
		},
		{
			"overlap_within_same_workload",
			fmt.Sprintf(`{"server_id":%q,"slug":"s10","name":"S10","type":"systemd_service","spec":{"exec_start":"/bin/true"},"data_mappings":{"directory":["d:data"],"file":["f:data/app.toml"]}}`, srv.ID),
		},
	}

	for _, tc := range badCreatePayloads {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, m4TestMasterKey, tc.body)
			decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	// Create valid workload, then test PATCH semantics: omit keeps, null rejects, data_mappings_json rejects, {} clears.
	w := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "patch-test",
		"name": "Patch Test",
		"type": "systemd_service",
		"spec": {"exec_start": "/bin/true"},
		"data_mappings": {"file": ["conf/a.toml:conf/a.toml"]}
	}`, srv.ID))
	if len(w.DataMappings.File) != 1 || w.DataMappings.File[0] != "conf/a.toml:conf/a.toml" {
		t.Fatalf("unexpected initial data_mappings: %+v", w.DataMappings)
	}

	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"data_mappings":null}`), http.StatusBadRequest, apperr.CodeValidationError)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"data_mappings_json":{"file":[]}}`), http.StatusBadRequest, apperr.CodeValidationError)

	// Omit data_mappings on PATCH -> preserves original mappings.
	recKeep := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"name":"Patch Test Renamed"}`)
	if recKeep.Code != http.StatusOK {
		t.Fatalf("PATCH omit data_mappings = %d %s, want 200", recKeep.Code, recKeep.Body.String())
	}
	var kept struct {
		Data workload.Workload `json:"data"`
	}
	if err := json.Unmarshal(recKeep.Body.Bytes(), &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept.Data.DataMappings.File) != 1 || kept.Data.ConfigRevision != 2 || !kept.Data.HasPendingChanges {
		t.Fatalf("PATCH omit should keep data_mappings and bump revision: %+v", kept.Data)
	}

	// Empty object {} clears all mappings.
	recClear := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"data_mappings":{}}`)
	if recClear.Code != http.StatusOK {
		t.Fatalf("PATCH clear data_mappings = %d %s, want 200", recClear.Code, recClear.Body.String())
	}
	var cleared struct {
		Data workload.Workload `json:"data"`
	}
	if err := json.Unmarshal(recClear.Body.Bytes(), &cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared.Data.DataMappings.IsEmpty() || cleared.Data.ConfigRevision != 3 {
		t.Fatalf("PATCH {} should clear mappings and bump revision: %+v", cleared.Data)
	}

	commands := env.host.commandsFor(srv.ID)[beforeCmds:]
	if len(commands) != 3 {
		t.Fatalf("got %d remote commands, want a directory check for each valid save", len(commands))
	}
	for _, cmd := range commands {
		if !strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT") {
			t.Fatalf("unexpected command during draft save: %s", cmd)
		}
	}
}

func TestM5_AT15_DeploySyncStagesTaskDTOAndSecretRedaction(t *testing.T) {
	env := setupM5APIEnv(t)
	srv := env.createServer(t, "m5-at15", "192.0.2.54", "ops", true)
	env.host.configureServer(srv.ID, m4ServerConfig{systemdNonRootSudo: true})
	env.host.m5Mu.Lock()
	env.host.nonRootSudo[srv.ID] = true
	env.host.m5Mu.Unlock()
	env.probeServerOK(t, srv.ID)

	const secretBody = "M5_SYNC_SECRET_FILE_BODY_DO_NOT_LEAK_94827"
	env.writeSourceFile(t, "cfg/app.toml", "token="+secretBody+"\n", 0o640)
	env.writeSourceFile(t, "assets/a.txt", "asset-body-"+secretBody+"\n", 0o644)
	if err := os.MkdirAll(filepath.Join(env.srcRoot, "assets", "empty-sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.writeSourceFile(t, "cfg/second.toml", "second=true\n", 0o600)

	// 1. Successful deploy with non-root + use_sudo + run_user, file & directory mappings.
	w := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "sync-svc",
		"name": "Sync Service",
		"type": "systemd_service",
		"spec": {
			"exec_start": "/usr/bin/app",
			"run_user": "appuser"
		},
		"data_mappings": {
			"file": ["cfg/app.toml:conf/app.toml"],
			"directory": ["assets:static"]
		}
	}`, srv.ID))

	tOK := env.waitTask(t, env.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)
	if tOK.SyncFailureStage != "" {
		t.Fatalf("succeeded task should omit sync_failure_stage, got %q", tOK.SyncFailureStage)
	}
	if len(tOK.MappingResults) != 2 {
		t.Fatalf("expected 2 mapping_results, got %+v", tOK.MappingResults)
	}
	for _, mr := range tOK.MappingResults {
		if mr.Result != task.MappingResultConfirmed {
			t.Fatalf("expected confirmed result, got %+v", mr)
		}
		assertWorkloadShanghaiRFC3339(t, "mapping_result.updated_at", mr.UpdatedAt)
	}

	// Verify GET /api/v1/tasks list also includes mapping_results.
	recList := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"?workload_id="+w.ID, m4TestMasterKey, "")
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /tasks = %d %s", recList.Code, recList.Body.String())
	}
	var taskListResp struct {
		Data []task.Task `json:"data"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &taskListResp); err != nil {
		t.Fatal(err)
	}
	if len(taskListResp.Data) != 1 || len(taskListResp.Data[0].MappingResults) != 2 {
		t.Fatalf("GET /tasks list missing mapping_results: %+v", taskListResp.Data)
	}

	// Verify Stage 2 commands used sudo -n and RUN_USER='appuser', and staging dirs were cleaned.
	env.host.m5Mu.Lock()
	applyCmds := append([]string(nil), env.host.applyCommands...)
	env.host.m5Mu.Unlock()
	if len(applyCmds) < 2 {
		t.Fatalf("expected at least 2 apply commands, got %d", len(applyCmds))
	}
	for _, cmd := range applyCmds {
		if !strings.Contains(cmd, "sudo -n ") || !strings.Contains(cmd, `RUN_USER='\''appuser'\''`) {
			t.Fatalf("apply command missing sudo -n or run_user: %s", cmd)
		}
	}
	activeStages, createdStages, cleanedStages := env.host.stageStats()
	if activeStages != 0 || createdStages == 0 || cleanedStages != createdStages {
		t.Fatalf("staging directories leaked: active=%d created=%d cleaned=%d", activeStages, createdStages, cleanedStages)
	}

	// Verify synced secret file content never leaked into task output, error, or logs.
	if strings.Contains(tOK.Output, secretBody) || strings.Contains(tOK.ErrorMessage, secretBody) || strings.Contains(env.logs.String(), secretBody) {
		t.Fatal("synced file content leaked into task output or server logs")
	}

	// Verify mapping-targets listing reflects referenced + synced with Shanghai RFC3339 timestamps.
	targets, total := env.listMappingTargets(t, srv.ID)
	if total != 2 {
		t.Fatalf("expected 2 mapping targets, got %d", total)
	}
	fileTarget := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/sync-svc/conf/app.toml")
	if fileTarget.ReferenceState != workload.MappingRefStateReferenced || fileTarget.SyncState != workload.MappingSyncStateSynced || fileTarget.LastSyncedAt == nil {
		t.Fatalf("unexpected synced target state: %+v", fileTarget)
	}
	assertWorkloadShanghaiRFC3339(t, "first_seen_at", fileTarget.FirstSeenAt)
	assertWorkloadShanghaiRFC3339(t, "last_synced_at", *fileTarget.LastSyncedAt)

	// 2. Stage 1 failure (missing local source) -> sync_failure_stage=prepare, all mapping_results=not_started.
	wPrep := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "prep-fail",
		"name": "Prep Fail",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"},
		"data_mappings": {"file": ["does-not-exist.toml:conf/missing.toml"]}
	}`, srv.ID))
	tPrep := env.waitTask(t, env.enqueueAction(t, wPrep.ID, task.ActionDeploy, "").ID, task.StatusFailed)
	if tPrep.SyncFailureStage != task.SyncFailureStagePrepare {
		t.Fatalf("sync_failure_stage = %q, want %q", tPrep.SyncFailureStage, task.SyncFailureStagePrepare)
	}
	if len(tPrep.MappingResults) != 1 || tPrep.MappingResults[0].Result != task.MappingResultNotStarted {
		t.Fatalf("expected single not_started mapping_result on prepare failure, got %+v", tPrep.MappingResults)
	}
	// Draft should remain untouched (deletable without force_local).
	recDelDraft := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+wPrep.ID, m4TestMasterKey, "")
	if recDelDraft.Code != http.StatusOK {
		t.Fatalf("Stage 1 failure should keep workload draft untouched, DELETE = %d %s", recDelDraft.Code, recDelDraft.Body.String())
	}

	// 3. Stage 2 partial failure -> confirmed + unknown + not_started, sync_failure_stage=sync, staging cleaned.
	wPartial := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "partial-sync",
		"name": "Partial Sync",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"},
		"data_mappings": {
			"file": [
				"cfg/app.toml:conf/1-ok.toml",
				"cfg/second.toml:conf/2-broken.toml",
				"cfg/app.toml:conf/3-unreached.toml"
			]
		}
	}`, srv.ID))
	env.host.m5Mu.Lock()
	env.host.transportApplyErr = "/opt/stackpier/workloads/partial-sync/conf/2-broken.toml"
	env.host.m5Mu.Unlock()
	tPartial := env.waitTask(t, env.enqueueAction(t, wPartial.ID, task.ActionDeploy, "").ID, task.StatusFailed)
	env.host.m5Mu.Lock()
	env.host.transportApplyErr = ""
	env.host.m5Mu.Unlock()

	if tPartial.SyncFailureStage != task.SyncFailureStageSync {
		t.Fatalf("sync_failure_stage = %q, want %q", tPartial.SyncFailureStage, task.SyncFailureStageSync)
	}
	if len(tPartial.MappingResults) != 3 {
		t.Fatalf("expected 3 mapping_results, got %+v", tPartial.MappingResults)
	}
	wantResults := map[string]string{
		"/opt/stackpier/workloads/partial-sync/conf/1-ok.toml":        task.MappingResultConfirmed,
		"/opt/stackpier/workloads/partial-sync/conf/2-broken.toml":    task.MappingResultUnknown,
		"/opt/stackpier/workloads/partial-sync/conf/3-unreached.toml": task.MappingResultNotStarted,
	}
	for _, mr := range tPartial.MappingResults {
		if wantResults[mr.TargetPath] != mr.Result {
			t.Fatalf("mapping result for %s = %q, want %q", mr.TargetPath, mr.Result, wantResults[mr.TargetPath])
		}
	}
	activeStages, _, _ = env.host.stageStats()
	if activeStages != 0 {
		t.Fatalf("staging directory leaked after Stage 2 failure: active=%d", activeStages)
	}

	// Verify sync_state in mapping-targets reflects synced / unknown / configured_only.
	targets, _ = env.listMappingTargets(t, srv.ID)
	if got := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/partial-sync/conf/1-ok.toml"); got.SyncState != workload.MappingSyncStateSynced {
		t.Fatalf("1-ok sync_state = %q, want synced", got.SyncState)
	}
	if got := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/partial-sync/conf/2-broken.toml"); got.SyncState != workload.MappingSyncStateUnknown {
		t.Fatalf("2-broken sync_state = %q, want unknown", got.SyncState)
	}
	if got := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/partial-sync/conf/3-unreached.toml"); got.SyncState != workload.MappingSyncStateConfiguredOnly {
		t.Fatalf("3-unreached sync_state = %q, want configured_only", got.SyncState)
	}

	// 4. deploy_workload stage failure after Stage 2 confirms all mappings.
	wDeployFail := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "compose-fail",
		"name": "Compose Fail",
		"type": "docker_compose",
		"spec": {"compose_yaml": "services:\n  web:\n    image: nginx:alpine\n    volumes:\n      - /srv/external-data:/data:ro\n"},
		"data_mappings": {"file": ["cfg/app.toml:conf/app.toml"]}
	}`, srv.ID))
	env.host.setFailure(" up -d", "mount source invalid on engine")
	tComposeFail := env.waitTask(t, env.enqueueAction(t, wDeployFail.ID, task.ActionDeploy, "").ID, task.StatusFailed)
	env.host.setFailure("", "")

	if tComposeFail.SyncFailureStage != task.SyncFailureStageDeployWorkload {
		t.Fatalf("sync_failure_stage = %q, want %q", tComposeFail.SyncFailureStage, task.SyncFailureStageDeployWorkload)
	}
	if len(tComposeFail.MappingResults) != 1 || tComposeFail.MappingResults[0].Result != task.MappingResultConfirmed {
		t.Fatalf("expected confirmed mapping_result when deploy_workload fails, got %+v", tComposeFail.MappingResults)
	}
	// deployed_revision must remain 0.
	recW := doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+wDeployFail.ID, m4TestMasterKey, "")
	var gotW struct {
		Data workload.Workload `json:"data"`
	}
	if err := json.Unmarshal(recW.Body.Bytes(), &gotW); err != nil {
		t.Fatal(err)
	}
	if gotW.Data.DeployedRevision != 0 {
		t.Fatalf("deployed_revision = %d, want 0 after deploy_workload failure", gotW.Data.DeployedRevision)
	}

	// Retry Compose deploy with external host bind mount succeeds (not rejected by unsafe_bind_source).
	tComposeOK := env.waitTask(t, env.enqueueAction(t, wDeployFail.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)
	if tComposeOK.SyncFailureStage != "" {
		t.Fatalf("retried compose deploy should succeed cleanly, got sync_failure_stage=%q", tComposeOK.SyncFailureStage)
	}
}

func TestM5_AT16_DiffRemoveResidualGuardAndTargetLifecycle(t *testing.T) {
	env := setupM5APIEnv(t)
	srv := env.createServer(t, "m5-at16", "192.0.2.55", "root", false)
	env.probeServerOK(t, srv.ID)

	env.writeSourceFile(t, "cfg/app.toml", "mode=prod\n", 0o644)
	env.writeSourceFile(t, "dir/item.txt", "hello\n", 0o644)

	// 1. Deploy workload with file + directory mappings.
	w := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "lifecycle",
		"name": "Lifecycle App",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"},
		"data_mappings": {
			"file": ["cfg/app.toml:conf/app.toml"],
			"directory": ["dir:data"]
		}
	}`, srv.ID))
	env.waitTask(t, env.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)

	base := "/api/v1/servers/" + srv.ID + "/mapping-targets"
	targets, _ := env.listMappingTargets(t, srv.ID)
	fileT := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/lifecycle/conf/app.toml")
	dirT := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/lifecycle/data")

	// While still referenced, both remote delete and local record delete -> 409 mapping_target_in_use.
	detInUse := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, fileT.TargetPath)), http.StatusConflict, apperr.CodeConflict)
	if detInUse["reason"] != "mapping_target_in_use" {
		t.Fatalf("details.reason = %v, want mapping_target_in_use", detInUse["reason"])
	}
	detRecInUse := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID+"/record", m4TestMasterKey, ""), http.StatusConflict, apperr.CodeConflict)
	if detRecInUse["reason"] != "mapping_target_in_use" {
		t.Fatalf("record delete details.reason = %v, want mapping_target_in_use", detRecInUse["reason"])
	}

	// 2. Normal remove performs diff cleanup preserving both mapped targets.
	env.waitTask(t, env.enqueueAction(t, w.ID, task.ActionRemove, "").ID, task.StatusSucceeded)
	if !env.host.hasRemoteTarget(srv.ID, fileT.TargetPath) || !env.host.hasRemoteTarget(srv.ID, dirT.TargetPath) {
		t.Fatal("diff remove must preserve mapped file and directory targets")
	}

	targets, _ = env.listMappingTargets(t, srv.ID)
	fileT = findAPIMappingTarget(t, targets, fileT.TargetPath)
	dirT = findAPIMappingTarget(t, targets, dirT.TargetPath)
	if fileT.ReferenceState != workload.MappingRefStateUnreferenced || dirT.ReferenceState != workload.MappingRefStateUnreferenced {
		t.Fatalf("after remove, reference_state must be unreferenced: file=%+v dir=%+v", fileT, dirT)
	}

	// 3. Same-slug recreate is blocked with 409 namespace_residuals_exist and lists paths.
	beforeRecreate := env.host.commandCount()
	recRecreate := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, m4TestMasterKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "lifecycle",
		"name": "Lifecycle Reborn",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"}
	}`, srv.ID))
	detRes := decodeAPIError(t, recRecreate, http.StatusConflict, apperr.CodeConflict)
	if env.host.commandCount() != beforeRecreate {
		t.Fatal("local residual history should reject creation before SSH")
	}
	if detRes["reason"] != "namespace_residuals_exist" {
		t.Fatalf("details.reason = %v, want namespace_residuals_exist", detRes["reason"])
	}
	if paths, ok := detRes["paths"].([]any); !ok || len(paths) != 2 {
		t.Fatalf("expected 2 residual paths in details.paths, got %#v", detRes["paths"])
	}

	// 4. Remote delete blocked when server is offline (409 server_offline), then restored.
	if _, err := env.db.Exec(`UPDATE servers SET status = 'offline' WHERE id = ?`, srv.ID); err != nil {
		t.Fatal(err)
	}
	detOffline := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, fileT.TargetPath)), http.StatusConflict, apperr.CodeConflict)
	if detOffline["reason"] != "server_offline" {
		t.Fatalf("details.reason = %v, want server_offline", detOffline["reason"])
	}
	if _, err := env.db.Exec(`UPDATE servers SET status = 'online' WHERE id = ?`, srv.ID); err != nil {
		t.Fatal(err)
	}

	// 4b. configured_only target cannot be deleted remotely -> 409 mapping_target_not_deletable.
	wCfgOnly := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "cfg-only",
		"name": "Cfg Only",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"},
		"data_mappings": {"file": ["cfg/app.toml:conf/never-synced.toml"]}
	}`, srv.ID))
	// Clear its mapping so it becomes unreferenced + configured_only.
	if rec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+wCfgOnly.ID, m4TestMasterKey, `{"data_mappings":{}}`); rec.Code != http.StatusOK {
		t.Fatalf("PATCH clear cfg-only = %d %s", rec.Code, rec.Body.String())
	}
	targets, _ = env.listMappingTargets(t, srv.ID)
	cfgOnlyT := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/cfg-only/conf/never-synced.toml")
	detNotDel := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+cfgOnlyT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, cfgOnlyT.TargetPath)), http.StatusConflict, apperr.CodeConflict)
	if detNotDel["reason"] != "mapping_target_not_deletable" {
		t.Fatalf("details.reason = %v, want mapping_target_not_deletable", detNotDel["reason"])
	}
	// Clean up draft wCfgOnly and its record.
	if rec := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+wCfgOnly.ID, m4TestMasterKey, ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE wCfgOnly = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+cfgOnlyT.ID+"/record", m4TestMasterKey, ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE cfgOnlyT record = %d %s", rec.Code, rec.Body.String())
	}

	// 5. Remote delete blocked when another deploy task is in-flight (409 workload_busy).
	wBusy := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "busy-peer",
		"name": "Busy Peer",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"},
		"data_mappings": {"file": ["cfg/app.toml:conf/peer.toml"]}
	}`, srv.ID))
	entered, releaseGate := env.host.setBlockGate("STACKPIER_APPLY_TARGET")
	busyTask := env.enqueueAction(t, wBusy.ID, task.ActionDeploy, "")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for busy deploy task to enter Stage 2")
	}
	detBusy := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, fileT.TargetPath)), http.StatusConflict, apperr.CodeConflict)
	if detBusy["reason"] != "workload_busy" {
		t.Fatalf("details.reason = %v, want workload_busy", detBusy["reason"])
	}
	releaseGate()
	env.waitTask(t, busyTask.ID, task.StatusSucceeded)

	// Force-local delete of wBusy transitions its target to detached.
	recForceLocal := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+wBusy.ID+"?force_local=true", m4TestMasterKey, "")
	if recForceLocal.Code != http.StatusOK {
		t.Fatalf("DELETE ?force_local=true = %d %s", recForceLocal.Code, recForceLocal.Body.String())
	}
	targets, _ = env.listMappingTargets(t, srv.ID)
	peerT := findAPIMappingTarget(t, targets, "/opt/stackpier/workloads/busy-peer/conf/peer.toml")
	if peerT.ReferenceState != workload.MappingRefStateDetached || len(peerT.References) != 1 || !peerT.References[0].Detached {
		t.Fatalf("expected detached target after force_local delete: %+v", peerT)
	}

	// 6. Remote delete of fileT: first call -> 200 deleted, retains history; repeat call
	// has no deletion authorization (409 mapping_target_not_deletable). An un-deleted target
	// missing on the remote host returns 200 absent, after which reappearing content also has
	// no deletion authorization until another confirmed sync.
	env.host.m5Mu.Lock()
	env.host.deleteConflict = "STACKPIER_MAPPING_CONFLICT|mount_point|/mount/" + m4TestMasterKey
	env.host.m5Mu.Unlock()
	conflict := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, fileT.TargetPath))
	if conflict.Code != http.StatusConflict || strings.Contains(conflict.Body.String(), m4TestMasterKey) {
		t.Fatal("mapping conflict response must redact sensitive values inside details.paths")
	}
	env.host.m5Mu.Lock()
	env.host.deleteConflict = ""
	env.host.m5Mu.Unlock()

	recDel1 := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, fileT.TargetPath))
	if recDel1.Code != http.StatusOK {
		t.Fatalf("first remote delete = %d %s, want 200", recDel1.Code, recDel1.Body.String())
	}
	var del1Resp struct {
		Data mappingTargetAPIResponse `json:"data"`
	}
	if err := json.Unmarshal(recDel1.Body.Bytes(), &del1Resp); err != nil {
		t.Fatal(err)
	}
	if del1Resp.Data.LastDeleteResult != workload.MappingDeleteResultDeleted || del1Resp.Data.LastDeleteAt == nil {
		t.Fatalf("expected last_delete_result=deleted with timestamp, got %+v", del1Resp.Data)
	}
	assertWorkloadShanghaiRFC3339(t, "last_delete_at", *del1Resp.Data.LastDeleteAt)
	if env.host.hasRemoteTarget(srv.ID, fileT.TargetPath) {
		t.Fatal("remote file target should have been deleted")
	}

	detSpentDeleted := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+fileT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, fileT.TargetPath)), http.StatusConflict, apperr.CodeConflict)
	if detSpentDeleted["reason"] != "mapping_target_not_deletable" {
		t.Fatalf("repeat remote delete after deleted reason = %v, want mapping_target_not_deletable", detSpentDeleted["reason"])
	}

	// Out-of-band removal of detached peerT -> 200 absent; reappearing content is not deletable.
	env.host.removeRemoteTarget(srv.ID, peerT.TargetPath)
	recAbsent := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+peerT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, peerT.TargetPath))
	if recAbsent.Code != http.StatusOK {
		t.Fatalf("out-of-band absent remote delete = %d %s, want 200", recAbsent.Code, recAbsent.Body.String())
	}
	var absentResp struct {
		Data mappingTargetAPIResponse `json:"data"`
	}
	if err := json.Unmarshal(recAbsent.Body.Bytes(), &absentResp); err != nil {
		t.Fatal(err)
	}
	if absentResp.Data.LastDeleteResult != workload.MappingDeleteResultAbsent || absentResp.Data.LastDeleteAt == nil {
		t.Fatalf("expected last_delete_result=absent with timestamp, got %+v", absentResp.Data)
	}
	env.host.setRemoteTarget(srv.ID, peerT.TargetPath, workload.MappingKindFile)
	detSpentAbsent := decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+peerT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, peerT.TargetPath)), http.StatusConflict, apperr.CodeConflict)
	if detSpentAbsent["reason"] != "mapping_target_not_deletable" {
		t.Fatalf("repeat remote delete after absent reason = %v, want mapping_target_not_deletable", detSpentAbsent["reason"])
	}
	if !env.host.hasRemoteTarget(srv.ID, peerT.TargetPath) {
		t.Fatal("reappearing remote target must not be deleted after prior absent result")
	}

	// 7. Transport drop during remote delete of dirT records unknown without declaring success.
	env.host.m5Mu.Lock()
	env.host.deleteTransport = true
	env.host.m5Mu.Unlock()
	recUnknown := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+dirT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, dirT.TargetPath))
	env.host.m5Mu.Lock()
	env.host.deleteTransport = false
	env.host.m5Mu.Unlock()
	if recUnknown.Code == http.StatusOK {
		t.Fatalf("transport error during remote delete must not return 200: %s", recUnknown.Body.String())
	}
	targets, _ = env.listMappingTargets(t, srv.ID)
	if got := findAPIMappingTarget(t, targets, dirT.TargetPath); got.LastDeleteResult != workload.MappingDeleteResultUnknown {
		t.Fatalf("expected last_delete_result=unknown persisted after disconnect, got %+v", got)
	}

	// Retry remote delete of dirT succeeds -> deleted.
	recDelDir := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+dirT.ID, m4TestMasterKey, fmt.Sprintf(`{"confirm_target_path":%q}`, dirT.TargetPath))
	if recDelDir.Code != http.StatusOK {
		t.Fatalf("remote delete of dirT = %d %s, want 200", recDelDir.Code, recDelDir.Body.String())
	}

	// 8. DELETE /record removes local history without SSH and returns {"data":{"deleted":true}}.
	beforeCmds := env.host.commandCount()
	for _, id := range []string{fileT.ID, dirT.ID} {
		recRec := doJSONRequest(t, env.handler, http.MethodDelete, base+"/"+id+"/record", m4TestMasterKey, "")
		if recRec.Code != http.StatusOK {
			t.Fatalf("DELETE /record (%s) = %d %s, want 200", id, recRec.Code, recRec.Body.String())
		}
		var delOK struct {
			Data struct {
				Deleted bool `json:"deleted"`
			} `json:"data"`
		}
		if err := json.Unmarshal(recRec.Body.Bytes(), &delOK); err != nil || !delOK.Data.Deleted {
			t.Fatalf("unexpected DELETE /record body: %s", recRec.Body.String())
		}
	}
	if env.host.commandCount() != beforeCmds {
		t.Fatalf("DELETE /record must not execute remote commands, ran %d", env.host.commandCount()-beforeCmds)
	}

	// 9. After remote targets and records are cleared, same-slug recreate and first deploy succeed!
	wReborn := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "lifecycle",
		"name": "Lifecycle Reborn",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/app"}
	}`, srv.ID))
	env.waitTask(t, env.enqueueAction(t, wReborn.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)

	// Remove wReborn so server has zero workloads, only peerT mapping history -> allow managed_root PATCH and DELETE server without SSH.
	env.waitTask(t, env.enqueueAction(t, wReborn.ID, task.ActionRemove, "").ID, task.StatusSucceeded)
	beforeCmds = env.host.commandCount()
	recPatchRoot := doJSONRequest(t, env.handler, http.MethodPatch, "/api/v1/servers/"+srv.ID, m4TestMasterKey, `{"managed_root":"/srv/new-root"}`)
	if recPatchRoot.Code != http.StatusOK {
		t.Fatalf("PATCH managed_root with only mapping history = %d %s, want 200", recPatchRoot.Code, recPatchRoot.Body.String())
	}
	recDelSrv := doJSONRequest(t, env.handler, http.MethodDelete, "/api/v1/servers/"+srv.ID, m4TestMasterKey, "")
	if recDelSrv.Code != http.StatusOK {
		t.Fatalf("DELETE server with only mapping history = %d %s, want 200", recDelSrv.Code, recDelSrv.Body.String())
	}
	if env.host.commandCount() != beforeCmds {
		t.Fatalf("server managed_root update and delete must not execute remote commands, ran %d", env.host.commandCount()-beforeCmds)
	}
}
