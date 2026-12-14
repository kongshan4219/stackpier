package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
)

// The ordinary M4 host handles SSH, file publication and Compose status. This
// extension models a single Engine's containers and volumes separately: down
// changes the former, only an exact non-forced volume delete changes the latter.
// Nothing writes the SQLite inventory other than the real workload operations.
type volumeEngine struct {
	*m4DualDriverHost
	engineMu          sync.Mutex
	containers        map[string]*volumeContainer
	volumes           map[string]bool
	deletes           []string
	retired           []string // full container IDs removed, separate from volume deletion
	calls             int
	offline           bool
	swapAfterDown     bool   // new socket connections after down reach a different daemon
	partialVolumeList bool   // the Engine returns HTTP 200 plus a non-empty Warnings array
	busyAtDelete      bool   // another client acquired a reference after the final scan
	streamID          string // ID reported by /info on the actual mutation connection
	streamAddr        string // loopback test Engine, never a real Docker socket
	infoChecks        int
}

type volumeMount struct {
	Type, Name, Destination string
	RW                      bool
}

func (m volumeMount) Source() string { return "/var/lib/docker/volumes/" + m.Name + "/_data" }

type volumeContainer struct {
	ID, Name   string
	Config     struct{ Labels map[string]string }
	State      struct{ Status string }
	HostConfig struct {
		AutoRemove  bool
		VolumesFrom []string
	}
	Mounts []volumeMount
}

func newVolumeContainer(project, state string, mounts ...volumeMount) *volumeContainer {
	c := &volumeContainer{ID: fmt.Sprintf("%x", sha256.Sum256([]byte(project))), Name: "/" + project + "-app-1", Mounts: mounts}
	c.Config.Labels = map[string]string{"com.docker.compose.project": project, "com.docker.compose.service": "app", "com.docker.compose.oneoff": "False", "com.docker.compose.config-hash": strings.Repeat("c", 64)}
	c.State.Status = state
	return c
}

const (
	sharedVolume   = "weekly-archive"
	externalVolume = "existing-archive"
	outsideVolume  = "third-party-only"
)

// Valid Compose JSON is also YAML. This fixture needs no interpolation. The
// unused declaration deliberately differs from what is present in Mounts.
func volumeCompose(project string) string {
	return fmt.Sprintf(`{"services":{"app":{"image":"example","volumes":[{"type":"volume","source":"shared","target":"/data","read_only":%t},{"type":"volume","source":"backup","target":"/backup"}]}},"volumes":{"shared":{"name":%q},"backup":{"name":%q,"external":true},"unused":{"name":"never-mounted"}}}`, project == "stackpier-reader", sharedVolume, externalVolume)
}

func newVolumeAPI(t *testing.T) (*m4APIEnv, *volumeEngine) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(t.Context(), filepath.Join(dir, "volumes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &volumeEngine{m4DualDriverHost: newM4DualDriverHost(), containers: map[string]*volumeContainer{}, volumes: map[string]bool{externalVolume: true, outsideVolume: true}}
	h.streamID = "fixture"
	h.streamAddr = h.serveMutationEngine(t)
	h.containers["outside"] = newVolumeContainer("outside", "exited", volumeMount{"volume", outsideVolume, "/private", false})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := server.NewRepository(db)
	svc := server.NewService(repo, h, 30, 10, logger)
	rt := systemd.NewM5Fixture(db, config.Config{DataDir: dir, MasterKey: m4TestMasterKey, ProbeTimeoutSec: 10, TaskMaxConcurrency: 1}, repo, h, logger)
	if err := rt.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Tasks.Stop(context.Background()) })
	ts := httptest.NewServer(api.NewRouter(m4TestMasterKey, logger, func(mux *http.ServeMux) { api.RegisterServerRoutes(mux, svc); api.RegisterSystemdRoutes(mux, rt) }))
	t.Cleanup(ts.Close)
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &m4APIEnv{db: db, handler: httputil.NewSingleHostReverseProxy(u), host: h.m4DualDriverHost}, h
}

// Rendering actual CLI Go templates keeps a query for only Type (used by
// plain down) distinct from a query for all the inventory fields.
var (
	volumeInspectArgs = regexp.MustCompile(`inspect --format '([^']+)' -- '([a-zA-Z0-9_.-]+)'$`)
	volumeConfigFile  = regexp.MustCompile(` -f '([^']+)' --env-file `)
)

