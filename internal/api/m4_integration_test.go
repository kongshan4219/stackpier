package api_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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

const (
	m4TestMasterKey     = "m4-api-master-key-9e8d7c6b5a4f3e2d"
	m4TestSSHSecret     = "m4-ssh-private-key-secret-value"
	m4TestSSHPassphrase = "m4-ssh-passphrase-secret-value"
)

var (
	m4AnyUnitRe         = regexp.MustCompile(`stackpier-[a-z0-9-]+\.(?:service|timer)`)
	m4ServiceUnitRe     = regexp.MustCompile(`stackpier-[a-z0-9-]+\.service`)
	m4ShowRe            = regexp.MustCompile(`^systemctl show(?: --all)?(?: -p [A-Za-z]+)+ --(?: 'stackpier-[a-z0-9-]+\.(?:service|timer)')+$`)
	m4ControlRe         = regexp.MustCompile(`^(?:sudo -n )?systemctl (start|restart|stop|enable|disable --now|enable --now) -- '(stackpier-[a-z0-9-]+\.(?:service|timer))'$`)
	m4ComposeProjectRe  = regexp.MustCompile(`-p\s+'?(stackpier-[a-z0-9-]+)'?`)
	m4WorkloadSlugRe    = regexp.MustCompile(`/workloads/([a-z0-9][a-z0-9-]*)`)
	m4StageDirRe        = regexp.MustCompile(`/tmp/stackpier-stage-[A-Za-z0-9._-]+`)
	m4InstallFromRe     = regexp.MustCompile(`(sudo -n )?install (?:-o \d+ )?-m ([0-7]{4}) -T -- '([^']+)' '([^']+)' && (?:sudo -n )?mv -Tf -- '([^']+)' '([^']+)'`)
	m4UpdatePublishArgs = regexp.MustCompile(` sh '(/opt/stackpier/workloads/[a-z0-9-]+)' '(\.stackpier\.tmp\.[a-f0-9]+)' '[0-9]+' '([^']+/compose\.yaml)' '([^']+/env)' '[0-9]*'$`)
	m4SHA256PathRe      = regexp.MustCompile(`sha256sum -- '([^']+)'`)
)

type m4RecordedCommand struct {
	ServerID string
	Cmd      string
}

type m4InstalledFile struct {
	Content  string
	Mode     string
	UsedSudo bool
}

type m4ServerConfig struct {
	engineID, socket   string
	dockerMode         string // "root", "nonroot_sudo_required", "docker_unavailable"
	systemdNonRootSudo bool
	probeOffline       bool
	dockerErrNoise     string
}

// m4DualDriverHost is an in-memory remote fixture implementing remote.Executor and
// remote.Uploader for both SystemdDriver (binary, systemd_service, systemd_timer)
// and DockerComposeDriver (docker_compose), plus server.Service.Probe.
type m4DualDriverHost struct {
	mu sync.Mutex

	servers map[string]*m4ServerConfig

	commands       []m4RecordedCommand
	unitActions    []string // successful actions: verb + serverID/unit
	uploadCalls    map[string]int
	uploads        map[string]map[string]string          // serverID -> stagePath -> content
	installedFiles map[string]map[string]m4InstalledFile // serverID -> destPath -> file
	installedUnits map[string]bool                       // serverID/unit -> true

	composeFiles    map[string]bool   // serverID/project -> compose.yaml exists
	composeEnvFiles map[string]bool   // serverID/project -> .env exists
	composeState    map[string]string // serverID/project -> running|stopped|failed
	composeLogs     map[string]string // serverID/project -> log text

	serviceState map[string]string // serverID/unit.service -> active|inactive|failed
	timerState   map[string]string // serverID/unit.timer -> active|inactive|failed
	journalLogs  map[string]string // serverID/unit.service -> log text

	activeStageDirs  map[string]bool // serverID:stageDir -> true
	createdStageDirs []string
	cleanedStageDirs []string

	invalidCalendars map[string]bool
	missingDeadline  bool

	// Optional failure injection and concurrency gate.
	failSubstr   string
	failStderr   string
	dirResiduals []string
	blockSubstr  string
	blockEntered chan struct{}
	blockGate    chan struct{}
}

func newM4DualDriverHost() *m4DualDriverHost {
	return &m4DualDriverHost{
		servers:          make(map[string]*m4ServerConfig),
		uploads:          make(map[string]map[string]string),
		uploadCalls:      make(map[string]int),
		installedFiles:   make(map[string]map[string]m4InstalledFile),
		installedUnits:   make(map[string]bool),
		composeFiles:     make(map[string]bool),
		composeEnvFiles:  make(map[string]bool),
		composeState:     make(map[string]string),
		composeLogs:      make(map[string]string),
		serviceState:     make(map[string]string),
		timerState:       make(map[string]string),
		journalLogs:      make(map[string]string),
		activeStageDirs:  make(map[string]bool),
		invalidCalendars: make(map[string]bool),
	}
}

func (h *m4DualDriverHost) serverCfgLocked(serverID string) *m4ServerConfig {
	cfg, ok := h.servers[serverID]
	if !ok {
		cfg = &m4ServerConfig{dockerMode: "root"}
		h.servers[serverID] = cfg
	}
	return cfg
}

func (h *m4DualDriverHost) configureServer(serverID string, cfg m4ServerConfig) {
	h.mu.Lock()
	defer h.mu.Unlock()
	copied := cfg
	if copied.dockerMode == "" {
		copied.dockerMode = "root"
	}
	h.servers[serverID] = &copied
}

func (h *m4DualDriverHost) setProbeOffline(serverID string, offline bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.serverCfgLocked(serverID).probeOffline = offline
}

func (h *m4DualDriverHost) setFailure(substr, stderr string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failSubstr = substr
	h.failStderr = stderr
}

func (h *m4DualDriverHost) setDirResiduals(paths ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dirResiduals = append([]string(nil), paths...)
}

func (h *m4DualDriverHost) setBlockGate(substr string) (entered <-chan struct{}, release func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ent := make(chan struct{})
	gate := make(chan struct{})
	h.blockSubstr = substr
	h.blockEntered = ent
	h.blockGate = gate
	var once sync.Once
	return ent, func() {
		once.Do(func() {
			h.mu.Lock()
			h.blockSubstr = ""
			h.mu.Unlock()
			close(gate)
		})
	}
}

func (h *m4DualDriverHost) execCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.commands)
}

func (h *m4DualDriverHost) clearCommands() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commands = nil
	h.unitActions = nil
}

func (h *m4DualDriverHost) commandsFor(serverID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0)
	for _, c := range h.commands {
		if c.ServerID == serverID {
			out = append(out, c.Cmd)
		}
	}
	return out
}

func (h *m4DualDriverHost) resetUploadCount(serverID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.uploadCalls, serverID)
}

func (h *m4DualDriverHost) uploadCountFor(serverID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.uploadCalls[serverID]
}

func (h *m4DualDriverHost) installedFile(serverID, destPath string) (m4InstalledFile, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	files := h.installedFiles[serverID]
	if files == nil {
		return m4InstalledFile{}, false
	}
	f, ok := files[destPath]
	return f, ok
}

func (h *m4DualDriverHost) stageStats() (active, created, cleaned int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.activeStageDirs), len(h.createdStageDirs), len(h.cleanedStageDirs)
}

func (h *m4DualDriverHost) FetchHostKey(_ context.Context, target remote.Target) (string, error) {
	return "SHA256:m4-fixture-" + target.Host, nil
}

func (h *m4DualDriverHost) Upload(ctx context.Context, target remote.Target, remotePath string, r io.Reader) error {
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
	if path.Clean(remotePath) != remotePath || !h.activeStageDirs[target.ServerID+":"+path.Dir(remotePath)] {
		return fmt.Errorf("upload outside active staging directory: %s", remotePath)
	}
	if h.uploads[target.ServerID] == nil {
		h.uploads[target.ServerID] = make(map[string]string)
	}
	h.uploads[target.ServerID][remotePath] = string(data)
	return nil
}

