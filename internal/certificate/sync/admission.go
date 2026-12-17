package certsync

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
)

const previewTTL = 10 * time.Minute

func (s *Service) signToken(payload any, expires int64) (string, error) {
	expStr := strconv.FormatInt(expires, 10)
	digest, err := s.files.Digest([]byte(encode([]any{"cert_sync_confirm", expStr, payload})))
	if err != nil {
		return "", unavailable("key_unavailable")
	}
	return expStr + "." + digest, nil
}

func (s *Service) verifyToken(token string, payload any) error {
	expStr, sig, ok := strings.Cut(token, ".")
	if !ok || expStr == "" || sig == "" {
		return conflict("preview_changed")
	}
	n, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || !s.now().Before(time.Unix(0, n)) {
		return conflict("preview_expired")
	}
	expected, err := s.signToken(payload, n)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(expected), []byte(token)) {
		return conflict("preview_changed")
	}
	return nil
}

type addProposal struct {
	preview    Preview
	cert       certMeta
	pub        publicationInfo
	identities []IdentitySnapshot
	servers    []server.Server
	autoSync   bool
	syncNow    bool
}

func (s *Service) proposeAdd(ctx context.Context, q queryer, certID string, in AddInput) (addProposal, error) {
	var p addProposal
	p.preview = Preview{Warnings: []string{}, Blockers: []string{}}
	if in.Revision < 1 {
		return p, invalid("revision")
	}
	if in.AutoSync == nil {
		return p, invalid("auto_sync")
	}
	if in.SyncNow == nil {
		return p, invalid("sync_now")
	}
	if len(in.ServerIDs) == 0 {
		return p, invalid("server_ids")
	}
	seen := make(map[string]bool, len(in.ServerIDs))
	for _, sid := range in.ServerIDs {
		if strings.TrimSpace(sid) == "" || seen[sid] {
			return p, invalid("server_ids")
		}
		seen[sid] = true
	}
	cert, err := readCertMeta(ctx, q, certID)
	if err != nil {
		return p, err
	}
	if cert.Revision != in.Revision {
		return p, conflict("revision_changed")
	}
	pub, err := currentPublication(ctx, q, certID, cert.Current)
	if err != nil {
		return p, err
	}
	p.cert = cert
	p.pub = pub
	p.autoSync = *in.AutoSync
	p.syncNow = *in.SyncNow
	p.preview.Scope = PreviewScope{
		CertificateID: cert.ID,
		VersionID:     cert.Current,
		Targets:       make([]PreviewTarget, 0, len(in.ServerIDs)),
	}

	var certBusy bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_runs WHERE certificate_id=? AND action='delete' AND status IN ('pending','running'))`, certID).Scan(&certBusy); err != nil {
		return p, err
	}
	if certBusy {
		p.preview.Blockers = append(p.preview.Blockers, "busy")
	}
	if *in.SyncNow && (cert.Current == nil || *cert.Current == "") {
		p.preview.Blockers = append(p.preview.Blockers, "no_current_version")
	}

	addBlocker := func(b string) {
		if !slices.Contains(p.preview.Blockers, b) {
			p.preview.Blockers = append(p.preview.Blockers, b)
		}
	}

	for _, sid := range in.ServerIDs {
		srv, err := readServerTx(ctx, q, sid)
		if err != nil {
			return p, err
		}
		ident, err := buildIdentity(srv, cert.DirectoryName)
		if err != nil {
			return p, invalid("managed_root")
		}
		item := PreviewTarget{
			ServerID:           srv.ID,
			ServerName:         srv.Name,
			HostKeyFingerprint: srv.HostKeyFingerprint,
			Directory:          ident.Directory,
			AutoSync:           *in.AutoSync,
		}
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_sync_targets WHERE certificate_id=? AND server_id=?)`, certID, sid).Scan(&exists); err != nil {
			return p, err
		}
		var deleting bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=? AND status='running')`, sid).Scan(&deleting); err != nil {
			return p, err
		}
		switch {
		case exists:
			item.Reason = "target_exists"
			addBlocker("target_exists")
		case strings.TrimSpace(srv.HostKeyFingerprint) == "":
			item.Reason = "identity_changed"
			addBlocker("identity_changed")
		case deleting:
			item.Reason = "busy"
			addBlocker("busy")
		case *in.SyncNow && (cert.Current == nil || *cert.Current == ""):
			item.Reason = "no_current_version"
		}
		p.preview.Scope.Targets = append(p.preview.Scope.Targets, item)
		p.identities = append(p.identities, ident)
		p.servers = append(p.servers, srv)
	}

	p.preview.Warnings = append(p.preview.Warnings, "将向所选服务器的固定目录复制该证书的完整文件与私钥（privkey.pem）。")
	if *in.AutoSync {
		p.preview.Warnings = append(p.preview.Warnings, "已开启自动同步：后续续签、导入或恢复发布的新版本将自动同步到所选服务器。")
	}
	return p, nil
}

func (p addProposal) tokenPayload() any {
	return []any{
		"add_targets",
		p.cert.ID,
		p.cert.Revision,
		p.pub.ID,
		value(p.cert.Current),
		p.autoSync,
		p.syncNow,
		p.identities,
	}
}

func (s *Service) PreviewAdd(ctx context.Context, certID string, in AddInput) (Preview, error) {
	p, err := s.proposeAdd(ctx, s.db, certID, in)
	if err != nil {
		return Preview{}, err
	}
	p.preview.ExpiresAt = s.now().Add(previewTTL)
	if len(p.preview.Blockers) == 0 {
		p.preview.ConfirmToken, err = s.signToken(p.tokenPayload(), p.preview.ExpiresAt.UnixNano())
		if err != nil {
			return Preview{}, err
		}
	}
	return p.preview, nil
}

func (s *Service) Add(ctx context.Context, key, certID string, in AddInput) (Reply, error) {
	return s.mutate(ctx, key, "add_targets", certID, in, func() (change, error) {
		p, err := s.proposeAdd(ctx, s.db, certID, in)
		if err != nil {
			return change{}, err
		}
		if len(p.preview.Blockers) > 0 {
			return change{}, conflict(p.preview.Blockers[0])
		}
		if err := s.verifyToken(in.ConfirmToken, p.tokenPayload()); err != nil {
			return change{}, err
		}

		res := AddResult{
			Targets: make([]Target, 0, len(p.servers)),
			Items:   make([]BatchItem, 0, len(p.servers)),
		}
		return change{
			status:   201,
			scopeID:  certID,
			result:   &res,
			wakeTask: p.syncNow,
			apply: func(tx *sql.Tx) error {
				live, err := s.proposeAdd(ctx, tx, certID, in)
				if err != nil {
					return err
				}
				if len(live.preview.Blockers) > 0 {
					return conflict(live.preview.Blockers[0])
				}
				if live.pub.ID != p.pub.ID || value(live.cert.Current) != value(p.cert.Current) {
					return conflict("version_changed")
				}
				if err := s.verifyToken(in.ConfirmToken, live.tokenPayload()); err != nil {
					return err
				}
				nowStr := stamp(s.now())
				res.Targets = res.Targets[:0]
				res.Items = res.Items[:0]
				for i, srv := range live.servers {
					ident := live.identities[i]
					tid := uuid.NewString()
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO certificate_sync_targets(
							id, certificate_id, server_id, revision, auto_sync,
							target_identity_json, directory_identity,
							created_at, updated_at
						) VALUES(?, ?, ?, 1, ?, ?, '', ?, ?)`,
						tid, live.cert.ID, srv.ID, boolInt(live.autoSync), encode(ident), nowStr, nowStr,
					); err != nil {
						return conflict("target_exists")
					}
					item := BatchItem{ServerID: srv.ID, TargetID: tid}
					var lastTaskID *string
					if live.syncNow {
						taskID, err := insertSyncTaskTx(ctx, tx, newSyncTaskSpec{
							targetID:        tid,
							targetRevision:  1,
							cert:            live.cert,
							srv:             srv,
							identity:        ident,
							trigger:         TriggerManual,
							pub:             live.pub,
							versionID:       live.cert.Current,
							beforeVersionID: nil,
							now:             nowStr,
						})
						if err != nil {
							return err
						}
						item.TaskID = taskID
						lastTaskID = &taskID
						if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET last_task_id=?, updated_at=? WHERE id=?`, taskID, nowStr, tid); err != nil {
							return err
						}
					} else {
						item.Reason = "not_requested"
					}
					res.Items = append(res.Items, item)
					row := targetRow{
						ID:               tid,
						CertificateID:    live.cert.ID,
						CertificateName:  live.cert.Name,
						DirectoryName:    live.cert.DirectoryName,
						ServerID:         srv.ID,
						ServerName:       srv.Name,
						Revision:         1,
						AutoSync:         live.autoSync,
						Identity:         ident,
						CurrentVersionID: live.cert.Current,
						NotAfter:         live.cert.NotAfter,
						LastTaskID:       lastTaskID,
					}
					if live.syncNow && lastTaskID != nil {
						row.ActiveTaskID = *lastTaskID
					}
					res.Targets = append(res.Targets, row.toDTO(live.pub))
				}
				return nil
			},
		}, nil
	})
}

type patchProposal struct {
	preview  Preview
	row      targetRow
	pub      publicationInfo
	identity IdentitySnapshot
	autoSync bool
}

func (s *Service) proposePatch(ctx context.Context, q queryer, certID, targetID string, in PatchInput) (patchProposal, error) {
	var p patchProposal
	p.preview = Preview{Warnings: []string{}, Blockers: []string{}}
	if in.Revision < 1 {
		return p, invalid("revision")
	}
	if in.AutoSync == nil {
		return p, invalid("auto_sync")
	}
	rows, err := queryTargetRows(ctx, q, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
	if err != nil {
		return p, err
	}
	if len(rows) == 0 {
		return p, missing("certificate_sync_target", targetID)
	}
	r := rows[0]
	if r.Revision != in.Revision {
		return p, conflict("revision_changed")
	}
	srv, err := readServerTx(ctx, q, r.ServerID)
	if err != nil {
		return p, err
	}
	liveIdent, err := buildIdentity(srv, r.DirectoryName)
	if err != nil {
		return p, err
	}
	pub, err := currentPublication(ctx, q, certID, r.CurrentVersionID)
	if err != nil {
		return p, err
	}
	p.row = r
	p.pub = pub
	p.identity = liveIdent
	p.autoSync = *in.AutoSync
	item := PreviewTarget{
		TargetID:           r.ID,
		ServerID:           r.ServerID,
		ServerName:         r.ServerName,
		HostKeyFingerprint: srv.HostKeyFingerprint,
		Directory:          r.Identity.Directory,
		AutoSync:           *in.AutoSync,
	}
	if *in.AutoSync {
		if r.Frozen {
			item.Reason = ReasonAuthorizationFrozen
			p.preview.Blockers = append(p.preview.Blockers, "needs_review")
		} else if liveIdent != r.Identity || strings.TrimSpace(srv.HostKeyFingerprint) == "" {
			item.Reason = "identity_changed"
			p.preview.Blockers = append(p.preview.Blockers, "identity_changed")
		}
		p.preview.Warnings = append(p.preview.Warnings, "开启自动同步后，该证书未来发布的新版本（含私钥）将自动同步到此服务器。不会立即补发当前版本，如需补齐请手动点击同步。")
	} else if r.ActiveTaskID != "" {
		p.preview.Warnings = append(p.preview.Warnings, "关闭自动同步将取消尚未开始的自动待办；已开始执行的任务会继续完成。")
	}
	p.preview.Scope = PreviewScope{
		CertificateID: certID,
		VersionID:     r.CurrentVersionID,
		Targets:       []PreviewTarget{item},
	}
	return p, nil
}

func (p patchProposal) tokenPayload() any {
	return []any{
		"patch_target",
		p.row.CertificateID,
		p.row.ID,
		p.row.Revision,
		p.pub.ID,
		p.autoSync,
		p.identity,
	}
}

func (s *Service) PreviewPatch(ctx context.Context, certID, targetID string, in PatchInput) (Preview, error) {
	p, err := s.proposePatch(ctx, s.db, certID, targetID, in)
	if err != nil {
		return Preview{}, err
	}
	p.preview.ExpiresAt = s.now().Add(previewTTL)
	if len(p.preview.Blockers) == 0 {
		p.preview.ConfirmToken, err = s.signToken(p.tokenPayload(), p.preview.ExpiresAt.UnixNano())
		if err != nil {
			return Preview{}, err
		}
	}
	return p.preview, nil
}

func (s *Service) Patch(ctx context.Context, key, certID, targetID string, in PatchInput) (Reply, error) {
	return s.mutate(ctx, key, "patch_target", targetID, in, func() (change, error) {
		p, err := s.proposePatch(ctx, s.db, certID, targetID, in)
		if err != nil {
			return change{}, err
		}
		if len(p.preview.Blockers) > 0 {
			return change{}, conflict(p.preview.Blockers[0])
		}
		if p.autoSync || in.ConfirmToken != "" {
			if err := s.verifyToken(in.ConfirmToken, p.tokenPayload()); err != nil {
				return change{}, err
			}
		}
		var updated Target
		return change{
			status:  200,
			scopeID: targetID,
			result:  &updated,
			apply: func(tx *sql.Tx) error {
				live, err := s.proposePatch(ctx, tx, certID, targetID, in)
				if err != nil {
					return err
				}
				if len(live.preview.Blockers) > 0 {
					return conflict(live.preview.Blockers[0])
				}
				if live.autoSync || in.ConfirmToken != "" {
					if err := s.verifyToken(in.ConfirmToken, live.tokenPayload()); err != nil {
						return err
					}
				}
				nowStr := stamp(s.now())
				res, err := tx.ExecContext(ctx, `
					UPDATE certificate_sync_targets
					SET auto_sync=?, revision=revision+1, updated_at=?
					WHERE id=? AND certificate_id=? AND revision=?`,
					boolInt(live.autoSync), nowStr, targetID, certID, in.Revision,
				)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return conflict("revision_changed")
				}
				if !live.autoSync {
					// Claim and cancellation both take place in SQLite. A task that
					// won the claim may finish, but a queued one cannot start later.
					var cancelled string
					err := tx.QueryRowContext(ctx, `UPDATE tasks
                        SET status='failed',error_code=?,error_message=?,finished_at=?
                        WHERE status='pending' AND id IN (SELECT task_id FROM certificate_sync_tasks
                            WHERE target_id=? AND trigger='publish' AND active=1)
                        RETURNING id`, apperr.CodeConflict, ResultSuperseded, nowStr, targetID).Scan(&cancelled)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					if cancelled != "" {
						if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_tasks
                            SET active=0,result=?,updated_at=? WHERE task_id=?`,
							ResultSuperseded, nowStr, cancelled); err != nil {
							return err
						}
					}
					if _, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=?`, targetID); err != nil {
						return err
					}
				}
				rows, err := queryTargetRows(ctx, tx, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
				if err != nil || len(rows) == 0 {
					return missing("certificate_sync_target", targetID)
				}
				updated = rows[0].toDTO(live.pub)
				return nil
			},
		}, nil
	})
}

func (s *Service) Delete(ctx context.Context, key, certID, targetID string, revision int, acknowledgeUnknown bool) (Reply, error) {
	if revision < 1 {
		return Reply{}, invalid("revision")
	}
	in := map[string]any{"revision": revision, "acknowledge_unknown": acknowledgeUnknown}
	return s.mutate(ctx, key, "delete_target", targetID, in, func() (change, error) {
		rows, err := queryTargetRows(ctx, s.db, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
		if err != nil {
			return change{}, err
		}
		if len(rows) == 0 {
			return change{}, missing("certificate_sync_target", targetID)
		}
		r := rows[0]
		if r.Revision != revision {
			return change{}, conflict("revision_changed")
		}
		if r.ActiveTaskID != "" {
			return change{}, busy(r.ActiveTaskID)
		}
		if (r.NeedsReview || r.Frozen) && !acknowledgeUnknown {
			return change{}, conflictDetails("needs_review", "当前同步结果待核实或授权已冻结，请先核实或明确确认放弃跟踪后再解除关系", nil)
		}
		return change{
			status:  200,
			scopeID: targetID,
			result:  map[string]bool{"deleted": true},
			apply: func(tx *sql.Tx) error {
				liveRows, err := queryTargetRows(ctx, tx, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
				if err != nil {
					return err
				}
				if len(liveRows) == 0 {
					return missing("certificate_sync_target", targetID)
				}
				lr := liveRows[0]
				if lr.Revision != revision {
					return conflict("revision_changed")
				}
				if lr.ActiveTaskID != "" {
					return busy(lr.ActiveTaskID)
				}
				if (lr.NeedsReview || lr.Frozen) && !acknowledgeUnknown {
					return conflictDetails("needs_review", "当前同步结果待核实或授权已冻结，请先核实或明确确认放弃跟踪后再解除关系", nil)
				}
				res, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_targets WHERE id=? AND certificate_id=? AND revision=?`, targetID, certID, revision)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return conflict("revision_changed")
				}
				return nil
			},
		}, nil
	})
}