func renderVolumeProjection(format string, v any) (remote.CommandResult, error) {
	f := template.FuncMap{"split": strings.Split, "json": func(x any) (string, error) { b, err := json.Marshal(x); return string(b), err }}
	tpl, err := template.New("inspect").Funcs(f).Parse(format)
	if err != nil {
		return remote.CommandResult{}, err
	}
	var b strings.Builder
	err = tpl.Execute(&b, v)
	return remote.CommandResult{Stdout: b.String() + "\n"}, err
}

func (h *volumeEngine) remoteCalls() int {
	h.engineMu.Lock()
	defer h.engineMu.Unlock()
	return h.calls
}

func (h *volumeEngine) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	h.engineMu.Lock()
	defer h.engineMu.Unlock()
	h.calls++
	if h.offline {
		return remote.CommandResult{}, &remote.ConnectError{Message: "offline test engine"}
	}
	project := extractComposeProject(cmd)
	switch {
	case strings.Contains(cmd, " config --format json"):
		args := volumeConfigFile.FindStringSubmatch(cmd)
		if args != nil {
			h.mu.Lock()
			model, ok := h.uploads[target.ServerID][args[1]]
			if !ok {
				model = h.installedFiles[target.ServerID][args[1]].Content
			}
			h.mu.Unlock()
			if json.Valid([]byte(model)) {
				return remote.CommandResult{Stdout: model}, nil
			}
		}
		return remote.CommandResult{ExitCode: 1, Stderr: "fixture expects an uploaded, resolved-form compose file"}, nil
	case strings.Contains(cmd, "docker container ls"):
		var ids []string
		for _, c := range h.containers {
			if c.State.Status != "running" && !strings.Contains(cmd, "docker container ls -aq") {
				continue
			}
			if strings.Contains(cmd, "label=com.docker.compose.project=") && !strings.Contains(cmd, "label=com.docker.compose.project="+c.Config.Labels["com.docker.compose.project"]+"'") {
				continue
			}
			ids = append(ids, c.ID)
		}
		slices.Sort(ids)
		return remote.CommandResult{Stdout: strings.Join(ids, "\n")}, nil
	case strings.Contains(cmd, "docker container inspect"):
		args := volumeInspectArgs.FindStringSubmatch(cmd)
		for _, c := range h.containers {
			if args != nil && c.ID == args[2] {
				return renderVolumeProjection(args[1], c)
			}
		}
		return remote.CommandResult{ExitCode: 1, Stderr: "unknown inspect target"}, nil
	case strings.Contains(cmd, "docker container stop"), strings.Contains(cmd, "docker container rm"):
		for key, c := range h.containers {
			switch {
			case strings.HasSuffix(cmd, "docker container stop -- '"+c.ID+"'"):
				c.State.Status = "exited"
				return remote.CommandResult{}, nil
			case strings.HasSuffix(cmd, "docker container rm -- '"+c.ID+"'") && c.State.Status == "exited":
				delete(h.containers, key)
				h.retired = append(h.retired, c.ID)
				return remote.CommandResult{}, nil
			}
		}
		return remote.CommandResult{ExitCode: 1, Stderr: "expected scoped container action"}, nil
	case strings.Contains(cmd, "docker volume ls -q --filter 'label="):
		return remote.CommandResult{}, nil // no project-labelled volumes on an unbound draft
	case strings.HasSuffix(cmd, "docker volume ls -q --filter driver=local"):
		// Directory removal must examine backing paths, including idle local
		// volumes; listing them here must not import them into the inventory.
		return remote.CommandResult{Stdout: strings.Join(slices.Sorted(maps.Keys(h.volumes)), "\n")}, nil
	case strings.Contains(cmd, "docker volume inspect"):
		args := volumeInspectArgs.FindStringSubmatch(cmd)
		if args == nil {
			return remote.CommandResult{ExitCode: 1, Stderr: "unsupported inspect format"}, nil
		}
		name := args[2]
		if !h.volumes[name] {
			return remote.CommandResult{ExitCode: 1, Stderr: "Error response from daemon: get " + name + ": no such volume"}, nil
		}
		return renderVolumeProjection(args[1], map[string]any{"Name": name, "Driver": "local", "Scope": "local", "Options": map[string]string{}, "Mountpoint": (volumeMount{Name: name}).Source()})
	case strings.Contains(cmd, "xargs -0 -r realpath -e -P -z -- < "):
		// In this Engine all Docker volume mountpoints are canonical paths
		// on /, and none aliases the Compose workload directory.
		_, file, _ := strings.Cut(cmd, " < ")
		file = strings.Trim(file, "'")
		h.mu.Lock()
		paths, ok := h.uploads[target.ServerID][file]
		h.mu.Unlock()
		if !ok {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		return remote.CommandResult{Stdout: paths}, nil
	case strings.Contains(cmd, "{print $3, $4, $5}"):
		return remote.CommandResult{Stdout: "8:1 / /\n"}, nil
	case strings.Contains(cmd, "docker volume rm"):
		h.deletes = append(h.deletes, "forbidden CLI rm") // observable even if the driver ignores the error
		return remote.CommandResult{ExitCode: 1, Stderr: "must verify identity on the mutation connection"}, nil
	case strings.Contains(cmd, "docker volume "):
		return remote.CommandResult{}, fmt.Errorf("unsupported Engine query: %s", cmd)
	}
	res, err := h.m4DualDriverHost.Exec(ctx, target, cmd)
	if err != nil || res.ExitCode != 0 || project == "" || !strings.Contains(cmd, "docker compose") {
		return res, err
	}
	switch {
	case strings.Contains(cmd, " up -d "):
		h.volumes[sharedVolume] = true
		c := newVolumeContainer(project, "running", volumeMount{"volume", sharedVolume, "/data", project != "stackpier-reader"}, volumeMount{"volume", externalVolume, "/backup", true})
		args := volumeConfigFile.FindStringSubmatch(cmd)
		if args == nil {
			return remote.CommandResult{ExitCode: 1, Stderr: "fixture requires an explicit Compose action model"}, nil
		}
		// A container that was removed by ID can't reappear under that same ID.
		if previous := h.containers[project]; previous != nil {
			c.ID = previous.ID
		} else {
			c.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(project+args[1])))
		}
		c.Config.Labels["com.docker.compose.project.config_files"] = args[1]
		c.Config.Labels["com.docker.compose.project.working_dir"] = "/opt/stackpier/workloads/" + extractSlugFromPath(cmd)
		h.containers[project] = c
	case strings.HasSuffix(cmd, " stop"):
		if c := h.containers[project]; c != nil {
			c.State.Status = "exited"
		}
	case strings.Contains(cmd, " down"):
		if strings.Contains(cmd, " -v") || strings.Contains(cmd, " --volumes") {
			return remote.CommandResult{ExitCode: 1, Stderr: "unexpected purging down"}, nil
		}
		delete(h.containers, project)
		if h.swapAfterDown {
			h.streamID = "replacement"
		}
	}
	return res, nil
}