func (h *m4DualDriverHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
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
		h.mu.Lock()
	}
	defer h.mu.Unlock()

	h.commands = append(h.commands, m4RecordedCommand{ServerID: target.ServerID, Cmd: cmd})

	cfg := h.serverCfgLocked(target.ServerID)

	// 1. Server Probe command (must precede systemd preflight because probe also prints CAP_SYSTEMD).
	if strings.Contains(cmd, "OS_PRETTY_NAME=") && strings.Contains(cmd, "CAP_DOCKER_COMPOSE=") {
		if cfg.probeOffline {
			return remote.CommandResult{}, &remote.ConnectError{
				Message: fmt.Sprintf("dial tcp %s:%d: connect: connection refused", target.Host, target.Port),
			}
		}
		if target.HostKeyFingerprint == "" && target.OnHostKeyLearned != nil {
			if err := target.OnHostKeyLearned(ctx, "SHA256:m4-fixture-"+target.Host); err != nil {
				return remote.CommandResult{}, err
			}
		}
		capCompose := cfg.dockerMode != "docker_unavailable"
		stdout := fmt.Sprintf(
			"OS_PRETTY_NAME=Ubuntu 24.04.1 LTS\nARCH=x86_64\nCPU_CORES=4\nMEM_TOTAL_BYTES=8589934592\nCAP_SUDO=true\nCAP_SYSTEMD=true\nCAP_DOCKER_COMPOSE=%t\n",
			capCompose,
		)
		return remote.CommandResult{Stdout: stdout, ExitCode: 0}, nil
	}

	// Host key learning for non-probe commands if not yet learned.
	if target.HostKeyFingerprint == "" && target.OnHostKeyLearned != nil {
		if err := target.OnHostKeyLearned(ctx, "SHA256:m4-fixture-"+target.Host); err != nil {
			return remote.CommandResult{}, err
		}
	}

	// Optional failure injection (checked after probe so offline probe uses probeOffline).
	if h.failSubstr != "" && strings.Contains(cmd, h.failSubstr) {
		stderr := h.failStderr
		if stderr == "" {
			stderr = "simulated remote failure"
		}
		return remote.CommandResult{ExitCode: 1, Stderr: stderr}, nil
	}

	// 2. Docker Compose driver probe.
	if strings.Contains(cmd, "probe_client DIRECT") {
		switch cfg.dockerMode {
		case "nonroot_sudo_required":
			var b strings.Builder
			b.WriteString("UID=1000\n")
			b.WriteString("DOCKER_BIN=true\n")
			b.WriteString("DIRECT_ENDPOINT=unix:///run/user/1000/docker.sock\nDIRECT_COMPOSE=true\n")
			b.WriteString("DIRECT_INFO=fail\n")
			b.WriteString("DIRECT_INFO_ERR=permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock\n")
			if target.UseSudo {
				b.WriteString("CAP_SUDO=true\n")
				b.WriteString("SUDO_ENDPOINT=unix:///run/engine.sock\nSUDO_COMPOSE=true\n")
				b.WriteString("SUDO_INFO=ok\nSUDO_ENGINE=fixture\n")
			} else {
				b.WriteString("CAP_SUDO=false\n")
			}
			return remote.CommandResult{Stdout: b.String(), ExitCode: 0}, nil

		case "docker_unavailable":
			noise := cfg.dockerErrNoise
			if noise != "" {
				noise = " " + noise
			}
			var b strings.Builder
			b.WriteString("UID=0\n")
			b.WriteString("CAP_SUDO=true\n")
			b.WriteString("DOCKER_BIN=false\n")
			b.WriteString("DIRECT_COMPOSE=false\n")
			b.WriteString("DIRECT_COMPOSE_ERR=docker: command not found" + noise + "\n")
			b.WriteString("DIRECT_INFO=fail\n")
			b.WriteString("DIRECT_INFO_ERR=docker: command not found" + noise + "\n")
			return remote.CommandResult{Stdout: b.String(), ExitCode: 0}, nil

		default:
			return remote.CommandResult{
				Stdout:   "UID=0\nCAP_SUDO=true\nDOCKER_BIN=true\nDIRECT_ENDPOINT=unix:///run/" + cfg.socket + "engine.sock\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nDIRECT_ENGINE=fixture" + cfg.engineID + "\n",
				ExitCode: 0,
			}, nil
		}
	}

	// 3. Docker Compose path checks.
	if strings.Contains(cmd, "COMPOSE_FILE_EXISTS=") {
		slug := extractSlugFromPath(cmd)
		projKey := target.ServerID + "/stackpier-" + slug
		return remote.CommandResult{
			Stdout:   fmt.Sprintf("COMPOSE_FILE_EXISTS=%t\nENV_FILE_EXISTS=%t\n", h.composeFiles[projKey], h.composeEnvFiles[projKey]),
			ExitCode: 0,
		}, nil
	}

	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT") {
		if len(h.dirResiduals) > 0 {
			return remote.CommandResult{Stdout: "STACKPIER_DIR_EXISTS\n"}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, nil
	}

	// First-deploy residual check of the workload directory.
	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY") {
		if len(h.dirResiduals) > 0 {
			var b strings.Builder
			for _, p := range h.dirResiduals {
				fmt.Fprintf(&b, "STACKPIER_DIR_RESIDUAL|%s\n", p)
			}
			return remote.CommandResult{Stdout: b.String()}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_EMPTY\n"}, nil
	}

	// 4. Systemd privilege preflight.
	if strings.Contains(cmd, "CAP_SYSTEMD=") {
		if cfg.systemdNonRootSudo {
			return remote.CommandResult{
				Stdout:   "CAP_SYSTEMD=true\nUID=1000\nCAP_SUDO=true\n",
				ExitCode: 0,
			}, nil
		}
		return remote.CommandResult{
			Stdout:   "CAP_SYSTEMD=true\nUID=0\nCAP_SUDO=true\n",
			ExitCode: 0,
		}, nil
	}

	// 5. systemd-analyze calendar validation.
	if strings.Contains(cmd, "systemd-analyze calendar") {
		for bad := range h.invalidCalendars {
			if strings.Contains(cmd, bad) {
				return remote.CommandResult{
					ExitCode: 1,
					Stderr:   fmt.Sprintf("Failed to parse calendar specification '%s': Invalid argument\n", bad),
				}, nil
			}
		}
		return remote.CommandResult{Stdout: "Normalized form: ok\n", ExitCode: 0}, nil
	}

	// 6. Staging directory creation and cleanup.
	if stageDir := m4StageDirRe.FindString(cmd); stageDir != "" {
		stageKey := target.ServerID + ":" + stageDir
		if strings.Contains(cmd, "mkdir -m 0700 -- '"+stageDir+"'") {
			h.activeStageDirs[stageKey] = true
			h.createdStageDirs = append(h.createdStageDirs, stageKey)
			return remote.CommandResult{ExitCode: 0}, nil
		}
		if strings.Contains(cmd, "rm -rf --") && !strings.Contains(cmd, "install ") {
			delete(h.activeStageDirs, stageKey)
			for p := range h.uploads[target.ServerID] {
				if path.Dir(p) == stageDir {
					delete(h.uploads[target.ServerID], p)
				}
			}
			h.cleanedStageDirs = append(h.cleanedStageDirs, stageKey)
			return remote.CommandResult{ExitCode: 0}, nil
		}
	}

	// 7. Binary artifact SHA-256 verification.
	if m := m4SHA256PathRe.FindStringSubmatch(cmd); len(m) == 2 {
		content := ""
		if serverUploads := h.uploads[target.ServerID]; serverUploads != nil {
			content = serverUploads[m[1]]
		}
		return remote.CommandResult{
			Stdout:   fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(content)), m[1]),
			ExitCode: 0,
		}, nil
	}

	// Compose prepares the pair in a private destination directory, then renames both.
	updatePair := strings.Contains(cmd, `mv -Tf -- "$b/next-compose.yaml" compose.yaml`)
	if strings.Contains(cmd, "/compose.yaml' || {") || updatePair {
		stage := m4StageDirRe.FindString(cmd)
		slug := extractSlugFromPath(cmd)
		key := target.ServerID + "/stackpier-" + slug
		if h.installedFiles[target.ServerID] == nil {
			h.installedFiles[target.ServerID] = make(map[string]m4InstalledFile)
		}
		dir := path.Join("/opt/stackpier/workloads", slug)
		usedSudo := strings.Contains(cmd, "sudo -n install")
		if updatePair {
			args := m4UpdatePublishArgs.FindStringSubmatch(cmd)
			if args == nil || args[1] != dir || args[3] != path.Join(stage, "compose.yaml") || args[4] != path.Join(stage, "env") || !h.activeStageDirs[target.ServerID+":"+stage] || !strings.Contains(cmd, `cd -P -- "$1"`) || !strings.Contains(cmd, `mv -Tf -- "$b/next-.env" .env`) {
				return remote.CommandResult{ExitCode: 1, Stderr: "invalid compose publication arguments"}, nil
			}
			usedSudo = strings.Contains(cmd, "sudo -n sh -c ")
		}
		pair := make(map[string]m4InstalledFile)
		for _, item := range []struct{ src, dst, mode string }{{"compose.yaml", "compose.yaml", "0644"}, {"env", ".env", "0600"}} {
			src, dst := path.Join(stage, item.src), path.Join(dir, item.dst)
			body, ok := h.uploads[target.ServerID][src]
			valid := strings.Contains(cmd, "-m "+item.mode+" -T -- '"+src+"'") && strings.Contains(cmd, "'"+dst+"'")
			if updatePair {
				arg := map[string]string{"compose.yaml": "$1", ".env": "$env_source"}[item.dst]
				valid = strings.Contains(cmd, `-m `+item.mode+` -T -- "`+arg+`" "$b/new-`+item.dst+`"`)
			}
			if !ok || !valid {
				return remote.CommandResult{ExitCode: 1, Stderr: "invalid compose pair install"}, nil
			}
			pair[dst] = m4InstalledFile{Content: body, Mode: item.mode, UsedSudo: usedSudo}
		}
		for dst, file := range pair {
			h.installedFiles[target.ServerID][dst] = file
		}
		h.composeFiles[key], h.composeEnvFiles[key] = true, true
		return remote.CommandResult{}, nil
	}
	// 8. Atomic file installation from staging directory.
	if strings.Contains(cmd, "install ") && strings.Contains(cmd, " -T ") {
		m := m4InstallFromRe.FindStringSubmatch(cmd)
		if m == nil || m[4] != m[5] {
			return remote.CommandResult{ExitCode: 1, Stderr: "invalid atomic install command"}, nil
		}
		usedSudo := m[1] != ""
		mode := m[2]
		stageFile := m[3]
		destPath := m[6]
		content, exists := h.uploads[target.ServerID][stageFile]
		if !exists {
			return remote.CommandResult{ExitCode: 1, Stderr: "missing staged source"}, nil
		}
		if h.installedFiles[target.ServerID] == nil {
			h.installedFiles[target.ServerID] = make(map[string]m4InstalledFile)
		}
		h.installedFiles[target.ServerID][destPath] = m4InstalledFile{
			Content:  content,
			Mode:     mode,
			UsedSudo: usedSudo,
		}
		if strings.HasPrefix(destPath, "/etc/systemd/system/") {
			unit := strings.TrimPrefix(destPath, "/etc/systemd/system/")
			h.installedUnits[target.ServerID+"/"+unit] = true
		}
		if slug := extractSlugFromPath(destPath); slug != "" {
			projKey := target.ServerID + "/stackpier-" + slug
			if strings.HasSuffix(destPath, "/compose.yaml") {
				h.composeFiles[projKey] = true
			}
			if strings.HasSuffix(destPath, "/.env") {
				h.composeEnvFiles[projKey] = true
			}
		}
		return remote.CommandResult{ExitCode: 0}, nil
	}

	// 9. Docker Compose operations.
	if strings.Contains(cmd, " config --format json") {
		return remote.CommandResult{Stdout: `{"services":{"app":{"image":"example"}}}`}, nil
	}
	if strings.Contains(cmd, "docker compose") {
		proj := extractComposeProject(cmd)
		projKey := target.ServerID + "/" + proj
		switch {
		case strings.Contains(cmd, "ps -a --format json"):
			return remote.CommandResult{Stdout: renderComposePSJSON(proj, h.composeState[projKey]), ExitCode: 0}, nil
		case strings.Contains(cmd, "logs --tail"):
			return remote.CommandResult{Stdout: h.composeLogs[projKey], ExitCode: 0}, nil
		case strings.Contains(cmd, "up --no-start --remove-orphans --no-build"):
			h.composeState[projKey] = "stopped"
			return remote.CommandResult{Stdout: "created " + proj + "\n", ExitCode: 0}, nil
		case strings.Contains(cmd, " up -d --remove-orphans --no-build"):
			h.composeState[projKey] = "running"
			return remote.CommandResult{Stdout: "started " + proj + "\n", ExitCode: 0}, nil
		case strings.Contains(cmd, " pull"):
			return remote.CommandResult{Stdout: "pulled " + proj + "\n", ExitCode: 0}, nil
		case strings.Contains(cmd, " stop"):
			h.composeState[projKey] = "stopped"
			return remote.CommandResult{Stdout: "stopped " + proj + "\n", ExitCode: 0}, nil
		case strings.Contains(cmd, " start") || strings.Contains(cmd, " restart"):
			h.composeState[projKey] = "running"
			return remote.CommandResult{Stdout: "running " + proj + "\n", ExitCode: 0}, nil
		case strings.Contains(cmd, " down"):
			delete(h.composeState, projKey)
			return remote.CommandResult{Stdout: "removed " + proj + "\n", ExitCode: 0}, nil
		default:
			return remote.CommandResult{ExitCode: 0}, nil
		}
	}

	// 10. Systemd unit file deletion and workload directory deletion.
	if strings.Contains(cmd, "rm -f --") && strings.Contains(cmd, "/etc/systemd/system/") {
		for _, unit := range m4AnyUnitRe.FindAllString(cmd, -1) {
			unitKey := target.ServerID + "/" + unit
			delete(h.installedUnits, unitKey)
			delete(h.serviceState, unitKey)
			delete(h.timerState, unitKey)
			if files := h.installedFiles[target.ServerID]; files != nil {
				delete(files, "/etc/systemd/system/"+unit)
			}
		}
		return remote.CommandResult{ExitCode: 0}, nil
	}
	if strings.Contains(cmd, "rm -rf --") && strings.Contains(cmd, "/workloads/") {
		if slug := extractSlugFromPath(cmd); slug != "" {
			projKey := target.ServerID + "/stackpier-" + slug
			delete(h.composeFiles, projKey)
			delete(h.composeEnvFiles, projKey)
			if files := h.installedFiles[target.ServerID]; files != nil {
				marker := "/workloads/" + slug + "/"
				for p := range files {
					if strings.Contains(p, marker) {
						delete(files, p)
					}
				}
			}
		}
		return remote.CommandResult{ExitCode: 0}, nil
	}

	// 11. Systemd show (preflight checkManaged/checkManagedTimer, queryUnitState, queryTimerState, SyncStatus, SyncTimerStatus).
	systemCmd := strings.TrimPrefix(cmd, "export LC_ALL=C; ")
	systemCmd = strings.TrimPrefix(systemCmd, "LC_ALL=C ")
	showCmd := strings.TrimPrefix(systemCmd, "sudo -n ")
	// The managed-path preflight ends its quoted sh script with a single show query.
	if script, ok := strings.CutPrefix(showCmd, "sh -c 'set -eu\n"); ok {
		lastLine := strings.LastIndexByte(script, '\n') + 1
		if query, quoted := strings.CutSuffix(script[lastLine:], "'"); quoted && !strings.Contains(script[:lastLine], "systemctl ") {
			showCmd = strings.ReplaceAll(query, `'\''`, "'")
		}
	}
	if m4ShowRe.MatchString(showCmd) {
		units := extractShowUnits(showCmd)
		wantID := strings.Contains(showCmd, "-p Id")
		wantFragment := strings.Contains(showCmd, "-p FragmentPath")
		wantActive := strings.Contains(showCmd, "-p ActiveState")
		blocks := make([]string, 0, len(units))
		anyNotFound := false

		for _, u := range units {
			unitKey := target.ServerID + "/" + u
			var lines []string
			if !h.installedUnits[unitKey] {
				anyNotFound = true
				if wantID {
					lines = append(lines, "Id="+u)
				}
				if wantFragment {
					lines = append(lines, "FragmentPath=")
				}
				lines = append(lines, "LoadState=not-found")
				if wantActive {
					lines = append(lines, "ActiveState=inactive", "SubState=dead")
				}
			} else {
				if wantID {
					lines = append(lines, "Id="+u)
				}
				if wantFragment {
					lines = append(lines, "FragmentPath=/etc/systemd/system/"+u)
				}
				lines = append(lines, "LoadState=loaded")
				if wantActive {
					var active, sub string
					if strings.HasSuffix(u, ".timer") {
						active, sub = systemdStatePair(h.timerState[unitKey], "waiting")
					} else {
						active, sub = systemdStatePair(h.serviceState[unitKey], "running")
					}
					lines = append(lines, "ActiveState="+active, "SubState="+sub)
				}
			}
			blocks = append(blocks, strings.Join(lines, "\n"))
		}

		exitCode := 0
		if anyNotFound && wantFragment {
			exitCode = 4
		}
		return remote.CommandResult{
			Stdout:   strings.Join(blocks, "\n\n") + "\n",
			ExitCode: exitCode,
		}, nil
	}

	// 12. Systemd control actions (enable/disable/start/stop/restart).
	if strings.Contains(cmd, "systemctl ") {
		for _, part := range strings.Split(systemCmd, " && ") {
			if strings.TrimPrefix(part, "sudo -n ") == "systemctl daemon-reload" {
				continue
			}
			m := m4ControlRe.FindStringSubmatch(part)
			if m == nil {
				return remote.CommandResult{ExitCode: 1, Stderr: "unsupported systemctl command: " + part}, nil
			}
			key := target.ServerID + "/" + m[2]
			if !h.installedUnits[key] {
				switch m[1] {
				case "disable --now":
					return remote.CommandResult{ExitCode: 1, Stderr: "Failed to disable unit: Unit file " + m[2] + " does not exist."}, nil
				case "stop":
					return remote.CommandResult{ExitCode: 5, Stderr: "Failed to stop " + m[2] + ": Unit " + m[2] + " not loaded."}, nil
				}
				return remote.CommandResult{ExitCode: 4, Stderr: "Unit " + m[2] + " could not be found."}, nil
			}
			h.unitActions = append(h.unitActions, m[1]+" "+key)
			states := h.serviceState
			if strings.HasSuffix(m[2], ".timer") {
				states = h.timerState
			}
			switch m[1] {
			case "stop", "disable --now":
				states[key] = "inactive"
			case "start", "restart", "enable --now":
				states[key] = "active"
			}
		}
		return remote.CommandResult{ExitCode: 0}, nil
	}

	// 13. journalctl logs.
	if strings.Contains(cmd, "journalctl") {
		unit := m4ServiceUnitRe.FindString(cmd)
		return remote.CommandResult{Stdout: h.journalLogs[target.ServerID+"/"+unit], ExitCode: 0}, nil
	}

	return remote.CommandResult{ExitCode: 0}, nil
}