func (s *Service) SyncTarget(ctx context.Context, key, certID, targetID string, in SyncInput) (Reply, error) {
	if in.Revision < 1 {
		return Reply{}, invalid("revision")
	}
	if strings.TrimSpace(in.VersionID) == "" {
		return Reply{}, invalid("version_id")
	}
	return s.mutate(ctx, key, "sync_target", targetID, in, func() (change, error) {
		var receipt TaskReceipt
		return change{
			status:   202,
			scopeID:  targetID,
			result:   &receipt,
			wakeTask: true,
			apply: func(tx *sql.Tx) error {
				rows, err := queryTargetRows(ctx, tx, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					return missing("certificate_sync_target", targetID)
				}
				r := rows[0]
				if r.Revision != in.Revision {
					return conflict("revision_changed")
				}
				cert, err := readCertMeta(ctx, tx, certID)
				if err != nil {
					return err
				}
				if cert.Current == nil || *cert.Current == "" {
					return conflict("no_current_version")
				}
				if *cert.Current != in.VersionID {
					return conflict("version_changed")
				}
				if r.Frozen || r.NeedsReview {
					return conflict("needs_review")
				}
				if r.ActiveTaskID != "" {
					return busy(r.ActiveTaskID)
				}
				var deleting bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=? AND status='running')`, r.ServerID).Scan(&deleting); err != nil {
					return err
				}
				if deleting {
					return busy("")
				}
				srv, err := readServerTx(ctx, tx, r.ServerID)
				if err != nil {
					return err
				}
				liveIdent, err := buildIdentity(srv, cert.DirectoryName)
				if err != nil || liveIdent != r.Identity || strings.TrimSpace(srv.HostKeyFingerprint) == "" {
					return conflict("identity_changed")
				}
				trigger := TriggerManual
				if in.RetryOf != "" {
					var origResult string
					var origActive int
					err := tx.QueryRowContext(ctx, `
						SELECT result, active FROM certificate_sync_tasks
						WHERE task_id=? AND target_id=? AND certificate_id=?`,
						in.RetryOf, targetID, certID,
					).Scan(&origResult, &origActive)
					if errors.Is(err, sql.ErrNoRows) {
						return missing("task", in.RetryOf)
					}
					if err != nil {
						return err
					}
					if origActive != 0 || (origResult != ResultFailed && origResult != ResultRolledBack) {
						return conflict("not_retryable")
					}
					trigger = TriggerRetry
				}
				pub, err := currentPublication(ctx, tx, certID, cert.Current)
				if err != nil {
					return err
				}
				nowStr := stamp(s.now())
				taskID, err := insertSyncTaskTx(ctx, tx, newSyncTaskSpec{
					targetID:        r.ID,
					targetRevision:  r.Revision,
					cert:            cert,
					srv:             srv,
					identity:        r.Identity,
					dirIdentity:     r.DirectoryIdentity,
					trigger:         trigger,
					pub:             pub,
					versionID:       cert.Current,
					beforeVersionID: r.VerifiedVersionID,
					retryOf:         optional(in.RetryOf),
					now:             nowStr,
				})
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=? AND publication_seq<=?`, r.ID, pub.Seq); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET last_task_id=?, updated_at=? WHERE id=?`, taskID, nowStr, r.ID); err != nil {
					return err
				}
				receipt.TaskID = taskID
				return nil
			},
		}, nil
	})
}

type syncAllEntry struct {
	row      targetRow
	srv      server.Server
	identity IdentitySnapshot
	eligible bool
	reason   string
}

type syncAllProposal struct {
	preview Preview
	cert    certMeta
	pub     publicationInfo
	entries []syncAllEntry
}

func (s *Service) proposeSyncAll(ctx context.Context, q queryer, certID string, in SyncAllInput) (syncAllProposal, error) {
	var p syncAllProposal
	p.preview = Preview{Warnings: []string{}, Blockers: []string{}}
	if in.Revision < 1 {
		return p, invalid("revision")
	}
	if strings.TrimSpace(in.VersionID) == "" {
		return p, invalid("version_id")
	}
	cert, err := readCertMeta(ctx, q, certID)
	if err != nil {
		return p, err
	}
	if cert.Revision != in.Revision {
		return p, conflict("revision_changed")
	}
	if cert.Current == nil || *cert.Current == "" {
		return p, conflict("no_current_version")
	}
	if *cert.Current != in.VersionID {
		return p, conflict("version_changed")
	}
	pub, err := currentPublication(ctx, q, certID, cert.Current)
	if err != nil {
		return p, err
	}
	rows, err := queryTargetRows(ctx, q, "WHERE t.certificate_id=?", certID)
	if err != nil {
		return p, err
	}
	p.cert = cert
	p.pub = pub
	p.preview.Scope = PreviewScope{
		CertificateID: cert.ID,
		VersionID:     cert.Current,
		Targets:       make([]PreviewTarget, 0, len(rows)),
	}
	eligibleCount := 0
	for _, r := range rows {
		srv, err := readServerTx(ctx, q, r.ServerID)
		if err != nil {
			return p, err
		}
		liveIdent, err := buildIdentity(srv, cert.DirectoryName)
		if err != nil {
			return p, err
		}
		var deleting bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=? AND status='running')`, r.ServerID).Scan(&deleting); err != nil {
			return p, err
		}
		entry := syncAllEntry{row: r, srv: srv, identity: liveIdent}
		switch {
		case !r.AutoSync:
			entry.reason = "disabled"
		case r.Frozen || r.NeedsReview:
			entry.reason = "needs_review"
		case r.ActiveTaskID != "" || deleting:
			entry.reason = "busy"
		case liveIdent != r.Identity || strings.TrimSpace(srv.HostKeyFingerprint) == "":
			entry.reason = "identity_changed"
		default:
			entry.eligible = true
			eligibleCount++
		}
		p.entries = append(p.entries, entry)
		p.preview.Scope.Targets = append(p.preview.Scope.Targets, PreviewTarget{
			TargetID:           r.ID,
			ServerID:           r.ServerID,
			ServerName:         r.ServerName,
			HostKeyFingerprint: srv.HostKeyFingerprint,
			Directory:          r.Identity.Directory,
			AutoSync:           r.AutoSync,
			Reason:             entry.reason,
		})
	}
	if eligibleCount == 0 {
		p.preview.Blockers = append(p.preview.Blockers, "no_eligible_targets")
	} else {
		p.preview.Warnings = append(p.preview.Warnings, "将向所列已启用自动同步的服务器同步当前版本证书与私钥。")
	}
	return p, nil
}