var _ remote.DuplexExecutor = (*volumeEngine)(nil)

// Stand in only for the remote command: the driver's exchange callback writes
// and reads real HTTP on one connection to the loopback Engine fixture.
func (h *volumeEngine) ExecDuplex(ctx context.Context, _ remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	h.engineMu.Lock()
	h.calls++
	offline := h.offline
	h.engineMu.Unlock()
	if offline {
		return &remote.ConnectError{Message: "offline test engine"}
	}
	if cmd != "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/engine.sock' docker system dial-stdio" {
		return fmt.Errorf("unexpected Engine stream command: %s", cmd)
	}
	return exchangeFixture(ctx, h.streamAddr, exchange)
}

// The base lifecycle fixture has no volume inventory. Exercise its directory
// clearance against the same read-only HTTP routes as the stateful Engine.
func (h *m4DualDriverHost) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	h.mu.Lock()
	cfg := *h.serverCfgLocked(target.ServerID)
	h.commands = append(h.commands, m4RecordedCommand{ServerID: target.ServerID, Cmd: cmd})
	h.mu.Unlock()
	prefix := "LC_ALL=C "
	if cfg.dockerMode == "nonroot_sudo_required" && target.UseSudo {
		prefix += "sudo -n "
	}
	if cmd != prefix+"env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/"+cfg.socket+"engine.sock' docker system dial-stdio" {
		return fmt.Errorf("unexpected Engine stream command: %s", cmd)
	}
	fixture := &volumeEngine{}
	session := &volumeSession{id: "fixture" + cfg.engineID}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mutationHTTP(w, r.WithContext(context.WithValue(r.Context(), volumeSessionKey{}, session)))
	}))
	defer s.Close()
	return exchangeFixture(ctx, s.Listener.Addr().String(), exchange)
}

func exchangeFixture(ctx context.Context, addr string, exchange func(io.ReadWriter) error) error {
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	return exchange(c)
}

// Each dial-stdio stream has its own identity check. A GET on a previous
// connection cannot authorize a DELETE here, even if its Engine ID matched.
type volumeSessionKey struct{}
type volumeSession struct {
	id      string
	checked bool
}