func TestM4Fixture(t *testing.T) {
	h := newM4DualDriverHost()
	target := remote.Target{ServerID: "fixture"}
	ctx := context.Background()
	const dir = "/tmp/stackpier-stage-test"
	const source = dir + "/unit"
	exec := func(cmd string, wantOK bool) remote.CommandResult {
		t.Helper()
		res, err := h.Exec(ctx, target, cmd)
		if err != nil || (res.ExitCode == 0) != wantOK {
			t.Errorf("%q: exit=%d err=%v, want success=%t", cmd, res.ExitCode, err, wantOK)
		}
		return res
	}
	install := func(src, mvSrc, dest string, wantOK bool) {
		t.Helper()
		exec(fmt.Sprintf("install -m 0644 -T -- '%s' '/tmp/unit.new' && mv -Tf -- '%s' '%s'", src, mvSrc, dest), wantOK)
		if _, exists := h.installedFile(target.ServerID, dest); exists != wantOK {
			t.Errorf("%s exists=%t, want %t", dest, exists, wantOK)
		}
	}
	if err := h.Upload(ctx, target, source, strings.NewReader("unit")); err == nil {
		t.Error("upload before mkdir succeeded")
	}
	exec("mkdir -m 0700 -- '"+dir+"'", true)
	if err := h.Upload(ctx, target, source, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	install(source+".missing", "/tmp/unit.new", "/missing-source", false)
	install(source, "/tmp/wrong", "/wrong-move", false)
	for _, unit := range []string{"stackpier-test.service", "stackpier-test.timer"} {
		install(source, "/tmp/unit.new", "/etc/systemd/system/"+unit, true)
		show := "systemctl show -p ActiveState -- '" + unit + "'"
		if res := exec(show, true); !strings.Contains(res.Stdout, "ActiveState=inactive\n") {
			t.Errorf("new %s: %s", unit, res.Stdout)
		}
		invalid := "systemctl start-invalid -- '" + unit + "'"
		exec(invalid, false)
		exec(invalid+" && "+show, false)
		exec(show+" && "+invalid, false)
		exec("systemctl start -- '"+unit+"'", true)
		if res := exec(show, true); !strings.Contains(res.Stdout, "ActiveState=active\n") {
			t.Errorf("started %s: %s", unit, res.Stdout)
		}
	}
	exec("rm -rf -- '"+dir+"'", true)
	exec("mkdir -m 0700 -- '"+dir+"'", true)
	install(source, "/tmp/unit.new", "/after-cleanup", false)
}

func extractSlugFromPath(s string) string {
	m := m4WorkloadSlugRe.FindStringSubmatch(s)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func extractComposeProject(cmd string) string {
	m := m4ComposeProjectRe.FindStringSubmatch(cmd)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func extractShowUnits(showCmd string) []string {
	target := showCmd
	if _, after, ok := strings.Cut(showCmd, " -- "); ok {
		target = after
	}
	raw := m4AnyUnitRe.FindAllString(target, -1)
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, u := range raw {
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

func systemdStatePair(state, activeSub string) (active, sub string) {
	switch state {
	case "active":
		return "active", activeSub
	case "failed":
		return "failed", "failed"
	default:
		return "inactive", "dead"
	}
}

func renderComposePSJSON(project, state string) string {
	switch state {
	case "running":
		return fmt.Sprintf(`[{"ID":"c1","Name":"%s-app-1","Labels":"com.docker.compose.oneoff=False","Service":"app","State":"running","ExitCode":0}]`, project)
	case "stopped":
		return fmt.Sprintf(`[{"ID":"c1","Name":"%s-app-1","Labels":"com.docker.compose.oneoff=False","Service":"app","State":"exited","ExitCode":0}]`, project)
	case "failed":
		return fmt.Sprintf(`[{"ID":"c1","Name":"%s-app-1","Labels":"com.docker.compose.oneoff=False","Service":"app","State":"exited","ExitCode":1}]`, project)
	default:
		return "[]"
	}
}

type m4APIEnv struct {
	handler http.Handler
	db      *sql.DB
	logs    *apiSyncBuffer
	host    *m4DualDriverHost
	runtime *systemd.Runtime
}

func setupM4APIEnv(t *testing.T) *m4APIEnv {
	t.Helper()

	dir := t.TempDir()
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(dir, "m4-api.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &apiSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))
	host := newM4DualDriverHost()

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
	return &m4APIEnv{
		handler: httputil.NewSingleHostReverseProxy(endpoint),
		db:      db,
		logs:    logBuf,
		host:    host,
		runtime: rt,
	}
}

func (e *m4APIEnv) createServer(t *testing.T, name, hostAddr, username string, useSudo bool) server.Server {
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
	assertJSONContentType(t, rec)
	var resp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal server: %v", err)
	}
	return resp.Data
}

func (e *m4APIEnv) probeServerOK(t *testing.T, serverID string) server.Server {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodPost, "/api/v1/servers/"+serverID+"/probe", m4TestMasterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/servers/%s/probe = %d %s, want 200", serverID, rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal probed server: %v", err)
	}
	return resp.Data
}

func (e *m4APIEnv) getServer(t *testing.T, serverID string) server.Server {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodGet, "/api/v1/servers/"+serverID, m4TestMasterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/servers/%s = %d %s, want 200", serverID, rec.Code, rec.Body.String())
	}
	var resp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal server: %v", err)
	}
	return resp.Data
}

func (e *m4APIEnv) uploadArtifact(t *testing.T, content string) artifactRecord {
	t.Helper()
	rec := postArtifactWithKey(t, e.handler, m4TestMasterKey, content)
	return createdArtifact(t, rec)
}

func (e *m4APIEnv) createWorkload(t *testing.T, body string) workload.Workload {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodPost, workloadsURL, m4TestMasterKey, body)
	return decodeWorkloadData(t, rec, http.StatusCreated)
}

func (e *m4APIEnv) getWorkload(t *testing.T, id string) workload.Workload {
	t.Helper()
	rec := doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+id, m4TestMasterKey, "")
	return decodeWorkloadData(t, rec, http.StatusOK)
}

func (e *m4APIEnv) enqueueAction(t *testing.T, workloadID, action, body string) task.Task {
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
		t.Fatalf("unmarshal action task: %v (body=%s)", err, rec.Body.String())
	}
	if resp.Data.ID == "" || resp.Data.TaskID != resp.Data.ID {
		t.Fatalf("accepted action task ids mismatch: id=%q task_id=%q", resp.Data.ID, resp.Data.TaskID)
	}
	assertWorkloadShanghaiRFC3339(t, "task.created_at", resp.Data.CreatedAt)
	return resp.Data
}

func (e *m4APIEnv) waitTask(t *testing.T, taskID, wantStatus string) (task.Task, map[string]any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := doJSONRequest(t, e.handler, http.MethodGet, tasksURL+"/"+taskID, m4TestMasterKey, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/tasks/%s = %d %s, want 200", taskID, rec.Code, rec.Body.String())
		}
		var raw struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal raw task: %v", err)
		}
		var typed struct {
			Data task.Task `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &typed); err != nil {
			t.Fatalf("unmarshal typed task: %v", err)
		}
		st := typed.Data.Status
		if st == task.StatusSucceeded || st == task.StatusFailed {
			if st != wantStatus {
				t.Fatalf("task %s (%s) status = %q, want %q (error_code=%q error_message=%q output=%q)",
					taskID, typed.Data.Action, st, wantStatus, typed.Data.ErrorCode, typed.Data.ErrorMessage, typed.Data.Output)
			}
			if typed.Data.StartedAt == nil || typed.Data.FinishedAt == nil {
				t.Fatalf("terminal task %s missing timestamps: started_at=%v finished_at=%v", taskID, typed.Data.StartedAt, typed.Data.FinishedAt)
			}
			assertWorkloadShanghaiRFC3339(t, "task.started_at", *typed.Data.StartedAt)
			assertWorkloadShanghaiRFC3339(t, "task.finished_at", *typed.Data.FinishedAt)
			return typed.Data, raw.Data
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for task %s (%s), last status=%q", taskID, typed.Data.Action, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *m4APIEnv) getLogs(t *testing.T, workloadID string, query string) (content string, lines int) {
	t.Helper()
	u := workloadsURL + "/" + workloadID + "/logs"
	if query != "" {
		u += "?" + query
	}
	rec := doJSONRequest(t, e.handler, http.MethodGet, u, m4TestMasterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", u, rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data struct {
			WorkloadID string `json:"workload_id"`
			Content    string `json:"content"`
			Lines      int    `json:"lines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal logs: %v", err)
	}
	if resp.Data.WorkloadID != workloadID {
		t.Fatalf("logs workload_id = %q, want %q", resp.Data.WorkloadID, workloadID)
	}
	return resp.Data.Content, resp.Data.Lines
}

func assertNoSecrets(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("%s leaked secret %q", label, s)
		}
	}
}

