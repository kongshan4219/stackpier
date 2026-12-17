package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/updater"
)

const (
	updatePath  = "/api/v1/system/update"
	releasesURL = "https://api.github.com/repos/kongshan4219/stackpier/releases/latest"
)

var versionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-pre)?$`)

func newerRelease(current, target string) bool { return updater.Newer(current, target) }

type releaseInfo struct {
	Version     string    `json:"version"`
	Published   time.Time `json:"published_at"`
	Notes       string    `json:"notes"`
	URL         string    `json:"url"`
	Newer       bool      `json:"newer"`
	Installable bool      `json:"installable"`
}

type updateOperation struct {
	Kind     string `json:"kind,omitempty"`
	Version  string `json:"version"`
	Previous string `json:"previous_version"`
	Status   string `json:"status"`
	Updated  string `json:"updated_at"`
	Backup   string `json:"backup"`
	Message  string `json:"message"`
}

func (op *updateOperation) active() bool {
	if op == nil {
		return false
	}
	switch op.Status {
	case "succeeded", "failed", "rolled_back":
		return false
	default:
		return true
	}
}

type SystemUpdates struct {
	db           *sql.DB
	root         string
	client       *http.Client
	ready        func() bool
	selfUpdate   func(context.Context) bool
	configManage func(context.Context) bool
	send         func(context.Context, string) (*updateOperation, error)
	backups      func(context.Context, backupRequest) (backupReply, error)
	applyConfig  func(context.Context, configApplyRequest) (configApplyReply, error)
	restartSvc   func(context.Context) (configApplyReply, error)
	gate         sync.RWMutex
}

func NewSystemUpdates(db *sql.DB, root string) *SystemUpdates {
	socket := filepath.Join(root, "update.sock")
	return &SystemUpdates{db: db, root: root,
		client: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		ready: func() bool {
			if root != "/opt/stackpier-server" {
				return false
			}
			st, err := os.Lstat(socket)
			return err == nil && st.Mode()&os.ModeSocket != 0
		},
		selfUpdate: func(ctx context.Context) bool {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			var reply struct {
				SelfUpdate bool `json:"self_update"`
			}
			return exchangeUpdate(ctx, socket, `{"action":"probe"}`, &reply) == nil && reply.SelfUpdate
		},
		configManage: func(ctx context.Context) bool {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			var reply struct {
				ConfigManage bool `json:"config_manage"`
			}
			return exchangeUpdate(ctx, socket, `{"action":"probe"}`, &reply) == nil && reply.ConfigManage
		},
		backups: func(ctx context.Context, req backupRequest) (backupReply, error) {
			return requestBackup(ctx, socket, req)
		},
		applyConfig: func(ctx context.Context, req configApplyRequest) (configApplyReply, error) {
			return requestConfigApply(ctx, socket, req)
		},
		restartSvc: func(ctx context.Context) (configApplyReply, error) {
			return requestServiceRestart(ctx, socket)
		},
		send: func(ctx context.Context, version string) (*updateOperation, error) {
			return requestUpdate(ctx, socket, version)
		}}
}

// The installer holds its lock and persists the first status before acknowledging.
// It continues independently after the socket closes, including during restart.
func requestUpdate(ctx context.Context, socket, version string) (*updateOperation, error) {
	var op updateOperation
	// Older workers must never interpret this as a binary-only upgrade, even
	// if the socket was replaced between capability detection and submission.
	raw, err := json.Marshal(map[string]string{"action": "upgrade", "version": version})
	if err != nil {
		return nil, err
	}
	if err := exchangeUpdate(ctx, socket, string(raw), &op); err != nil {
		return nil, err
	}
	if op.Version != version || op.Status != "downloading" {
		return nil, errors.New("update not acknowledged")
	}
	return &op, nil
}

func (u *SystemUpdates) version() string {
	raw, err := os.ReadFile(filepath.Join(u.root, "VERSION"))
	value := strings.TrimSpace(string(raw))
	if err != nil || !versionPattern.MatchString(value) {
		return ""
	}
	return value
}

func (u *SystemUpdates) operation() *updateOperation {
	raw, err := os.ReadFile(filepath.Join(u.root, "update-status.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var record struct {
		updateOperation
		PID int `json:"pid"`
	}
	if err != nil || json.Unmarshal(raw, &record) != nil || record.Status == "" {
		return &updateOperation{Status: "recovery_required", Message: "无法读取更新记录，请检查本机安装器。"}
	}
	if record.active() && record.PID > 0 && record.Status != "recovery_required" {
		if _, err := os.Stat("/proc/" + strconv.Itoa(record.PID)); errors.Is(err, os.ErrNotExist) {
			record.Status = "recovery_required"
			record.Message = "更新进程已中断，请在主机上重新运行安装脚本检查备份。"
		}
	}
	return &record.updateOperation
}

func (u *SystemUpdates) latest(ctx context.Context) (*releaseInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "StackPier-Update")
	res, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var upstream struct {
		Tag               string    `json:"tag_name"`
		Body              string    `json:"body"`
		Published         time.Time `json:"published_at"`
		Prerelease, Draft bool
		Assets            []struct{ Name string }
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil || res.StatusCode != 200 || json.Unmarshal(body, &upstream) != nil ||
		upstream.Draft || upstream.Prerelease || upstream.Published.IsZero() ||
		!versionPattern.MatchString(upstream.Tag) || strings.HasSuffix(upstream.Tag, "-pre") {
		return nil, errors.New("invalid GitHub release")
	}
	assets := map[string]int{}
	for _, a := range upstream.Assets {
		assets[a.Name]++
	}
	return &releaseInfo{Version: upstream.Tag, Published: upstream.Published, Notes: upstream.Body,
		URL:         "https://github.com/kongshan4219/stackpier/releases/tag/" + upstream.Tag,
		Newer:       newerRelease(u.version(), upstream.Tag),
		Installable: assets["SHA256SUMS"] == 1 && assets["stackpier-linux-amd64"] == 1 && assets["install.sh"] == 1}, nil
}

var updateBusy = apperr.New(409, apperr.CodeConflict, "有更新或写操作正在执行，请稍后再试。", nil)
var updateUnavailable = apperr.New(503, apperr.CodeUpdateUnavailable, "本机更新服务不可用，请检查安装状态。", nil)
var checkFailed = apperr.New(502, apperr.CodeUpdateCheckFailed, "无法从 GitHub 读取最新正式版，请稍后重新检查。", nil)

func (u *SystemUpdates) register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+updatePath, func(w http.ResponseWriter, r *http.Request) {
		current := u.version()
		reason := ""
		enabled := current != "" && u.ready()
		selfUpdate := enabled && u.selfUpdate(r.Context())
		if !enabled {
			reason = "本机未启用系统更新，请管理员使用新版安装脚本启用。"
		} else if !selfUpdate {
			reason = "更新服务未通过自更新检查，请管理员检查服务或运行当前版本的安装脚本。"
		}
		WriteData(w, 200, map[string]any{"current_version": current, "enabled": enabled, "self_update": selfUpdate, "reason": reason, "operation": u.operation()})
	})
	mux.HandleFunc("GET "+updatePath+"/latest", func(w http.ResponseWriter, r *http.Request) {
		release, err := u.latest(r.Context())
		if err != nil {
			WriteError(w, checkFailed)
			return
		}
		WriteData(w, 200, release)
	})
	mux.HandleFunc("POST "+updatePath, u.submit)
	mux.HandleFunc("GET "+backupsPath, u.manageBackups)
	mux.HandleFunc("DELETE "+backupsPath+"/{id}", u.manageBackups)
	mux.HandleFunc("POST "+backupsPath+"/{id}/restore", u.manageBackups)
}

// EnterBackup shares the same gate as authenticated HTTP mutations. A
// candidate also waits for the installer's independent activation marker.
func (u *SystemUpdates) EnterBackup() (func(), bool) {
	if !u.gate.TryRLock() {
		return nil, false
	}
	_, err := os.Lstat(filepath.Join(u.root, ".pending-upgrade"))
	if !os.IsNotExist(err) || u.operation().active() {
		u.gate.RUnlock()
		return nil, false
	}
	return u.gate.RUnlock, true
}

// Serialize admission with other mutations. Once acknowledged, the on-disk
// record continues this guard across process boundaries.
func (u *SystemUpdates) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.URL.Path == updatePath || strings.HasPrefix(r.URL.Path, backupsPath+"/") {
				if !u.gate.TryLock() {
					WriteError(w, updateBusy)
					return
				}
				defer u.gate.Unlock()
			} else {
				if !u.gate.TryRLock() {
					WriteError(w, updateBusy)
					return
				}
				defer u.gate.RUnlock()
			}
			if u.operation().active() {
				WriteError(w, updateBusy)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (u *SystemUpdates) submit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Version string `json:"version"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if r.URL.RawQuery != "" || !versionPattern.MatchString(input.Version) || strings.HasSuffix(input.Version, "-pre") {
		WriteError(w, invalidParameter("version"))
		return
	}
	current := u.version()
	if !u.ready() || current == "" || !u.selfUpdate(r.Context()) {
		WriteError(w, updateUnavailable)
		return
	}
	if !newerRelease(current, input.Version) {
		WriteError(w, apperr.New(409, apperr.CodeConflict, "只能升级到更高的正式版。", nil))
		return
	}
	if err := u.checkIdle(r.Context()); err != nil {
		WriteError(w, err)
		return
	}
	release, err := u.latest(r.Context())
	if err != nil {
		WriteError(w, checkFailed)
		return
	}
	if release.Version != input.Version || !release.Installable || !release.Newer {
		WriteError(w, apperr.New(409, apperr.CodeConflict, "发行版本或安装包已变化，请重新检查更新。", nil))
		return
	}
	op, err := u.send(r.Context(), input.Version)
	if err != nil {
		WriteError(w, updateUnavailable)
		return
	}
	WriteData(w, 202, op)
}