func (h *volumeEngine) serveMutationEngine(t *testing.T) string {
	t.Helper()
	s := httptest.NewUnstartedServer(http.HandlerFunc(h.mutationHTTP))
	s.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		h.engineMu.Lock()
		defer h.engineMu.Unlock()
		return context.WithValue(ctx, volumeSessionKey{}, &volumeSession{id: h.streamID})
	}
	s.Start()
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

func fixtureVolume(name string) map[string]any {
	return map[string]any{"Name": name, "Driver": "local", "Scope": "local", "Mountpoint": (volumeMount{Name: name}).Source(), "Options": nil}
}

func (h *volumeEngine) mutationHTTP(w http.ResponseWriter, r *http.Request) {
	h.engineMu.Lock()
	defer h.engineMu.Unlock()
	h.calls++
	s := r.Context().Value(volumeSessionKey{}).(*volumeSession)
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}
	if r.Method == http.MethodGet && r.URL.Path == "/version" {
		_ = json.NewEncoder(w).Encode(map[string]string{"ApiVersion": "1.45", "MinAPIVersion": "1.24"})
		return
	}
	apiPath := strings.TrimPrefix(r.URL.Path, "/v1.45")
	if apiPath == r.URL.Path {
		apiPath = strings.TrimPrefix(apiPath, "/v1.41")
	}
	if r.Method == http.MethodGet && apiPath == "/info" {
		h.infoChecks++
		s.checked = true
		_ = json.NewEncoder(w).Encode(map[string]string{"ID": s.id})
		return
	}
	name, ok := strings.CutPrefix(apiPath, "/volumes/")
	if r.Method == http.MethodDelete && ok {
		if !strings.HasPrefix(r.URL.Path, "/v1.41/volumes/") {
			fail(http.StatusBadRequest, "volume mutation must pin API v1.41")
			return
		}
		h.deletes = append(h.deletes, name) // record attempts even when vetoed below
	}
	if !s.checked || r.ContentLength != 0 {
		fail(http.StatusBadRequest, "expected same-stream info before volume inventory")
		return
	}
	if r.Method == http.MethodGet && apiPath == "/networks" {
		_ = json.NewEncoder(w).Encode([]any{}) // no project networks remain after down
		return
	}
	if r.Method == http.MethodGet && apiPath == "/volumes" {
		var warnings []string
		if h.partialVolumeList {
			warnings = []string{"partial result"}
		}
		rows := make([]map[string]any, 0, len(h.volumes))
		for name := range h.volumes {
			rows = append(rows, fixtureVolume(name))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": rows, "Warnings": warnings})
		return
	}
	if r.Method == http.MethodGet && apiPath == "/containers/json" && r.URL.Query().Get("all") == "1" {
		type mount struct {
			volumeMount
			Source string
		}
		type summary struct {
			ID     string `json:"Id"`
			Labels map[string]string
			Mounts []mount
		}
		var filters map[string][]string
		if raw := r.URL.Query().Get("filters"); raw != "" && json.Unmarshal([]byte(raw), &filters) != nil {
			fail(http.StatusBadRequest, "malformed container filter")
			return
		}
		rows := make([]summary, 0, len(h.containers))
		for _, c := range h.containers {
			if labels := filters["label"]; len(labels) != 0 && !slices.Contains(labels, "com.docker.compose.project="+c.Config.Labels["com.docker.compose.project"]) {
				continue
			}
			mounts := make([]mount, 0, len(c.Mounts))
			for _, m := range c.Mounts {
				mounts = append(mounts, mount{m, m.Source()})
			}
			rows = append(rows, summary{c.ID, c.Config.Labels, mounts})
		}
		_ = json.NewEncoder(w).Encode(rows)
		return
	}
	if !ok || r.URL.RawQuery != "" {
		fail(http.StatusBadRequest, "unexpected Engine request")
		return
	}
	if r.Method == http.MethodGet {
		if !h.volumes[name] {
			fail(http.StatusNotFound, "get "+name+": no such volume")
			return
		}
		_ = json.NewEncoder(w).Encode(fixtureVolume(name))
		return
	}
	if r.Method != http.MethodDelete {
		fail(http.StatusBadRequest, "expected exact non-forced delete")
		return
	}
	busy := h.busyAtDelete
	for _, c := range h.containers {
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name == name {
				busy = true
			}
		}
	}
	if busy {
		fail(http.StatusConflict, "remove "+name+": volume is in use - [private-container-id]")
		return
	}
	if !h.volumes[name] {
		fail(http.StatusNotFound, "get "+name+": no such volume")
		return
	}
	delete(h.volumes, name)
	w.WriteHeader(http.StatusNoContent)
}