// TestAT11_DockerComposeLifecycle verifies AT-11, AT-14, AR-03, SEC-01, SEC-03, and SEC-04
// end-to-end over the full HTTP API, real SQLite store, and dual-driver runtime.
func TestAT11_DockerComposeLifecycle(t *testing.T) {
	env := setupM4APIEnv(t)

	// 1. Create non-root server with use_sudo=true and no direct docker socket permission.
	srv := env.createServer(t, "compose-sudo-host", "10.10.11.1", "deploy", true)
	env.host.configureServer(srv.ID, m4ServerConfig{dockerMode: "nonroot_sudo_required"})
	probed := env.probeServerOK(t, srv.ID)
	if probed.Status != server.StatusOnline || !probed.Capabilities.DockerCompose || !probed.Capabilities.Sudo {
		t.Fatalf("probed server = {status:%q caps:%+v}, want online with docker_compose+sudo", probed.Status, probed.Capabilities)
	}

	// Verify Bearer Token auth enforcement on workload endpoints.
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, workloadsURL},
		{http.MethodPost, workloadsURL},
	} {
		rec := doJSONRequest(t, env.handler, ep.method, ep.path, "wrong-bearer-token-at11", "")
		decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)
	}

	// SEC-02/SEC-03 guard at API boundary: unsafe slug rejected before any remote call.
	callsBeforeInvalid := env.host.execCount()
	invalidSlugRec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, m4TestMasterKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "../escape",
		"name": "Bad Slug",
		"type": "docker_compose",
		"spec_json": {"compose_yaml": "services:\n  web:\n    image: nginx:alpine\n"}
	}`, srv.ID))
	decodeAPIError(t, invalidSlugRec, http.StatusBadRequest, apperr.CodeValidationError)
	if env.host.execCount() != callsBeforeInvalid {
		t.Fatalf("invalid slug triggered remote commands: before=%d after=%d", callsBeforeInvalid, env.host.execCount())
	}

	// 2. Create docker_compose workload #1 with $SECRET and single-quote env values.
	const (
		envV1Dollar = "v1-$SECRET-literal-dollar"
		envV1Quoted = "v1-'single'-$KEEP"
		envV2Dollar = "v2-$ROTATED-secret-value"
		envV2Clean  = "v2-rotated-clean-token"
		composeV1   = "services:\n  web:\n    image: nginx:1.25-alpine\n"
		composeV2   = "services:\n  web:\n    image: nginx:1.27-alpine\n"
	)
	w1 := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "web",
		"name": "Web Stack",
		"type": "docker_compose",
		"spec_json": {"compose_yaml": %q, "pull_before_up": false},
		"env_json": {"API_SECRET": %q, "QUOTED_SECRET": %q}
	}`, srv.ID, composeV1, envV1Dollar, envV1Quoted))
	if w1.ConfigRevision != 1 || w1.DeployedRevision != 0 || !w1.HasPendingChanges || w1.DesiredState != workload.DesiredStateRunning {
		t.Fatalf("created compose workload = %+v", w1)
	}

	patchRoot := func(root string, status int) {
		t.Helper()
		rec := doJSONRequest(t, env.handler, http.MethodPatch, "/api/v1/servers/"+srv.ID, m4TestMasterKey, fmt.Sprintf(`{"managed_root":%q}`, root))
		if rec.Code != status {
			t.Fatalf("PATCH root status=%d want %d", rec.Code, status)
		}
	}
	patchRoot("/srv/draft", 200)
	patchRoot("/opt/stackpier", 200)
	// Unauthenticated action / sync / logs must return 401.
	for _, ep := range []struct{ method, path string }{
		{http.MethodPost, workloadsURL + "/" + w1.ID + "/actions/deploy"},
		{http.MethodPost, workloadsURL + "/" + w1.ID + "/sync"},
		{http.MethodGet, workloadsURL + "/" + w1.ID + "/logs"},
	} {
		rec := doJSONRequest(t, env.handler, ep.method, ep.path, "", "")
		decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)
	}

	// 3. Deploy workload #1 -> verify 202 + task_id, -p stackpier-web, compose.yaml (0644),
	// .env (0600, literal $SECRET), sudo -n escalation, staging cleanup, deployed_revision=1, running.
	env.host.clearCommands()
	env.runtime.Tasks.Pause()
	deployTask := env.enqueueAction(t, w1.ID, task.ActionDeploy, "")
	patchRoot("/srv/queued", 409)
	env.runtime.Tasks.Resume()
	deployDone, _ := env.waitTask(t, deployTask.ID, task.StatusSucceeded)
	assertNoSecrets(t, "deploy task output", deployDone.Output, envV1Dollar, envV1Quoted, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey)

	w1AfterDeploy := env.getWorkload(t, w1.ID)
	if w1AfterDeploy.DeployedRevision != 1 || w1AfterDeploy.ConfigRevision != 1 || w1AfterDeploy.HasPendingChanges || w1AfterDeploy.ObservedState != workload.ObservedStateRunning || w1AfterDeploy.LastSyncedAt == nil {
		t.Fatalf("after deploy = %+v, want rev=1/1 pending=false state=running", w1AfterDeploy)
	}

	composeFile, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/web/compose.yaml")
	if !ok || composeFile.Mode != "0644" || !composeFile.UsedSudo || composeFile.Content != composeV1 {
		t.Fatalf("installed compose.yaml = {ok:%t mode:%q sudo:%t content:%q}", ok, composeFile.Mode, composeFile.UsedSudo, composeFile.Content)
	}
	envFile, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/web/.env")
	if !ok || envFile.Mode != "0600" || !envFile.UsedSudo {
		t.Fatalf("installed .env = {ok:%t mode:%q sudo:%t}", ok, envFile.Mode, envFile.UsedSudo)
	}
	wantEnvLine1 := "API_SECRET='" + envV1Dollar + "'"
	wantEnvLine2 := `QUOTED_SECRET="v1-'single'-\$KEEP"`
	if !strings.Contains(envFile.Content, wantEnvLine1) || !strings.Contains(envFile.Content, wantEnvLine2) {
		t.Fatalf("installed .env content =\n%s\nwant lines:\n%s\n%s", envFile.Content, wantEnvLine1, wantEnvLine2)
	}

	deployCmds := env.host.commandsFor(srv.ID)
	var sawSudoUp, sawSudoPS bool
	for _, cmd := range deployCmds {
		assertNoSecrets(t, "remote deploy command", cmd, envV1Dollar, envV1Quoted)
		if strings.Contains(cmd, "docker compose") && !strings.Contains(cmd, "probe_client DIRECT") {
			if !strings.Contains(cmd, "sudo -n ") {
				t.Fatalf("expected sudo -n escalation on compose command: %s", cmd)
			}
			if !strings.Contains(cmd, "-p 'stackpier-web'") {
				t.Fatalf("compose command missing managed project -p 'stackpier-web': %s", cmd)
			}
			if strings.Contains(cmd, "up -d --remove-orphans --no-build") {
				sawSudoUp = true
			}
			if strings.Contains(cmd, "ps -a --format json") {
				sawSudoPS = true
			}
		}
	}
	if !sawSudoUp || !sawSudoPS {
		t.Fatalf("missing expected sudo docker compose commands: sawUp=%t sawPS=%t cmds=%v", sawSudoUp, sawSudoPS, deployCmds)
	}
	if active, created, cleaned := env.host.stageStats(); active != 0 || created == 0 || cleaned != created {
		t.Fatalf("staging cleanup mismatch after deploy: active=%d created=%d cleaned=%d", active, created, cleaned)
	}
	env.host.mu.Lock()
	missingDeadline := env.host.missingDeadline
	env.host.mu.Unlock()
	if missingDeadline {
		t.Fatal("upload called without bounded context deadline")
	}

	// 4. PATCH env_json and compose_yaml -> config_revision=2, deployed_revision=1, has_pending_changes=true, 0 remote commands.
	callsBeforePatch := env.host.execCount()
	patchRec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w1.ID, m4TestMasterKey, fmt.Sprintf(`{
		"spec_json": {"compose_yaml": %q, "pull_before_up": true},
		"env_json": {"API_SECRET": %q, "QUOTED_SECRET": %q}
	}`, composeV2, envV2Dollar, envV2Clean))
	w1Patched := decodeWorkloadData(t, patchRec, http.StatusOK)
	if w1Patched.ConfigRevision != 2 || w1Patched.DeployedRevision != 1 || !w1Patched.HasPendingChanges {
		t.Fatalf("after PATCH = {cfg:%d dep:%d pending:%t}, want {2 1 true}", w1Patched.ConfigRevision, w1Patched.DeployedRevision, w1Patched.HasPendingChanges)
	}
	if w1Patched.Env["API_SECRET"] != envV2Dollar || w1Patched.Env["QUOTED_SECRET"] != envV2Clean {
		t.Fatalf("patched env_json mismatch: %+v", w1Patched.Env)
	}
	detailRec := doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+w1.ID, m4TestMasterKey, "")
	var detail struct {
		Data struct {
			Spec workload.DockerComposeSpec `json:"spec_json"`
			Env  map[string]string          `json:"env_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil || detailRec.Code != http.StatusOK {
		t.Fatalf("GET after PATCH: status=%d err=%v", detailRec.Code, err)
	}
	if detail.Data.Spec.ComposeYAML != composeV2 || !maps.Equal(detail.Data.Env, map[string]string{"API_SECRET": envV2Dollar, "QUOTED_SECRET": envV2Clean}) {
		t.Fatal("GET after PATCH did not return the updated Compose YAML and environment")
	}
	if env.host.execCount() != callsBeforePatch {
		t.Fatalf("PATCH executed remote commands: before=%d after=%d", callsBeforePatch, env.host.execCount())
	}
	// Remote files must remain at deployed v1 until an explicit deploy runs.
	if remoteCompose, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/web/compose.yaml"); !ok || remoteCompose.Content != composeV1 {
		t.Fatalf("PATCH unexpectedly altered remote compose.yaml: ok=%t content=%q", ok, remoteCompose.Content)
	}

	for _, fail := range []string{" config --format json", " pull", " up -d"} {
		env.host.setFailure(fail, "synthetic failed command")
		attempt := env.enqueueAction(t, w1.ID, task.ActionDeploy, "")
		env.waitTask(t, attempt.ID, task.StatusFailed)
		if got := env.getWorkload(t, w1.ID); got.DeployedRevision != 1 || !got.HasPendingChanges {
			t.Fatal("failed update advanced revision")
		}
		for name, want := range map[string]string{"compose.yaml": composeV1, ".env": envFile.Content} {
			got, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/web/"+name)
			if !ok || got.Content != want {
				t.Fatalf("%s failure replaced %s", fail, name)
			}
		}
	}
	// Simulate loss of the published YAML alone. Failed recovery must leave the previous env intact.
	env.host.mu.Lock()
	key := srv.ID + "/stackpier-web"
	env.host.composeFiles[key] = false
	delete(env.host.installedFiles[srv.ID], "/opt/stackpier/workloads/web/compose.yaml")
	env.host.mu.Unlock()
	for _, fail := range []string{" pull", " up -d"} {
		env.host.setFailure(fail, "fixture failure")
		env.waitTask(t, env.enqueueAction(t, w1.ID, task.ActionDeploy, "").ID, task.StatusFailed)
		if got, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/web/.env"); !ok || got != envFile {
			t.Fatal("missing YAML recovery replaced previous env")
		}
		if _, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/web/compose.yaml"); ok {
			t.Fatal("failed recovery published candidate YAML")
		}
	}
	env.host.mu.Lock()
	env.host.composeFiles[key] = true
	env.host.installedFiles[srv.ID]["/opt/stackpier/workloads/web/compose.yaml"] = composeFile
	env.host.mu.Unlock()
	env.host.setFailure("", "")
	// 5. stop -> start -> restart lifecycle on workload #1.
	env.host.clearCommands()
	stopTask := env.enqueueAction(t, w1.ID, task.ActionStop, "")
	env.waitTask(t, stopTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, w1.ID); got.ObservedState != workload.ObservedStateStopped {
		t.Fatalf("after stop observed_state = %q, want stopped", got.ObservedState)
	}

	startTask := env.enqueueAction(t, w1.ID, task.ActionStart, "")
	env.waitTask(t, startTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, w1.ID); got.ObservedState != workload.ObservedStateRunning {
		t.Fatalf("after start observed_state = %q, want running", got.ObservedState)
	}

	restartTask := env.enqueueAction(t, w1.ID, task.ActionRestart, "")
	env.waitTask(t, restartTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, w1.ID); got.ObservedState != workload.ObservedStateRunning {
		t.Fatalf("after restart observed_state = %q, want running", got.ObservedState)
	}
	var sawStop, sawStart, sawRestart bool
	for _, cmd := range env.host.commandsFor(srv.ID) {
		if strings.HasPrefix(cmd, "sudo -n env ") && strings.Contains(cmd, "-p 'stackpier-web'") {
			if strings.HasSuffix(cmd, " stop") {
				sawStop = true
			}
			if strings.HasSuffix(cmd, " start") {
				sawStart = true
			}
			if strings.HasSuffix(cmd, " restart") {
				sawRestart = true
			}
		}
	}
	if !sawStop || !sawStart || !sawRestart {
		t.Fatalf("missing compose control commands: stop=%t start=%t restart=%t", sawStop, sawStart, sawRestart)
	}

	// AR-03: Create workload #2 (cache), hold workload #1's restart in running state:
	// - second action on workload #1 immediately returns 409 WORKLOAD_BUSY;
	// - workload #2 deploys concurrently within TaskMaxConcurrency=2.
	w2 := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "cache",
		"name": "Cache Stack",
		"type": "docker_compose",
		"spec_json": {"compose_yaml": "services:\n  redis:\n    image: redis:7-alpine\n"}
	}`, srv.ID))
	entered, release := env.host.setBlockGate("--profile '*' restart")
	defer release()
	busyTask := env.enqueueAction(t, w1.ID, task.ActionRestart, "")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked restart task did not reach remote executor")
	}
	busyRec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+w1.ID+"/actions/stop", m4TestMasterKey, "")
	busyDetails := decodeAPIError(t, busyRec, http.StatusConflict, apperr.CodeWorkloadBusy)
	if busyDetails["active_task_id"] != busyTask.ID {
		t.Fatalf("WORKLOAD_BUSY details = %v, want active_task_id=%q", busyDetails, busyTask.ID)
	}
	// Parallel workload #2 deploys while workload #1 is still blocked.
	w2DeployTask := env.enqueueAction(t, w2.ID, task.ActionDeploy, "")
	env.waitTask(t, w2DeployTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, w2.ID); got.ObservedState != workload.ObservedStateRunning {
		t.Fatalf("w2 parallel deploy observed_state = %q, want running", got.ObservedState)
	}
	release()
	env.waitTask(t, busyTask.ID, task.StatusSucceeded)

	// 6. GET /logs -> returns compose logs with historical v1 env, current v2 env, ssh_secret, ssh_passphrase, master_key all redacted (SEC-01).
	env.host.mu.Lock()
	env.host.composeLogs[srv.ID+"/stackpier-web"] = fmt.Sprintf(
		"compose-log-ok-marker v1=%s q=%s v2=%s c=%s ssh=%s pass=%s mk=%s\n",
		envV1Dollar, envV1Quoted, envV2Dollar, envV2Clean, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey,
	)
	env.host.mu.Unlock()
	env.host.clearCommands()
	logContent, logLines := env.getLogs(t, w1.ID, "lines=150")
	if logLines != 150 {
		t.Fatalf("logs lines = %d, want 150", logLines)
	}
	if !strings.Contains(logContent, "compose-log-ok-marker") || !strings.Contains(logContent, task.RedactedPlaceholder) {
		t.Fatalf("unexpected compose logs content: %q", logContent)
	}
	assertNoSecrets(t, "compose logs", logContent, envV1Dollar, envV1Quoted, envV2Dollar, envV2Clean, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey)
	var sawLogsCmd bool
	for _, cmd := range env.host.commandsFor(srv.ID) {
		if strings.Contains(cmd, "sudo -n env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/engine.sock' docker compose -p 'stackpier-web' logs --tail 150 --no-color") {
			sawLogsCmd = true
		}
	}
	if !sawLogsCmd {
		t.Fatalf("expected sudo docker compose logs command, cmds=%v", env.host.commandsFor(srv.ID))
	}

	retry := env.enqueueAction(t, w1.ID, task.ActionDeploy, "")
	env.waitTask(t, retry.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, w1.ID); got.DeployedRevision != 2 || got.HasPendingChanges {
		t.Fatal("retry did not publish revision 2")
	}
	// 7. Default remove on workload #1 (empty body -> no -v, tasks.workload_id == nil, payload_json snapshot kept).
	directDelRec := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+w1.ID, m4TestMasterKey, "")
	decodeAPIError(t, directDelRec, http.StatusConflict, apperr.CodeWorkloadRemoteActive)

	env.host.clearCommands()
	rm1Task := env.enqueueAction(t, w1.ID, task.ActionRemove, "")
	rm1Done, rm1Raw := env.waitTask(t, rm1Task.ID, task.StatusSucceeded)
	assertVolumePreservingRemove := func(slug string) {
		t.Helper()
		var down, removedDir bool
		for _, cmd := range env.host.commandsFor(srv.ID) {
			if strings.Contains(cmd, "--volumes") || strings.Contains(cmd, " volume rm") || strings.Contains(cmd, " volume remove") || strings.Contains(cmd, " prune") {
				t.Fatalf("remove %s attempted volume deletion: %s", slug, cmd)
			}
			if strings.Contains(cmd, "docker compose") && strings.Contains(cmd, " down") {
				if !strings.HasPrefix(cmd, "sudo -n env ") || !strings.Contains(cmd, "-p 'stackpier-"+slug+"'") || !strings.HasSuffix(cmd, " down --remove-orphans") {
					t.Fatalf("unexpected compose down for %s: %s", slug, cmd)
				}
				down = true
			}
			if strings.Contains(cmd, "sudo -n rm -rf -- '/opt/stackpier/workloads/"+slug+"'") {
				removedDir = true
			}
		}
		if !down || !removedDir {
			t.Fatalf("remove %s: plain down=%t removed directory=%t", slug, down, removedDir)
		}
	}
	assertVolumePreservingRemove("web")
	if rm1Done.WorkloadID != nil || rm1Raw["workload_id"] != nil {
		t.Fatalf("after remove tasks.workload_id = %v, want nil", rm1Done.WorkloadID)
	}
	payload1, ok := rm1Raw["payload_json"].(map[string]any)
	legacyPayload1, okLegacy := rm1Raw["payload"].(map[string]any)
	if !ok || !okLegacy || payload1["workload_slug"] != "web" || payload1["workload_name"] != "Web Stack" || payload1["purge_volumes"] != false || legacyPayload1["purge_volumes"] != false {
		t.Fatalf("remove task payload_json=%v payload=%v, want slug=web name='Web Stack' purge_volumes=false", rm1Raw["payload_json"], rm1Raw["payload"])
	}
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+w1.ID, m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)

	// Verify GET /api/v1/tasks lists the preserved remove task record (AT-14).
	listTasksRec := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"?server_id="+srv.ID+"&limit=50", m4TestMasterKey, "")
	listedTasks, totalTasks := decodeTaskList(t, listTasksRec)
	var foundRm1 bool
	for _, item := range listedTasks {
		if item.ID == rm1Task.ID && item.WorkloadID == nil {
			foundRm1 = true
		}
	}
	if !foundRm1 || totalTasks < 1 {
		t.Fatalf("remove task %s not found in GET /api/v1/tasks (total=%d)", rm1Task.ID, totalTasks)
	}

	// 8. Even a deployed, volume-free project must reject purge before admission.
	// Also verify purge_volumes on non-remove action returns 400 VALIDATION_ERROR.
	badPurgeRec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+w2.ID+"/actions/stop", m4TestMasterKey, `{"purge_volumes":true}`)
	decodeAPIError(t, badPurgeRec, http.StatusBadRequest, apperr.CodeValidationError)

	env.host.clearCommands()
	badRemove := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+w2.ID+"/actions/remove", m4TestMasterKey, `{"purge_volumes":true}`)
	decodeAPIError(t, badRemove, http.StatusBadRequest, apperr.CodeValidationError)
	if len(env.host.commandsFor(srv.ID)) != 0 {
		t.Fatal("rejected purge contacted the host")
	}
	rm2Task := env.enqueueAction(t, w2.ID, task.ActionRemove, `{"purge_volumes": false}`)
	rm2Done, rm2Raw := env.waitTask(t, rm2Task.ID, task.StatusSucceeded)
	assertVolumePreservingRemove("cache")
	if rm2Done.WorkloadID != nil {
		t.Fatalf("w2 remove task workload_id = %v, want nil", rm2Done.WorkloadID)
	}
	payload2, ok := rm2Raw["payload_json"].(map[string]any)
	if !ok || payload2["workload_slug"] != "cache" || payload2["workload_name"] != "Cache Stack" || payload2["purge_volumes"] != false {
		t.Fatalf("w2 remove payload_json = %v, want slug=cache name='Cache Stack' purge_volumes=false", rm2Raw["payload_json"])
	}
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+w2.ID, m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)

	for _, slug := range []string{"web", "cache"} {
		for _, name := range []string{"compose.yaml", ".env"} {
			if _, ok := env.host.installedFile(srv.ID, path.Join("/opt/stackpier/workloads", slug, name)); ok {
				t.Fatal("remove retained old managed file")
			}
		}
	}
	// SEC-04 mid-deploy failure path: staging directory must STILL be cleaned up on non-root + use_sudo=true.
	wFailStage := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "fail-stage",
		"name": "Fail Stage",
		"type": "docker_compose",
		"spec_json": {"compose_yaml": "services:\n  app:\n    image: alpine:3.20\n"}
	}`, srv.ID))
	_, createdBeforeFail, cleanedBeforeFail := env.host.stageStats()
	env.host.setFailure("up -d --remove-orphans --no-build", "compose up failed "+m4TestSSHSecret)
	failStageTask := env.enqueueAction(t, wFailStage.ID, task.ActionDeploy, "")
	failStageDone, _ := env.waitTask(t, failStageTask.ID, task.StatusFailed)
	env.host.setFailure("", "")
	assertNoSecrets(t, "mid-deploy failure output", failStageDone.Output+" "+failStageDone.ErrorMessage, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey)
	if active, created, cleaned := env.host.stageStats(); active != 0 || created != createdBeforeFail+1 || cleaned != cleanedBeforeFail+1 {
		t.Fatalf("staging dir not cleaned on mid-deploy failure: active=%d created=%d (was %d) cleaned=%d (was %d)",
			active, created, createdBeforeFail, cleaned, cleanedBeforeFail)
	}

	if got := env.getWorkload(t, wFailStage.ID); got.DeployedRevision != 0 {
		t.Fatal("failed first deployment advanced revision")
	}
	patchRoot("/srv/next", 409)
	bound := srv
	bound.ManagedRoot = "/srv/next"
	if err := server.NewRepository(env.db).Update(t.Context(), bound); err == nil {
		t.Fatal("repository update bypassed bound destination")
	}
	if _, err := server.NewRepository(env.db).UpdateInTx(t.Context(), srv.ID, func(next server.Server) (server.Server, bool, error) {
		next.ID = "unbound-server"
		next.ManagedRoot = "/srv/next"
		return next, false, nil
	}); err == nil {
		t.Fatal("callback ID bypassed destination guard")
	}
	cleanup := env.enqueueAction(t, wFailStage.ID, task.ActionRemove, "")
	env.waitTask(t, cleanup.ID, task.StatusSucceeded)
	patchRoot("/srv/next", 200)
	// 9. Target server without Docker Compose -> deploy fails with error_code == DOCKER_UNAVAILABLE and zero secret leakage.
	srvNoDocker := env.createServer(t, "no-docker-host", "10.10.11.2", "root", false)
	const noDockerEnvSecret = "nodocker-env-secret-value"
	env.host.configureServer(srvNoDocker.ID, m4ServerConfig{
		dockerMode:     "docker_unavailable",
		dockerErrNoise: noDockerEnvSecret + " " + m4TestSSHSecret + " " + m4TestSSHPassphrase + " " + m4TestMasterKey,
	})
	noDockerProbed := env.probeServerOK(t, srvNoDocker.ID)
	if noDockerProbed.Capabilities.DockerCompose {
		t.Fatal("expected no-docker server to report docker_compose=false")
	}
	wNoDocker := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "nodocker",
		"name": "No Docker Stack",
		"type": "docker_compose",
		"spec_json": {"compose_yaml": "services:\n  app:\n    image: alpine:3.20\n"},
		"env_json": {"SECRET": %q}
	}`, srvNoDocker.ID, noDockerEnvSecret))
	env.host.resetUploadCount(srvNoDocker.ID)
	noDockerTask := env.enqueueAction(t, wNoDocker.ID, task.ActionDeploy, "")
	noDockerDone, _ := env.waitTask(t, noDockerTask.ID, task.StatusFailed)
	if noDockerDone.ErrorCode != apperr.CodeDockerUnavailable {
		t.Fatalf("no-docker deploy error_code = %q, want %q (msg=%q)", noDockerDone.ErrorCode, apperr.CodeDockerUnavailable, noDockerDone.ErrorMessage)
	}
	assertNoSecrets(t, "DOCKER_UNAVAILABLE task", noDockerDone.Output+" "+noDockerDone.ErrorMessage, noDockerEnvSecret, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey)
	if env.host.uploadCountFor(srvNoDocker.ID) != 0 {
		t.Fatalf("expected 0 uploads on DOCKER_UNAVAILABLE, got %d", env.host.uploadCountFor(srvNoDocker.ID))
	}
	var noDockerTouched int
	if err := env.db.QueryRow(`SELECT remote_touched FROM workloads WHERE id=?`, wNoDocker.ID).Scan(&noDockerTouched); err != nil || noDockerTouched != 0 {
		t.Fatalf("DOCKER_UNAVAILABLE remote_touched=%d err=%v, want 0", noDockerTouched, err)
	}
	if delRec := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+wNoDocker.ID, m4TestMasterKey, ""); delRec.Code != http.StatusOK {
		t.Fatalf("DELETE untouched DOCKER_UNAVAILABLE draft = %d %s, want 200", delRec.Code, delRec.Body.String())
	}

	// SEC-01: runtime log buffer must never contain any secret or wrong bearer token.
	assertNoSecrets(
		t,
		"runtime logs",
		env.logs.String(),
		m4TestMasterKey,
		m4TestSSHSecret,
		m4TestSSHPassphrase,
		envV1Dollar,
		envV1Quoted,
		envV2Dollar,
		envV2Clean,
		noDockerEnvSecret,
		"wrong-bearer-token-at11",
	)
}

