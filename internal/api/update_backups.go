package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/updater"
)

const backupsPath = updatePath + "/backups"

var backupID = regexp.MustCompile("^[a-f0-9]{32}$")
var backupsUnavailable = apperr.New(503, apperr.CodeUpdateUnavailable, "本机备份服务不可用，请管理员检查更新服务或重新运行当前版本的安装脚本。", nil)

type systemBackup struct {
	ID           string    `json:"id"`
	Version      string    `json:"version"`
	CreatedAt    time.Time `json:"created_at"`
	Size         int64     `json:"size_bytes"`
	HasTemplates bool      `json:"has_templates"`
	CanDelete    bool      `json:"can_delete"`
	CanRestore   bool      `json:"can_restore"`
	Reason       string    `json:"reason"`
}

type backupRequest struct {
	Action  string `json:"action"`
	ID      string `json:"id,omitempty"`
	Version string `json:"version,omitempty"`
}
type backupReply struct {
	Backups   []systemBackup   `json:"backups"`
	Deleted   string           `json:"deleted"`
	Operation *updateOperation `json:"operation"`
	Error     string           `json:"error"`
}

func requestBackup(ctx context.Context, socket string, req backupRequest) (backupReply, error) {
	raw, err := json.Marshal(req)
	var reply backupReply
	if err != nil {
		return reply, err
	}
	err = exchangeUpdate(ctx, socket, string(raw), &reply)
	return reply, err
}

func (u *SystemUpdates) manageBackups(w http.ResponseWriter, r *http.Request) {
	if err := requireEmptyQuery(r); err != nil {
		WriteError(w, err)
		return
	}
	req := backupRequest{ID: r.PathValue("id")}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !backupID.MatchString(req.ID) {
		WriteError(w, invalidParameter("id"))
		return
	}
	if r.Method == http.MethodPost {
		var input struct {
			Version string `json:"version"`
		}
		if err := DecodeJSON(w, r, &input); err != nil {
			WriteError(w, err)
			return
		}
		if !versionPattern.MatchString(input.Version) {
			WriteError(w, invalidParameter("version"))
			return
		}
		if !updater.CompatibleRestore(input.Version) {
			WriteError(w, apperr.New(409, apperr.CodeConflict, updater.RollbackRestriction, nil))
			return
		}
		req.Action, req.Version = "restore", input.Version
	} else {
		if err := requireEmptyBody(w, r); err != nil {
			WriteError(w, err)
			return
		}
		req.Action = "list"
		if r.Method == http.MethodDelete {
			req.Action = "delete"
		}
	}
	if !u.ready() || u.version() == "" {
		WriteError(w, backupsUnavailable)
		return
	}
	if req.Action != "list" {
		if err := u.checkIdle(r.Context()); err != nil {
			WriteError(w, err)
			return
		}
	}
	reply, err := u.backups(r.Context(), req)
	if err != nil {
		WriteError(w, backupsUnavailable)
		return
	}
	switch reply.Error {
	case "not_found":
		WriteError(w, apperr.New(404, apperr.CodeNotFound, "备份不存在或已变化，请刷新列表。", nil))
	case "conflict":
		WriteError(w, apperr.New(409, apperr.CodeConflict, "备份受保护、状态已变化或有操作正在进行，请刷新后核对。", nil))
	case "":
		op := reply.Operation
		switch {
		case req.Action == "list" && reply.Backups != nil:
			for j := range reply.Backups {
				b := &reply.Backups[j]
				if !updater.CompatibleRestore(b.Version) {
					b.CanRestore = false
					b.Reason = updater.RollbackRestriction
				}
			}
			WriteData(w, 200, reply.Backups)
		case req.Action == "delete" && reply.Deleted == req.ID:
			WriteData(w, 200, map[string]string{"id": req.ID})
		case req.Action == "restore" && op != nil && op.Kind == "restore" && op.Version == req.Version && op.Status == "backing_up":
			WriteData(w, 202, op)
		default:
			WriteError(w, backupsUnavailable)
		}
	default:
		WriteError(w, backupsUnavailable)
	}
}