func (p syncAllProposal) tokenPayload() any {
	type sigEntry struct {
		TargetID string
		Revision int
		Identity IdentitySnapshot
		AutoSync bool
		Eligible bool
		Reason   string
	}
	list := make([]sigEntry, len(p.entries))
	for i, e := range p.entries {
		list[i] = sigEntry{e.row.ID, e.row.Revision, e.identity, e.row.AutoSync, e.eligible, e.reason}
	}
	return []any{"sync_all", p.cert.ID, p.cert.Revision, p.pub.ID, value(p.cert.Current), list}
}

func (s *Service) PreviewSyncAll(ctx context.Context, certID string, in SyncAllInput) (Preview, error) {
	p, err := s.proposeSyncAll(ctx, s.db, certID, in)
	if err != nil {
		return Preview{}, err
	}
	p.preview.ExpiresAt = s.now().Add(previewTTL)
	if len(p.preview.Blockers) == 0 {
		p.preview.ConfirmToken, err = s.signToken(p.tokenPayload(), p.preview.ExpiresAt.UnixNano())
		if err != nil {
			return Preview{}, err
		}
	}
	return p.preview, nil
}

func (s *Service) SyncAll(ctx context.Context, key, certID string, in SyncAllInput) (Reply, error) {
	return s.mutate(ctx, key, "sync_all", certID, in, func() (change, error) {
		p, err := s.proposeSyncAll(ctx, s.db, certID, in)
		if err != nil {
			return change{}, err
		}
		if len(p.preview.Blockers) > 0 {
			return change{}, conflict(p.preview.Blockers[0])
		}
		if err := s.verifyToken(in.ConfirmToken, p.tokenPayload()); err != nil {
			return change{}, err
		}
		res := SyncAllResult{Items: make([]BatchItem, 0, len(p.entries))}
		return change{
			status:   202,
			scopeID:  certID,
			result:   &res,
			wakeTask: true,
			apply: func(tx *sql.Tx) error {
				live, err := s.proposeSyncAll(ctx, tx, certID, in)
				if err != nil {
					return err
				}
				if len(live.preview.Blockers) > 0 {
					return conflict(live.preview.Blockers[0])
				}
				if err := s.verifyToken(in.ConfirmToken, live.tokenPayload()); err != nil {
					return err
				}
				nowStr := stamp(s.now())
				res.Items = res.Items[:0]
				for _, e := range live.entries {
					item := BatchItem{ServerID: e.row.ServerID, TargetID: e.row.ID}
					if !e.eligible {
						item.Reason = e.reason
						res.Items = append(res.Items, item)
						continue
					}
					taskID, err := insertSyncTaskTx(ctx, tx, newSyncTaskSpec{
						targetID:        e.row.ID,
						targetRevision:  e.row.Revision,
						cert:            live.cert,
						srv:             e.srv,
						identity:        e.row.Identity,
						dirIdentity:     e.row.DirectoryIdentity,
						trigger:         TriggerManual,
						pub:             live.pub,
						versionID:       live.cert.Current,
						beforeVersionID: e.row.VerifiedVersionID,
						now:             nowStr,
					})
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=? AND publication_seq<=?`, e.row.ID, live.pub.Seq); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET last_task_id=?, updated_at=? WHERE id=?`, taskID, nowStr, e.row.ID); err != nil {
						return err
					}
					item.TaskID = taskID
					res.Items = append(res.Items, item)
				}
				return nil
			},
		}, nil
	})
}