func assertM4Calendars(t *testing.T, content string, commands []string, want ...string) {
	t.Helper()
	var installed, validated []string
	for _, line := range strings.Split(content, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "OnCalendar="); ok {
			installed = append(installed, value)
		}
	}
	for _, cmd := range commands {
		if _, args, ok := strings.Cut(cmd, "systemd-analyze calendar "); ok {
			validated = append(validated, args)
		}
	}
	var wantArgs []string
	for _, value := range want {
		wantArgs = append(wantArgs, "-- '"+value+"'")
	}
	if !slices.Equal(installed, want) || !slices.Equal(validated, wantArgs) {
		t.Fatalf("OnCalendar=%q, validation arguments=%q, want %q and %q", installed, validated, want, wantArgs)
	}
}

// TestAT12_SystemdTimerLifecycle verifies AT-12, AT-14, SEC-01, SEC-03, SEC-04,
// and review focus points #3 (dom+dow cron expansion), #4 (trigger keeps enabled),
// and #5 (remote systemd-analyze calendar failure leaves remote untouched so DELETE succeeds).
func TestAT12_SystemdTimerLifecycle(t *testing.T) {
	env := setupM4APIEnv(t)

	srv := env.createServer(t, "timer-host", "10.10.12.1", "ops", true)
	env.host.configureServer(srv.ID, m4ServerConfig{
		dockerMode:         "root",
		systemdNonRootSudo: true,
	})
	env.host.mu.Lock()
	env.host.invalidCalendars["not-a-valid-calendar"] = true
	env.host.mu.Unlock()

	probed := env.probeServerOK(t, srv.ID)
	if probed.Status != server.StatusOnline || !probed.Capabilities.Systemd {
		t.Fatalf("probed timer server = {status:%q caps:%+v}", probed.Status, probed.Capabilities)
	}

	// 1. Invalid 5-field Cron rejected at creation time with 400 VALIDATION_ERROR and 0 remote commands.
	callsBefore := env.host.execCount()
	for _, badCron := range []string{"60 * * * *", "* * * *", "0 0 32 * *", "0 24 * * *"} {
		rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, m4TestMasterKey, fmt.Sprintf(`{
			"server_id": %q,
			"slug": "bad-cron",
			"name": "Bad Cron",
			"type": "systemd_timer",
			"spec_json": {
				"exec_start": "/bin/true",
				"schedule_type": "cron",
				"schedule": %q
			}
		}`, srv.ID, badCron))
		decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
	}
	if env.host.execCount() != callsBefore {
		t.Fatalf("invalid cron triggered remote commands: before=%d after=%d", callsBefore, env.host.execCount())
	}

	// 2. Review Focus #5: Valid OnCalendar syntax locally, rejected by remote `systemd-analyze calendar`.
	// Must fail deploy with VALIDATION_ERROR, upload 0 files, create 0 staging dirs, leave remote_touched=0,
	// and allow direct synchronous DELETE without ?force_local=true.
	badCalDraft := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "bad-cal",
		"name": "Bad Calendar",
		"type": "systemd_timer",
		"spec_json": {
			"exec_start": "/bin/true",
			"schedule_type": "on_calendar",
			"schedule": "not-a-valid-calendar"
		}
	}`, srv.ID))
	env.host.clearCommands()
	env.host.resetUploadCount(srv.ID)
	_, createdBeforeBadCal, _ := env.host.stageStats()

	badCalTask := env.enqueueAction(t, badCalDraft.ID, task.ActionDeploy, "")
	badCalDone, _ := env.waitTask(t, badCalTask.ID, task.StatusFailed)
	if badCalDone.ErrorCode != apperr.CodeValidationError {
		t.Fatalf("invalid remote calendar error_code = %q, want %q (msg=%q)", badCalDone.ErrorCode, apperr.CodeValidationError, badCalDone.ErrorMessage)
	}
	if env.host.uploadCountFor(srv.ID) != 0 {
		t.Fatalf("remote calendar failure uploaded %d files, want 0", env.host.uploadCountFor(srv.ID))
	}
	if active, created, _ := env.host.stageStats(); active != 0 || created != createdBeforeBadCal {
		t.Fatalf("remote calendar failure created staging dir: active=%d created=%d (was %d)", active, created, createdBeforeBadCal)
	}
	var sawAnalyzeBad bool
	for _, cmd := range env.host.commandsFor(srv.ID) {
		if strings.Contains(cmd, "systemd-analyze calendar") && strings.Contains(cmd, "not-a-valid-calendar") {
			sawAnalyzeBad = true
		}
		for _, forbidden := range []string{"mkdir ", "install ", "mv -Tf", "daemon-reload", "enable --now", "disable --now"} {
			if strings.Contains(cmd, forbidden) {
				t.Fatalf("remote calendar failure unexpectedly executed mutating command %q: %s", forbidden, cmd)
			}
		}
	}
	if !sawAnalyzeBad {
		t.Fatalf("expected systemd-analyze calendar call for bad-cal, cmds=%v", env.host.commandsFor(srv.ID))
	}
	var deployedRev, remoteTouched int
	if err := env.db.QueryRow(`SELECT deployed_revision, remote_touched FROM workloads WHERE id=?`, badCalDraft.ID).Scan(&deployedRev, &remoteTouched); err != nil {
		t.Fatalf("query bad-cal row: %v", err)
	}
	if deployedRev != 0 || remoteTouched != 0 {
		t.Fatalf("bad-cal row = {deployed_revision:%d remote_touched:%d}, want {0 0}", deployedRev, remoteTouched)
	}
	// Direct DELETE WITHOUT ?force_local=true must return 200 {"data":{"deleted":true}}.
	delDraftRec := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+badCalDraft.ID, m4TestMasterKey, "")
	if delDraftRec.Code != http.StatusOK {
		t.Fatalf("DELETE bad-cal draft = %d %s, want 200", delDraftRec.Code, delDraftRec.Body.String())
	}
	var delResp struct {
		Data struct {
			Deleted bool `json:"deleted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(delDraftRec.Body.Bytes(), &delResp); err != nil || !delResp.Data.Deleted {
		t.Fatalf("DELETE bad-cal body = %s, want {\"data\":{\"deleted\":true}}", delDraftRec.Body.String())
	}
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+badCalDraft.ID, m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)

	// 3. Valid native OnCalendar + CRLF script_content WITHOUT shebang -> /bin/sh <workload_dir>/run.sh, Type=oneshot, EnvironmentFile, staging cleanup.
	const (
		timerEnvV1 = "timer-secret-v1-alpha"
		timerEnvV2 = "timer-secret-v2-beta"
	)
	backupTimer := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "backup",
		"name": "Nightly Backup",
		"type": "systemd_timer",
		"spec_json": {
			"script_content": "echo backup start\r\necho backup done\r\n",
			"schedule_type": "on_calendar",
			"schedule": "*-*-* 03:00:00",
			"persistent": true
		},
		"env_json": {"BACKUP_TOKEN": %q}
	}`, srv.ID, timerEnvV1))
	if backupTimer.DesiredState != workload.DesiredStateEnabled {
		t.Fatalf("default timer desired_state = %q, want enabled", backupTimer.DesiredState)
	}

	env.host.clearCommands()
	backupDeployTask := env.enqueueAction(t, backupTimer.ID, task.ActionDeploy, "")
	env.waitTask(t, backupDeployTask.ID, task.StatusSucceeded)

	backupGot := env.getWorkload(t, backupTimer.ID)
	if backupGot.DeployedRevision != 1 || backupGot.ObservedState != workload.ObservedStateEnabled || backupGot.HasPendingChanges {
		t.Fatalf("backup timer after deploy = %+v, want rev=1 state=enabled pending=false", backupGot)
	}

	runSh, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/backup/run.sh")
	if !ok || runSh.Mode != "0755" || strings.Contains(runSh.Content, "\r") || runSh.Content != "echo backup start\necho backup done\n" {
		t.Fatalf("installed run.sh = {ok:%t mode:%q content:%q}", ok, runSh.Mode, runSh.Content)
	}
	timerEnvFile, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/backup/.env")
	if !ok || timerEnvFile.Mode != "0600" || !strings.Contains(timerEnvFile.Content, timerEnvV1) {
		t.Fatalf("installed timer .env = {ok:%t mode:%q content:%q}", ok, timerEnvFile.Mode, timerEnvFile.Content)
	}
	svcUnit, ok := env.host.installedFile(srv.ID, "/etc/systemd/system/stackpier-backup.service")
	if !ok || svcUnit.Mode != "0644" {
		t.Fatalf("installed backup .service = {ok:%t mode:%q}", ok, svcUnit.Mode)
	}
	for _, wantLine := range []string{
		"Type=oneshot",
		"EnvironmentFile=/opt/stackpier/workloads/backup/.env",
		"ExecStart=/bin/sh /opt/stackpier/workloads/backup/run.sh",
	} {
		if !strings.Contains(svcUnit.Content, wantLine) {
			t.Fatalf("backup .service missing %q:\n%s", wantLine, svcUnit.Content)
		}
	}
	if strings.Contains(svcUnit.Content, timerEnvV1) {
		t.Fatalf("backup .service leaked env plaintext:\n%s", svcUnit.Content)
	}

	tmrUnit, ok := env.host.installedFile(srv.ID, "/etc/systemd/system/stackpier-backup.timer")
	if !ok || tmrUnit.Mode != "0644" {
		t.Fatalf("installed backup .timer = {ok:%t mode:%q}", ok, tmrUnit.Mode)
	}
	assertM4Calendars(t, tmrUnit.Content, env.host.commandsFor(srv.ID), "*-*-* 03:00:00")
	for _, wantLine := range []string{
		"Persistent=true",
		"Unit=stackpier-backup.service",
		"WantedBy=timers.target",
	} {
		if !strings.Contains(tmrUnit.Content, wantLine) {
			t.Fatalf("backup .timer missing %q:\n%s", wantLine, tmrUnit.Content)
		}
	}

	var sawEnableNow, sawCalendarOK bool
	idxCalendar, idxStage := -1, -1
	for i, cmd := range env.host.commandsFor(srv.ID) {
		assertNoSecrets(t, "timer deploy command", cmd, timerEnvV1)
		if strings.Contains(cmd, "systemd-analyze calendar -- '*-*-* 03:00:00'") {
			sawCalendarOK = true
			idxCalendar = i
		}
		if strings.Contains(cmd, "mkdir -m 0700") && strings.Contains(cmd, "/tmp/stackpier-stage-") {
			idxStage = i
		}
		if strings.Contains(cmd, "sudo -n systemctl enable --now -- 'stackpier-backup.timer'") {
			sawEnableNow = true
		}
	}
	if !sawCalendarOK || !sawEnableNow || idxCalendar < 0 || idxStage < 0 || idxCalendar >= idxStage {
		t.Fatalf("timer deploy command sequence invalid: calendar=%t(%d) stage=%d enableNow=%t cmds=%v",
			sawCalendarOK, idxCalendar, idxStage, sawEnableNow, env.host.commandsFor(srv.ID))
	}
	if active, created, cleaned := env.host.stageStats(); active != 0 || created == 0 || cleaned != created {
		t.Fatalf("staging dir cleanup mismatch after timer deploy: active=%d created=%d cleaned=%d", active, created, cleaned)
	}

	// 4. Review Focus #3: Valid 5-field Cron with BOTH dom AND dow non-* expands into TWO OnCalendar= lines.
	const cronEnvSecret = "cron-report-secret-value"
	reportTimer := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "report",
		"name": "Report Cron",
		"type": "systemd_timer",
		"spec_json": {
			"script_content": "#!/usr/bin/env bash\r\necho report\r\n",
			"schedule_type": "cron",
			"schedule": "30 2 15 * 1-5",
			"persistent": false
		},
		"env_json": {"REPORT_KEY": %q}
	}`, srv.ID, cronEnvSecret))
	env.host.clearCommands()
	reportDeployTask := env.enqueueAction(t, reportTimer.ID, task.ActionDeploy, "")
	env.waitTask(t, reportDeployTask.ID, task.StatusSucceeded)

	if got := env.getWorkload(t, reportTimer.ID); got.ObservedState != workload.ObservedStateEnabled || got.DeployedRevision != 1 {
		t.Fatalf("report cron timer after deploy = %+v", got)
	}
	reportScript, ok := env.host.installedFile(srv.ID, "/opt/stackpier/workloads/report/run.sh")
	if !ok || reportScript.Mode != "0755" || strings.Contains(reportScript.Content, "\r") || reportScript.Content != "#!/usr/bin/env bash\necho report\n" {
		t.Fatalf("installed report run.sh = {ok:%t mode:%q content:%q}", ok, reportScript.Mode, reportScript.Content)
	}
	reportSvc, ok := env.host.installedFile(srv.ID, "/etc/systemd/system/stackpier-report.service")
	if !ok || !strings.Contains(reportSvc.Content, "Type=oneshot") || !strings.Contains(reportSvc.Content, "ExecStart=/opt/stackpier/workloads/report/run.sh\n") || strings.Contains(reportSvc.Content, cronEnvSecret) {
		t.Fatalf("installed report .service mismatch:\n%s", reportSvc.Content)
	}
	reportTmr, ok := env.host.installedFile(srv.ID, "/etc/systemd/system/stackpier-report.timer")
	if !ok {
		t.Fatal("missing installed report .timer")
	}
	const (
		wantCronCal1 = "*-*-15 02:30:00"
		wantCronCal2 = "Mon,Tue,Wed,Thu,Fri *-*-* 02:30:00"
	)
	for _, wantLine := range []string{
		"Persistent=false",
		"Unit=stackpier-report.service",
	} {
		if !strings.Contains(reportTmr.Content, wantLine) {
			t.Fatalf("report .timer missing %q:\n%s", wantLine, reportTmr.Content)
		}
	}
	assertM4Calendars(t, reportTmr.Content, env.host.commandsFor(srv.ID), wantCronCal1, wantCronCal2)

	// Review Focus #5 (deployed timer path): patching an already-deployed timer to an invalid
	// OnCalendar and redeploying fails with VALIDATION_ERROR without mutating remote, keeps
	// deployed_revision=1, and refreshes observed_state back to "enabled" (never stuck at "unknown").
	badPatchRec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+reportTimer.ID, m4TestMasterKey, `{
		"spec_json": {
			"exec_start": "/bin/true",
			"schedule_type": "on_calendar",
			"schedule": "not-a-valid-calendar"
		}
	}`)
	decodeWorkloadData(t, badPatchRec, http.StatusOK)
	env.host.clearCommands()
	env.host.resetUploadCount(srv.ID)
	_, createdBeforeBadRedeploy, _ := env.host.stageStats()
	badRedeployTask := env.enqueueAction(t, reportTimer.ID, task.ActionDeploy, "")
	badRedeployDone, _ := env.waitTask(t, badRedeployTask.ID, task.StatusFailed)
	if badRedeployDone.ErrorCode != apperr.CodeValidationError {
		t.Fatalf("deployed invalid calendar error_code = %q, want %q", badRedeployDone.ErrorCode, apperr.CodeValidationError)
	}
	if env.host.uploadCountFor(srv.ID) != 0 {
		t.Fatalf("deployed invalid calendar uploaded %d files, want 0", env.host.uploadCountFor(srv.ID))
	}
	if _, createdNow, _ := env.host.stageStats(); createdNow != createdBeforeBadRedeploy {
		t.Fatalf("deployed invalid calendar created staging dir: before=%d after=%d", createdBeforeBadRedeploy, createdNow)
	}
	reportAfterBadRedeploy := env.getWorkload(t, reportTimer.ID)
	if reportAfterBadRedeploy.DeployedRevision != 1 || reportAfterBadRedeploy.ConfigRevision != 2 || !reportAfterBadRedeploy.HasPendingChanges || reportAfterBadRedeploy.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("report timer after invalid calendar redeploy = {cfg:%d dep:%d pending:%t state:%q}, want {2 1 true enabled}",
			reportAfterBadRedeploy.ConfigRevision, reportAfterBadRedeploy.DeployedRevision, reportAfterBadRedeploy.HasPendingChanges, reportAfterBadRedeploy.ObservedState)
	}

	// Rotate env on backup timer via PATCH so logs check covers BOTH historical v1 and current v2 secrets.
	patchBackupRec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+backupTimer.ID, m4TestMasterKey, fmt.Sprintf(`{
		"env_json": {"BACKUP_TOKEN": %q}
	}`, timerEnvV2))
	patchedBackup := decodeWorkloadData(t, patchBackupRec, http.StatusOK)
	if patchedBackup.ConfigRevision != 2 || patchedBackup.DeployedRevision != 1 || !patchedBackup.HasPendingChanges {
		t.Fatalf("patched backup timer = {cfg:%d dep:%d pending:%t}", patchedBackup.ConfigRevision, patchedBackup.DeployedRevision, patchedBackup.HasPendingChanges)
	}

	// 5. stop -> disabled, start -> enabled, trigger -> starts .service & preserves enabled (Review Focus #4), restart -> 400 VALIDATION_ERROR.
	env.host.clearCommands()
	stopTask := env.enqueueAction(t, backupTimer.ID, task.ActionStop, "")
	env.waitTask(t, stopTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, backupTimer.ID); got.ObservedState != workload.ObservedStateDisabled {
		t.Fatalf("after timer stop observed_state = %q, want disabled", got.ObservedState)
	}

	startTask := env.enqueueAction(t, backupTimer.ID, task.ActionStart, "")
	env.waitTask(t, startTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, backupTimer.ID); got.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("after timer start observed_state = %q, want enabled", got.ObservedState)
	}

	env.host.clearCommands()
	triggerTask := env.enqueueAction(t, backupTimer.ID, task.ActionTrigger, "")
	env.waitTask(t, triggerTask.ID, task.StatusSucceeded)
	if got := env.getWorkload(t, backupTimer.ID); got.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("after timer trigger observed_state = %q, want enabled", got.ObservedState)
	}
	var sawTriggerServiceStart, sawTriggerTimerShow bool
	for _, cmd := range env.host.commandsFor(srv.ID) {
		if strings.Contains(cmd, "sudo -n systemctl start -- 'stackpier-backup.service'") {
			sawTriggerServiceStart = true
		}
		if strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-backup.timer'") {
			sawTriggerTimerShow = true
		}
	}
	if !sawTriggerServiceStart || !sawTriggerTimerShow {
		t.Fatalf("trigger commands incomplete: startSvc=%t showTimer=%t cmds=%v", sawTriggerServiceStart, sawTriggerTimerShow, env.host.commandsFor(srv.ID))
	}

	restartRec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+backupTimer.ID+"/actions/restart", m4TestMasterKey, "")
	decodeAPIError(t, restartRec, http.StatusBadRequest, apperr.CodeValidationError)

	// 6. GET /logs -> reads journalctl -u stackpier-backup.service and redacts all secrets (SEC-01).
	env.host.mu.Lock()
	env.host.journalLogs[srv.ID+"/stackpier-backup.service"] = fmt.Sprintf(
		"timer-journal-ok v1=%s v2=%s ssh=%s pass=%s mk=%s\n",
		timerEnvV1, timerEnvV2, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey,
	)
	env.host.mu.Unlock()
	env.host.clearCommands()
	timerLogs, timerLogLines := env.getLogs(t, backupTimer.ID, "lines=120")
	if timerLogLines != 120 {
		t.Fatalf("timer logs lines = %d, want 120", timerLogLines)
	}
	if !strings.Contains(timerLogs, "timer-journal-ok") || !strings.Contains(timerLogs, task.RedactedPlaceholder) {
		t.Fatalf("unexpected timer logs content: %q", timerLogs)
	}
	assertNoSecrets(t, "timer logs", timerLogs, timerEnvV1, timerEnvV2, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey)
	var sawJournalCmd bool
	for _, cmd := range env.host.commandsFor(srv.ID) {
		if strings.Contains(cmd, "journalctl -u 'stackpier-backup.service' -n 120 --no-pager") {
			sawJournalCmd = true
		}
	}
	if !sawJournalCmd {
		t.Fatalf("expected journalctl -u stackpier-backup.service command, cmds=%v", env.host.commandsFor(srv.ID))
	}

	// 7. remove cleans up .timer, .service, and <workload_dir>, deletes workload record, and retains task snapshot.
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+backupTimer.ID, m4TestMasterKey, ""), http.StatusConflict, apperr.CodeWorkloadRemoteActive)

	// A dependency mentioned in the stop diagnostic is missing, not the service itself.
	env.host.setFailure("systemctl stop -- 'stackpier-backup.service'", "Failed to stop service: No such file or directory")
	failedRemove, _ := env.waitTask(t, env.enqueueAction(t, backupTimer.ID, task.ActionRemove, "").ID, task.StatusFailed)
	if failedRemove.ErrorCode != apperr.CodeInternalError {
		t.Fatalf("stop failure returned %q, want INTERNAL_ERROR", failedRemove.ErrorCode)
	}
	if got := env.getWorkload(t, backupTimer.ID); got.DeployedRevision != 1 {
		t.Fatalf("failed remove changed deployed revision to %d", got.DeployedRevision)
	}
	for _, p := range []string{"/etc/systemd/system/stackpier-backup.service", "/etc/systemd/system/stackpier-backup.timer", "/opt/stackpier/workloads/backup/run.sh"} {
		if _, ok := env.host.installedFile(srv.ID, p); !ok {
			t.Fatalf("failed remove discarded %s", p)
		}
	}
	env.host.setFailure("", "")
	env.host.clearCommands()
	rmTask := env.enqueueAction(t, backupTimer.ID, task.ActionRemove, "")
	rmDone, rmRaw := env.waitTask(t, rmTask.ID, task.StatusSucceeded)
	var sawDisableTimer, sawStopSvc, sawRmUnits, sawReload, sawRmDir bool
	for _, cmd := range env.host.commandsFor(srv.ID) {
		if strings.Contains(cmd, "systemctl disable --now -- 'stackpier-backup.timer'") {
			sawDisableTimer = true
		}
		if strings.Contains(cmd, "systemctl stop -- 'stackpier-backup.service'") {
			sawStopSvc = true
		}
		if strings.Contains(cmd, "rm -f -- '/etc/systemd/system/stackpier-backup.timer' '/etc/systemd/system/stackpier-backup.service'") {
			sawRmUnits = true
		}
		if strings.Contains(cmd, "systemctl daemon-reload") {
			sawReload = true
		}
		if strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/backup'") {
			sawRmDir = true
		}
	}
	if !sawDisableTimer || !sawStopSvc || !sawRmUnits || !sawReload || !sawRmDir {
		t.Fatalf("timer remove commands incomplete: disable=%t stopSvc=%t rmUnits=%t reload=%t rmDir=%t cmds=%v",
			sawDisableTimer, sawStopSvc, sawRmUnits, sawReload, sawRmDir, env.host.commandsFor(srv.ID))
	}
	if rmDone.WorkloadID != nil || rmRaw["workload_id"] != nil {
		t.Fatalf("timer remove task workload_id = %v, want nil", rmDone.WorkloadID)
	}
	rmPayload, ok := rmRaw["payload_json"].(map[string]any)
	if !ok || rmPayload["workload_slug"] != "backup" || rmPayload["workload_name"] != "Nightly Backup" {
		t.Fatalf("timer remove payload_json = %v, want slug=backup name='Nightly Backup'", rmRaw["payload_json"])
	}
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+backupTimer.ID, m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)
	for _, removedPath := range []string{
		"/etc/systemd/system/stackpier-backup.timer",
		"/etc/systemd/system/stackpier-backup.service",
		"/opt/stackpier/workloads/backup/run.sh",
		"/opt/stackpier/workloads/backup/.env",
	} {
		if _, exists := env.host.installedFile(srv.ID, removedPath); exists {
			t.Fatalf("expected %s to be removed from remote host", removedPath)
		}
	}

	if active, created, cleaned := env.host.stageStats(); active != 0 || created == 0 || cleaned != created {
		t.Fatalf("timer staging dirs leaked: active=%d created=%d cleaned=%d", active, created, cleaned)
	}
	assertNoSecrets(t, "timer runtime logs", env.logs.String(), m4TestMasterKey, m4TestSSHSecret, m4TestSSHPassphrase, timerEnvV1, timerEnvV2, cronEnvSecret)
}

