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
var backupRollbackConflict = apperr.New(409, apperr.CodeConflict, "已使用业务备份，不能手动回滚到不支持业务备份的版本。", map[string]string{"reason": updater.BackupGenerationUnsupported})

type systemBackup struct {
	ID           string               `json:"id"`
	Version      string               `json:"version"`
	CreatedAt    time.Time            `json:"created_at"`
	Size         int64                `json:"size_bytes"`
	HasTemplates bool                 `json:"has_templates"`
	CanDelete    bool                 `json:"can_delete"`
	CanRestore   bool                 `json:"can_restore"`
	Reason       string               `json:"reason"`
	BackupImpact updater.BackupImpact `json:"backup_impact"`
}

type backupRequest struct {
	Action           string `json:"action"`
	ID               string `json:"id,omitempty"`
	Version          string `json:"version,omitempty"`
	CertificateCheck string `json:"certificate_check,omitempty"`
}
type backupReply struct {
	CertificateCheck bool             `json:"certificate_check"`
	Backups          []systemBackup   `json:"backups"`
	Deleted          string           `json:"deleted"`
	Operation        *updateOperation `json:"operation"`
	Error            string           `json:"error"`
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
		if reason := updater.InspectBackupImpact(u.root).Restriction(input.Version); reason != "" {
			if reason == updater.BackupGenerationUnsupported {
				WriteError(w, backupRollbackConflict)
			} else {
				WriteError(w, apperr.New(409, apperr.CodeConflict, reason, nil))
			}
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
	var needsCertificateCheck bool
	if req.Action != "delete" {
		if err := u.db.QueryRowContext(r.Context(), "SELECT key_id<>'' FROM certificate_settings WHERE id=1").Scan(&needsCertificateCheck); err != nil {
			WriteError(w, backupsUnavailable)
			return
		}
		if req.Action == "restore" && needsCertificateCheck {
			// Older supervisors reject the additional field instead of
			// accepting a restore without checking the certificate vault.
			req.CertificateCheck = "required"
		}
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
	case updater.CertificateSnapshotInvalid:
		WriteError(w, apperr.New(409, apperr.CodeConflict, "证书数据、解密密钥或快照版本无法核实，已阻止恢复。", map[string]string{"reason": reply.Error}))
	case updater.BackupGenerationUnsupported:
		WriteError(w, backupRollbackConflict)
	case "not_found":
		WriteError(w, apperr.New(404, apperr.CodeNotFound, "备份不存在或已变化，请刷新列表。", nil))
	case "conflict":
		WriteError(w, apperr.New(409, apperr.CodeConflict, "备份受保护、状态已变化或有操作正在进行，请刷新后核对。", nil))
	case "":
		op := reply.Operation
		switch {
		case req.Action == "list" && reply.Backups != nil:
			impact := updater.InspectBackupImpact(u.root)
			for j := range reply.Backups {
				b := &reply.Backups[j]
				b.BackupImpact = impact
				if reason := impact.Restriction(b.Version); reason != "" {
					b.CanRestore = false
					b.Reason = reason
				} else if needsCertificateCheck && !reply.CertificateCheck {
					b.CanRestore = false
					b.Reason = updater.CertificateSnapshotInvalid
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