func (u *SystemUpdates) checkIdle(ctx context.Context) error {
	var busy bool
	err := u.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE status IN ('pending','running'))
  OR EXISTS(SELECT 1 FROM template_operations WHERE status IN ('pending','running'))
  OR EXISTS(SELECT 1 FROM server_deletions WHERE status='running')
  OR EXISTS(SELECT 1 FROM backup_operations WHERE status IN ('queued','running'))
  OR EXISTS(SELECT 1 FROM backup_batches WHERE status IN ('queued','running'))
  OR EXISTS(SELECT 1 FROM backup_claims)
  OR EXISTS(SELECT 1 FROM backup_abandonments)
  OR EXISTS(SELECT 1 FROM certificate_runs WHERE status IN ('pending','running'))
  OR EXISTS(SELECT 1 FROM certificate_file_operations WHERE stage<>'done')
  OR EXISTS(SELECT 1 FROM certificate_sync_tasks WHERE active=1)
  OR EXISTS(SELECT 1 FROM certificate_sync_pending)
  OR EXISTS(SELECT 1 FROM backup_restores WHERE phase IN ('preparing','write_intent','written','publish_intent','needs_review'))`).Scan(&busy)
	if err != nil {
		return err
	}
	if busy {
		return apperr.New(409, apperr.CodeConflict, "请先等待部署、模板操作、证书操作、备份和服务器删除完成。", nil)
	}
	return nil
}

func exchangeUpdate(ctx context.Context, socket, request string, reply any) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err = io.WriteString(conn, request+"\n"); err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(conn, 2<<20)).Decode(reply)
}