func TestMountedWorkloadRemoveRetry(t *testing.T) {
	e := setupM4APIEnv(t)
	s := e.createServer(t, "remove-host", "192.0.2.7", "root", false)
	e.probeServerOK(t, s.ID)
	art := e.uploadArtifact(t, "fixture binary")
	for _, tc := range []struct{ kind, spec string }{
		{"binary", fmt.Sprintf(`{"artifact_id":%q}`, art.ID)},
		{"systemd_service", `{"exec_start":"/bin/true"}`},
		{"systemd_timer", `{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"hourly"}`},
		{"docker_compose", `{"compose_yaml":"services: {app: {image: example}}"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			slug := strings.ReplaceAll(tc.kind, "_", "-")
			w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":%q,"name":%q,"type":%q,"spec_json":%s}`, s.ID, slug, slug, tc.kind, tc.spec))
			e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, task.StatusSucceeded)
			e.host.clearCommands()
			e.host.setFailure("/proc/self/mountinfo", "mount detected")
			t.Cleanup(func() { e.host.setFailure("", "") })
			failed, _ := e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionRemove, "").ID, task.StatusFailed)
			if failed.ErrorCode != apperr.CodeValidationError || e.getWorkload(t, w.ID).DeployedRevision != 1 {
				t.Fatalf("expected mount validation failure with deployed revision retained, got %q", failed.ErrorCode)
			}
			for _, cmd := range e.host.commandsFor(s.ID) {
				for _, mutation := range []string{"systemctl disable", "systemctl stop", "daemon-reload", "rm -", "mkdir ", " down"} {
					if strings.Contains(cmd, mutation) {
						t.Fatalf("remove issued %q before confirming mount safety", mutation)
					}
				}
			}
			// The next attempt starts clear. Make a mount appear during teardown.
			e.host.setFailure("", "")
			step := "systemctl daemon-reload"
			if tc.kind == "docker_compose" {
				step = " down --remove-orphans"
			}
			entered, release := e.host.setBlockGate(step)
			defer release()
			retry := e.enqueueAction(t, w.ID, task.ActionRemove, "")
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("remove did not reach teardown")
			}
			e.host.setFailure("/proc/self/mountinfo", "mount detected after teardown")
			release()
			failed, _ = e.waitTask(t, retry.ID, task.StatusFailed)
			if failed.ErrorCode != apperr.CodeValidationError || e.getWorkload(t, w.ID).DeployedRevision != 1 {
				t.Fatalf("recheck failed to preserve workload: %q", failed.ErrorCode)
			}
			if _, ok := e.host.installedFile(s.ID, "/opt/stackpier/workloads/"+slug+"/.env"); !ok {
				t.Fatal("failed remove discarded the deployed environment")
			}
			e.host.setFailure("", "")
			e.host.clearCommands()
			e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionRemove, "").ID, task.StatusSucceeded)
			if tc.kind == "docker_compose" && !strings.Contains(strings.Join(e.host.commandsFor(s.ID), "\n"), " down --remove-orphans") {
				t.Fatal("retry lost the existing Compose configuration")
			}
			decodeAPIError(t, doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+w.ID, m4TestMasterKey, ""), http.StatusNotFound, apperr.CodeNotFound)
		})
	}
}