func (s *Service) Reconcile(ctx context.Context, key, certID, targetID string, in ReconcileInput) (Reply, error) {
	if in.Revision < 1 {
		return Reply{}, invalid("revision")
	}
	return s.mutate(ctx, key, "reconcile_target", targetID, in, func() (change, error) {
		var receipt TaskReceipt
		return change{
			status:   202,
			scopeID:  targetID,
			result:   &receipt,
			wakeTask: true,
			apply: func(tx *sql.Tx) error {
				rows, err := queryTargetRows(ctx, tx, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					return missing("certificate_sync_target", targetID)
				}
				r := rows[0]
				if r.Revision != in.Revision {
					return conflict("revision_changed")
				}
				if r.Frozen {
					return conflictDetails("needs_review", "平台恢复后授权已冻结，不能通过核实自动恢复，请解除关系后重新添加", nil)
				}
				if !r.NeedsReview {
					return conflict("not_reconcilable")
				}
				if r.ActiveTaskID != "" {
					return busy(r.ActiveTaskID)
				}
				var deleting bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=? AND status='running')`, r.ServerID).Scan(&deleting); err != nil {
					return err
				}
				if deleting {
					return busy("")
				}
				srv, err := readServerTx(ctx, tx, r.ServerID)
				if err != nil {
					return err
				}
				cert, err := readCertMeta(ctx, tx, certID)
				if err != nil {
					return err
				}
				liveIdent, err := buildIdentity(srv, cert.DirectoryName)
				if err != nil || liveIdent != r.Identity || strings.TrimSpace(srv.HostKeyFingerprint) == "" {
					return conflict("identity_changed")
				}
				// Find the unresolved task's evidence to know what version/operation was in flight.
				var origTaskID, origOpID, origPubID, origEvidenceRaw string
				var origPubSeq int64
				var origVersionID, origBeforeID *string
				err = tx.QueryRowContext(ctx, `
					SELECT task_id, operation_id, publication_id, publication_seq, version_id, before_version_id, evidence_json
					FROM certificate_sync_tasks
					WHERE target_id=? AND trigger<>'reconcile' AND result='needs_review'
					ORDER BY created_at DESC, rowid DESC
					LIMIT 1`, targetID,
				).Scan(&origTaskID, &origOpID, &origPubID, &origPubSeq, &origVersionID, &origBeforeID, &origEvidenceRaw)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				var origEvidence TaskEvidence
				if origEvidenceRaw != "" {
					_ = json.Unmarshal([]byte(origEvidenceRaw), &origEvidence)
				}
				dirIdentity := origEvidence.DirectoryIdentity
				if dirIdentity == "" {
					dirIdentity = r.DirectoryIdentity
				}
				expectedVersion := origVersionID
				if expectedVersion == nil {
					expectedVersion = cert.Current
				}
				beforeVersion := origBeforeID
				if beforeVersion == nil {
					beforeVersion = r.VerifiedVersionID
				}
				pub := publicationInfo{ID: origPubID, Seq: origPubSeq, VersionID: value(expectedVersion)}
				if pub.ID == "" {
					pub, _ = currentPublication(ctx, tx, certID, expectedVersion)
				}
				nowStr := stamp(s.now())
				taskID, err := insertSyncTaskTx(ctx, tx, newSyncTaskSpec{
					targetID:         r.ID,
					targetRevision:   r.Revision,
					cert:             cert,
					srv:              srv,
					identity:         r.Identity,
					dirIdentity:      dirIdentity,
					trigger:          TriggerReconcile,
					stage:            StageReconcile,
					pub:              pub,
					versionID:        expectedVersion,
					beforeVersionID:  beforeVersion,
					reconcileTaskID:  origTaskID,
					reconcileOpID:    origOpID,
					prevDeliveryID:   origEvidence.PreviousDeliveryID,
					expectedDelivery: origEvidence.DeliveryID,
					expectedHashes:   origEvidence.ExpectedHashes,
					previousHashes:   origEvidence.PreviousHashes,
					now:              nowStr,
				})
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET last_task_id=?, updated_at=? WHERE id=?`, taskID, nowStr, r.ID); err != nil {
					return err
				}
				receipt.TaskID = taskID
				return nil
			},
		}, nil
	})
}