func TestUnboundComposeOwnership(t *testing.T) {
	for _, fixture := range []string{"legacy deployed", "legacy touched", "draft directory", "draft resources"} {
		t.Run(fixture, func(t *testing.T) {
			e := setupM4APIEnv(t)
			s := e.createServer(t, "legacy", "192.0.2.7", "root", false)
			e.probeServerOK(t, s.ID)
			w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"legacy","name":"Legacy","type":"docker_compose","spec_json":{"compose_yaml":"services: {app: {image: example}}"}}`, s.ID))
			switch fixture {
			case "legacy deployed", "legacy touched":
				if _, err := e.db.Exec(`UPDATE workloads SET deployed_revision=?,remote_touched=1 WHERE id=?`, map[bool]int{true: 1}[fixture == "legacy deployed"], w.ID); err != nil {
					t.Fatal(err)
				}
			case "draft directory":
				e.host.setFailure("test ! -e", "directory exists")
				e.host.setDirResiduals("/opt/stackpier/workloads/legacy/compose.yaml")
			case "draft resources":
				e.host.setFailure("docker container ls", "cannot confirm inventory")
			}
			for _, act := range []string{task.ActionDeploy, task.ActionRemove} {
				e.waitTask(t, e.enqueueAction(t, w.ID, act, "").ID, task.StatusFailed)
			}
			var engine string
			if err := e.db.QueryRow(`SELECT compose_engine_id FROM workloads WHERE id=?`, w.ID).Scan(&engine); err != nil || engine != "" {
				t.Fatalf("unexpected ownership: engine=%q err=%v", engine, err)
			}
		})
	}
}

func TestComposeEngineOwnership(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			e := setupM4APIEnv(t)
			s := e.createServer(t, "engine-host", "192.0.2.88", "root", false)
			e.probeServerOK(t, s.ID)
			w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"demo","name":"Demo","type":"docker_compose","spec_json":{"compose_yaml":"services: {app: {image: example}}"}}`, s.ID))
			want := task.StatusSucceeded
			if partial {
				e.host.setFailure("up -d", "fixture failure")
				want = task.StatusFailed
			}
			e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, want)
			e.host.setFailure("", "")
			for _, cfg := range []m4ServerConfig{{socket: "other-"}, {engineID: "-replacement"}} {
				e.host.configureServer(s.ID, cfg)
				if _, err := e.runtime.Operations.Sync(t.Context(), w.ID); err == nil {
					t.Error("sync accepted changed Engine")
				}
				if _, err := e.runtime.Operations.Logs(t.Context(), w.ID, 10); err == nil {
					t.Error("logs accepted changed Engine")
				}
				acts := []string{task.ActionDeploy, task.ActionRemove}
				if !partial {
					acts = append(acts, task.ActionStart)
				}
				for _, a := range acts {
					e.waitTask(t, e.enqueueAction(t, w.ID, a, "").ID, task.StatusFailed)
				}
			}
			e.host.configureServer(s.ID, m4ServerConfig{})
			e.waitTask(t, e.enqueueAction(t, w.ID, task.ActionRemove, "").ID, task.StatusSucceeded)
		})
	}
}

// TestAT13_AllWorkloadTypesSyncAndOffline verifies AT-13 across all four workload types
// (binary, systemd_service, docker_compose, systemd_timer) on the same server, covering
// single-workload POST /sync, batch runtime.Operations.Refresh, natural offline transition
// via failing POST /servers/{id}/probe (0 SSH calls while offline), and online recovery.
func TestAT13_AllWorkloadTypesSyncAndOffline(t *testing.T) {
	env := setupM4APIEnv(t)

	srv := env.createServer(t, "all-four-host", "10.10.13.1", "root", false)
	env.host.configureServer(srv.ID, m4ServerConfig{dockerMode: "root"})
	probed := env.probeServerOK(t, srv.ID)
	if probed.Status != server.StatusOnline || !probed.Capabilities.Systemd || !probed.Capabilities.DockerCompose {
		t.Fatalf("probed server = {status:%q caps:%+v}", probed.Status, probed.Capabilities)
	}

	art := env.uploadArtifact(t, "#!/bin/sh\necho binary-artifact-v1\n")

	// Deploy all 4 workload types on the same server.
	wBinary := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "bin-app",
		"name": "Binary App",
		"type": "binary",
		"spec_json": {"artifact_id": %q, "args": ["--serve"]}
	}`, srv.ID, art.ID))
	wService := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "svc-app",
		"name": "Service App",
		"type": "systemd_service",
		"spec_json": {"exec_start": "/usr/bin/env"}
	}`, srv.ID))
	wCompose := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "cmp-app",
		"name": "Compose App",
		"type": "docker_compose",
		"spec_json": {"compose_yaml": "services:\n  app:\n    image: nginx:alpine\n"}
	}`, srv.ID))
	wTimer := env.createWorkload(t, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "tmr-app",
		"name": "Timer App",
		"type": "systemd_timer",
		"spec_json": {"exec_start": "/bin/true", "schedule_type": "on_calendar", "schedule": "hourly"}
	}`, srv.ID))

	allIDs := []string{wBinary.ID, wService.ID, wCompose.ID, wTimer.ID}
	for _, id := range allIDs {
		dt := env.enqueueAction(t, id, task.ActionDeploy, "")
		env.waitTask(t, dt.ID, task.StatusSucceeded)
	}

	initialWant := map[string]string{
		wBinary.ID:  workload.ObservedStateRunning,
		wService.ID: workload.ObservedStateRunning,
		wCompose.ID: workload.ObservedStateRunning,
		wTimer.ID:   workload.ObservedStateEnabled,
	}
	for id, want := range initialWant {
		got := env.getWorkload(t, id)
		if got.ObservedState != want || got.LastSyncedAt == nil {
			t.Fatalf("initial deployed %s (%s) = {state:%q last_synced_at:%v}, want %q", id, got.Type, got.ObservedState, got.LastSyncedAt, want)
		}
		assertWorkloadShanghaiRFC3339(t, "initial last_synced_at", *got.LastSyncedAt)
	}

	backdateLastSyncedAt := func(ts string) {
		t.Helper()
		if _, err := env.db.Exec(`UPDATE workloads SET last_synced_at = ? WHERE server_id = ?`, ts, srv.ID); err != nil {
			t.Fatalf("backdate last_synced_at failed: %v", err)
		}
	}

	// 1. Drift #1 -> single-workload POST /api/v1/workloads/{id}/sync updates all 4 observed_state and last_synced_at.
	const staleTS1 = "2026-01-01T00:00:00+08:00"
	backdateLastSyncedAt(staleTS1)
	env.host.mu.Lock()
	env.host.serviceState[srv.ID+"/stackpier-bin-app.service"] = "inactive"
	env.host.serviceState[srv.ID+"/stackpier-svc-app.service"] = "failed"
	env.host.composeState[srv.ID+"/stackpier-cmp-app"] = "failed"
	env.host.timerState[srv.ID+"/stackpier-tmr-app.timer"] = "inactive"
	env.host.mu.Unlock()

	drift1Want := map[string]string{
		wBinary.ID:  workload.ObservedStateStopped,
		wService.ID: workload.ObservedStateFailed,
		wCompose.ID: workload.ObservedStateFailed,
		wTimer.ID:   workload.ObservedStateDisabled,
	}
	for _, id := range allIDs {
		rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+id+"/sync", m4TestMasterKey, "")
		synced := decodeWorkloadData(t, rec, http.StatusOK)
		if synced.ObservedState != drift1Want[id] {
			t.Fatalf("single sync %s (%s) observed_state = %q, want %q", id, synced.Type, synced.ObservedState, drift1Want[id])
		}
		if synced.LastSyncedAt == nil || *synced.LastSyncedAt == staleTS1 {
			t.Fatalf("single sync %s did not refresh last_synced_at: got %v", id, synced.LastSyncedAt)
		}
		assertWorkloadShanghaiRFC3339(t, "single sync last_synced_at", *synced.LastSyncedAt)
		var state, timestamp string
		if err := env.db.QueryRow(`SELECT observed_state, last_synced_at FROM workloads WHERE id=?`, id).Scan(&state, &timestamp); err != nil {
			t.Fatal(err)
		}
		if synced.ID != id || state != synced.ObservedState || timestamp != *synced.LastSyncedAt {
			t.Fatalf("single sync %s: SQLite (%q, %q), response %s (%q, %q)", id, state, timestamp, synced.ID, synced.ObservedState, *synced.LastSyncedAt)
		}
	}

	// 2. Drift #2 -> batch runtime.Operations.Refresh(ctx) updates all 4 observed_state and last_synced_at.
	const staleTS2 = "2026-01-02T00:00:00+08:00"
	backdateLastSyncedAt(staleTS2)
	env.host.mu.Lock()
	env.host.serviceState[srv.ID+"/stackpier-bin-app.service"] = "failed"
	env.host.serviceState[srv.ID+"/stackpier-svc-app.service"] = "active"
	env.host.composeState[srv.ID+"/stackpier-cmp-app"] = "stopped"
	env.host.timerState[srv.ID+"/stackpier-tmr-app.timer"] = "active"
	env.host.mu.Unlock()

	env.runtime.Operations.Refresh(context.Background())

	drift2Want := map[string]string{
		wBinary.ID:  workload.ObservedStateFailed,
		wService.ID: workload.ObservedStateRunning,
		wCompose.ID: workload.ObservedStateStopped,
		wTimer.ID:   workload.ObservedStateEnabled,
	}
	listAfterRefresh, totalAfterRefresh := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?server_id="+srv.ID, m4TestMasterKey, ""))
	assertListIDs := func(items []workload.Workload, total int, want []string) {
		t.Helper()
		var got []string
		for _, item := range items {
			got = append(got, item.ID)
		}
		slices.Sort(got)
		expected := slices.Clone(want)
		slices.Sort(expected)
		if total != len(want) || !slices.Equal(got, expected) {
			t.Fatalf("list IDs=%q total=%d, want %q", got, total, expected)
		}
	}
	assertListIDs(listAfterRefresh, totalAfterRefresh, allIDs)
	for _, item := range listAfterRefresh {
		if item.ObservedState != drift2Want[item.ID] {
			t.Fatalf("Refresh %s (%s) observed_state = %q, want %q", item.ID, item.Type, item.ObservedState, drift2Want[item.ID])
		}
		if item.LastSyncedAt == nil || *item.LastSyncedAt == staleTS2 {
			t.Fatalf("Refresh %s did not advance last_synced_at: got %v", item.ID, item.LastSyncedAt)
		}
		assertWorkloadShanghaiRFC3339(t, "refresh last_synced_at", *item.LastSyncedAt)
	}

	// 3. Server transitions naturally to offline via failing POST /api/v1/servers/{id}/probe.
	env.host.setProbeOffline(srv.ID, true)
	failProbeRec := doJSONRequest(t, env.handler, http.MethodPost, "/api/v1/servers/"+srv.ID+"/probe", m4TestMasterKey, "")
	decodeAPIError(t, failProbeRec, http.StatusBadGateway, apperr.CodeSSHConnectFailed)
	if srvAfterFail := env.getServer(t, srv.ID); srvAfterFail.Status != server.StatusOffline {
		t.Fatalf("server status after failed probe = %q, want offline", srvAfterFail.Status)
	}

	// While server is offline: GET /workloads, GET /workloads/{id}, and POST /workloads/{id}/sync
	// must ALL return observed_state == "server_offline" with ZERO remote SSH commands executed.
	sshCallsWhileOfflineStart := env.host.execCount()

	for _, listURL := range []string{workloadsURL, workloadsURL + "?server_id=" + srv.ID} {
		items, total := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, listURL, m4TestMasterKey, ""))
		assertListIDs(items, total, allIDs)
		for _, item := range items {
			if item.ObservedState != workload.ObservedStateServerOffline {
				t.Fatalf("offline %s item %s (%s) observed_state = %q, want server_offline", listURL, item.ID, item.Type, item.ObservedState)
			}
		}
	}
	for wType, id := range map[string]string{workload.TypeBinary: wBinary.ID, workload.TypeSystemdService: wService.ID, workload.TypeDockerCompose: wCompose.ID, workload.TypeSystemdTimer: wTimer.ID} {
		items, total := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?server_id="+srv.ID+"&type="+wType, m4TestMasterKey, ""))
		assertListIDs(items, total, []string{id})
		if items[0].Type != wType || items[0].ServerID != srv.ID || items[0].ObservedState != workload.ObservedStateServerOffline {
			t.Fatalf("offline filtered list type=%s got %+v (total=%d), want 1 server_offline", wType, items, total)
		}
	}
	for _, id := range allIDs {
		got := env.getWorkload(t, id)
		if got.ID != id || got.ObservedState != workload.ObservedStateServerOffline {
			t.Fatalf("offline GET /workloads/%s (%s) observed_state = %q, want server_offline", id, got.Type, got.ObservedState)
		}
		syncRec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+id+"/sync", m4TestMasterKey, "")
		synced := decodeWorkloadData(t, syncRec, http.StatusOK)
		if synced.ID != id || synced.ObservedState != workload.ObservedStateServerOffline {
			t.Fatalf("offline POST /workloads/%s/sync (%s) observed_state = %q, want server_offline", id, synced.Type, synced.ObservedState)
		}
	}
	if delta := env.host.execCount() - sshCallsWhileOfflineStart; delta != 0 {
		t.Fatalf("offline list/get/sync executed %d remote SSH commands, want 0", delta)
	}

	// 4. Server recovers naturally to online via succeeding POST /api/v1/servers/{id}/probe;
	// subsequent sync restores all 4 real remote states.
	env.host.setProbeOffline(srv.ID, false)
	env.host.mu.Lock()
	env.host.serviceState[srv.ID+"/stackpier-bin-app.service"] = "active"
	env.host.serviceState[srv.ID+"/stackpier-svc-app.service"] = "inactive"
	env.host.composeState[srv.ID+"/stackpier-cmp-app"] = "running"
	env.host.timerState[srv.ID+"/stackpier-tmr-app.timer"] = "failed"
	env.host.mu.Unlock()

	recoveredSrv := env.probeServerOK(t, srv.ID)
	if recoveredSrv.Status != server.StatusOnline {
		t.Fatalf("server status after recovery probe = %q, want online", recoveredSrv.Status)
	}

	const staleTS3 = "2026-01-03T00:00:00+08:00"
	backdateLastSyncedAt(staleTS3)

	recoveredWant := map[string]string{
		wBinary.ID:  workload.ObservedStateRunning,
		wService.ID: workload.ObservedStateStopped,
		wCompose.ID: workload.ObservedStateRunning,
		wTimer.ID:   workload.ObservedStateFailed,
	}
	for _, id := range allIDs {
		rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+id+"/sync", m4TestMasterKey, "")
		synced := decodeWorkloadData(t, rec, http.StatusOK)
		if synced.ID != id || synced.ObservedState != recoveredWant[id] {
			t.Fatalf("recovered sync %s (%s) observed_state = %q, want %q", id, synced.Type, synced.ObservedState, recoveredWant[id])
		}
		if synced.LastSyncedAt == nil || *synced.LastSyncedAt == staleTS3 {
			t.Fatalf("recovered sync %s did not refresh last_synced_at: got %v", id, synced.LastSyncedAt)
		}
		assertWorkloadShanghaiRFC3339(t, "recovered last_synced_at", *synced.LastSyncedAt)
	}
	finalList, finalTotal := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?server_id="+srv.ID, m4TestMasterKey, ""))
	assertListIDs(finalList, finalTotal, allIDs)
	for _, item := range finalList {
		if item.ObservedState != recoveredWant[item.ID] {
			t.Fatalf("final list %s (%s) observed_state = %q, want %q", item.ID, item.Type, item.ObservedState, recoveredWant[item.ID])
		}
	}

	assertNoSecrets(t, "AT13 runtime logs", env.logs.String(), m4TestMasterKey, m4TestSSHSecret, m4TestSSHPassphrase)
}