type newSyncTaskSpec struct {
	targetID         string
	targetRevision   int
	cert             certMeta
	srv              server.Server
	identity         IdentitySnapshot
	dirIdentity      string
	trigger          string
	stage            string
	pub              publicationInfo
	versionID        *string
	beforeVersionID  *string
	retryOf          *string
	reconcileTaskID  string
	reconcileOpID    string
	prevDeliveryID   string
	expectedDelivery string
	expectedHashes   map[string]string
	previousHashes   map[string]string
	now              string
}

func insertSyncTaskTx(ctx context.Context, tx *sql.Tx, spec newSyncTaskSpec) (string, error) {
	taskID := uuid.NewString()
	opID := uuid.NewString()
	stage := spec.stage
	if stage == "" {
		stage = StagePreflight
	}
	payload := map[string]any{
		"target_id":        spec.targetID,
		"certificate_id":   spec.cert.ID,
		"certificate_name": spec.cert.Name,
		"server_name":      spec.srv.Name,
		"directory":        spec.identity.Directory,
		"trigger":          spec.trigger,
		"version_id":       spec.versionID,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks(
			id, server_id, workload_id, action, status,
			payload_json, output, error_code, error_message,
			started_at, finished_at, created_at
		) VALUES(?, ?, NULL, ?, ?, ?, '', '', '', NULL, NULL, ?)`,
		taskID, spec.srv.ID, task.ActionCertificateSync, task.StatusPending, encode(payload), spec.now,
	); err != nil {
		return "", err
	}
	evidence := TaskEvidence{
		TargetRevision:     spec.targetRevision,
		Identity:           spec.identity,
		DirectoryIdentity:  spec.dirIdentity,
		ExpectedHashes:     spec.expectedHashes,
		PreviousHashes:     spec.previousHashes,
		PreviousDeliveryID: spec.prevDeliveryID,
		DeliveryID:         spec.expectedDelivery,
		ReconcileTaskID:    spec.reconcileTaskID,
		ReconcileOpID:      spec.reconcileOpID,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO certificate_sync_tasks(
			task_id, target_id, certificate_id, certificate_name,
			server_id, server_name, directory, trigger,
			publication_id, publication_seq, version_id, before_version_id,
			retry_of, stage, result, reason, notification_state,
			operation_id, write_started, active, evidence_json, created_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', 'not_required', ?, 0, 1, ?, ?, ?)`,
		taskID, spec.targetID, spec.cert.ID, spec.cert.Name,
		spec.srv.ID, spec.srv.Name, spec.identity.Directory, spec.trigger,
		spec.pub.ID, spec.pub.Seq, spec.versionID, spec.beforeVersionID,
		spec.retryOf, stage, opID, encode(evidence), spec.now, spec.now,
	); err != nil {
		return "", busy("")
	}
	return taskID, nil
}

func readServerTx(ctx context.Context, q queryer, serverID string) (server.Server, error) {
	var s server.Server
	var useSudo, monitorEnabled int
	err := q.QueryRowContext(ctx, `
		SELECT id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
			host_key_fingerprint, use_sudo, managed_root, monitor_enabled, monitor_interval_sec,
			status, last_error, created_at, updated_at
		FROM servers WHERE id=?`, serverID,
	).Scan(
		&s.ID, &s.Name, &s.Host, &s.Port, &s.Username, &s.AuthType, &s.SSHSecret, &s.SSHPassphrase,
		&s.HostKeyFingerprint, &useSudo, &s.ManagedRoot, &monitorEnabled, &s.MonitorIntervalSec,
		&s.Status, &s.LastError, &s.CreatedAt, &s.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return s, missing("server", serverID)
	}
	if err != nil {
		return s, err
	}
	s.UseSudo = useSudo != 0
	s.MonitorEnabled = monitorEnabled != 0
	return s, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
