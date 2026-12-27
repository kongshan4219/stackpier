package certsync

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
)

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// RemoteDriver abstracts the controlled target-side sync & read-only reconcile
// operations. Production uses sshRemoteDriver over remote.Executor and remote.Uploader.
type RemoteDriver interface {
	Sync(ctx context.Context, target remote.Target, req RemoteSyncRequest) (RemoteSyncResult, error)
	Reconcile(ctx context.Context, target remote.Target, req RemoteReconcileRequest) (RemoteReconcileResult, error)
}

type Service struct {
	db      *sql.DB
	files   *material.Store
	servers *server.Repository
	tasks   *task.Service
	exec    remote.Executor
	driver  RemoteDriver
	opts    Options
	wake    chan struct{}
	gate    sync.RWMutex
	stopped bool
	// Test hooks for deterministic fault injection and concurrency verification.
	BeforeTransfer func(ctx context.Context, taskID, targetID string) error
	BeforeSwitch   func(ctx context.Context, taskID, targetID string) error
}

func New(db *sql.DB, files *material.Store, servers *server.Repository, tasks *task.Service, exec remote.Executor, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = clock.Now
	}
	if opts.SyncTimeout <= 0 {
		opts.SyncTimeout = 2 * time.Minute
	}
	drv := opts.RemoteHook
	if drv == nil {
		drv = newSSHRemoteDriver(exec)
	}
	s := &Service{
		db:      db,
		files:   files,
		servers: servers,
		tasks:   tasks,
		exec:    exec,
		driver:  drv,
		opts:    opts,
		wake:    make(chan struct{}, 1),
	}
	if files != nil {
		files.OnPublish = s.Wake
	}
	if tasks != nil {
		tasks.AddRecoveryHook(s.RecoverTasks)
		tasks.AddCompletionListener(s.Wake)
	}
	return s
}

func (s *Service) StopAdmission() {
	s.gate.Lock()
	s.stopped = true
	s.gate.Unlock()
}

func (s *Service) Wake() {
	if s == nil || s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) now() time.Time { return s.opts.Now().In(clock.Location()) }

func stamp(t time.Time) string { return clock.FormatRFC3339(t) }

func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func parseTimePtr(raw *string) *time.Time {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *raw)
	if err != nil {
		t, err = time.Parse(time.RFC3339, *raw)
		if err != nil {
			return nil
		}
	}
	t = t.In(clock.Location())
	return &t
}

func targetDirectory(managedRoot, dirName string) (string, error) {
	root, err := server.ValidateManagedRoot(managedRoot)
	if err != nil {
		return "", err
	}
	canonical, err := material.Directory(dirName, "")
	if err != nil || canonical != dirName {
		return "", material.ErrInvalid
	}
	return path.Join(root, "cert", canonical), nil
}

func buildIdentity(srv server.Server, dirName string) (IdentitySnapshot, error) {
	if srv.Username != "root" || srv.UseSudo {
		return IdentitySnapshot{}, remote.RootRequired()
	}
	dir, err := targetDirectory(srv.ManagedRoot, dirName)
	if err != nil {
		return IdentitySnapshot{}, err
	}
	return IdentitySnapshot{
		ServerID:           srv.ID,
		Host:               srv.Host,
		Port:               srv.Port,
		Username:           srv.Username,
		HostKeyFingerprint: srv.HostKeyFingerprint,
		UseSudo:            srv.UseSudo,
		ManagedRoot:        srv.ManagedRoot,
		DirectoryName:      dirName,
		Directory:          dir,
	}, nil
}

type certMeta struct {
	ID            string
	Name          string
	DirectoryName string
	Revision      int
	Current       *string
	Pending       *string
	NotAfter      *time.Time
}

func readCertMeta(ctx context.Context, q queryer, certID string) (certMeta, error) {
	var c certMeta
	err := q.QueryRowContext(ctx, `
		SELECT id, name, directory_name, revision, current_version_id, pending_version_id
		FROM certificates WHERE id=?`, certID,
	).Scan(&c.ID, &c.Name, &c.DirectoryName, &c.Revision, &c.Current, &c.Pending)
	if errors.Is(err, sql.ErrNoRows) {
		return c, missing("certificate", certID)
	}
	if err != nil {
		return c, err
	}
	if c.Current != nil && *c.Current != "" {
		var raw string
		if err := q.QueryRowContext(ctx, `SELECT data_json FROM certificate_versions WHERE certificate_id=? AND id=?`, certID, *c.Current).Scan(&raw); err == nil {
			var v struct {
				NotAfter *time.Time `json:"not_after"`
			}
			if json.Unmarshal([]byte(raw), &v) == nil && v.NotAfter != nil {
				t := v.NotAfter.In(clock.Location())
				c.NotAfter = &t
			}
		}
	}
	return c, nil
}

type publicationInfo struct {
	ID        string
	Seq       int64
	VersionID string
}

func currentPublication(ctx context.Context, q queryer, certID string, currentVersion *string) (publicationInfo, error) {
	if currentVersion == nil || *currentVersion == "" {
		return publicationInfo{}, nil
	}
	var p publicationInfo
	err := q.QueryRowContext(ctx, `
		SELECT id, seq, version_id
		FROM certificate_publications
		WHERE certificate_id=?
		ORDER BY seq DESC
		LIMIT 1`, certID,
	).Scan(&p.ID, &p.Seq, &p.VersionID)
	if err == nil && p.VersionID == *currentVersion {
		return p, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return publicationInfo{}, err
	}
	// Legacy M8 certificate published before M9 migration.
	return publicationInfo{
		ID:        "v:" + *currentVersion,
		Seq:       0,
		VersionID: *currentVersion,
	}, nil
}

type targetRow struct {
	ID                    string
	CertificateID         string
	CertificateName       string
	DirectoryName         string
	ServerID              string
	ServerName            string
	Revision              int
	AutoSync              bool
	Identity              IdentitySnapshot
	DirectoryIdentity     string
	CurrentVersionID      *string
	NotAfter              *time.Time
	VerifiedVersionID     *string
	VerifiedAt            *string
	VerifiedPublicationID string
	LastTaskID            *string
	LastAttemptAt         *string
	LastPublicationID     string
	LastResult            string
	NeedsReview           bool
	Frozen                bool
	Reason                string
	ActiveTaskID          string
}

func deriveState(r targetRow, curPub publicationInfo) (string, *string) {
	if r.Frozen {
		reason := ReasonAuthorizationFrozen
		return StateNeedsReview, &reason
	}
	if r.NeedsReview {
		reason := r.Reason
		if reason == "" {
			reason = ReasonOutcomeUnknown
		}
		return StateNeedsReview, &reason
	}
	if r.ActiveTaskID != "" {
		return StateSyncing, nil
	}
	if r.CurrentVersionID == nil || *r.CurrentVersionID == "" {
		return StateWaiting, nil
	}
	if r.LastPublicationID == curPub.ID && (r.LastResult == ResultFailed || r.LastResult == ResultRolledBack) {
		return StateFailed, optional(r.Reason)
	}
	if r.VerifiedVersionID != nil && *r.VerifiedVersionID == *r.CurrentVersionID &&
		(r.VerifiedPublicationID == curPub.ID || r.LastResult == ResultSynced || r.LastResult == ResultUnchanged) {
		return StateSynced, nil
	}
	return StatePending, nil
}

func (r targetRow) toDTO(curPub publicationInfo) Target {
	state, reason := deriveState(r, curPub)
	return Target{
		ID:                r.ID,
		Revision:          r.Revision,
		CertificateID:     r.CertificateID,
		CertificateName:   r.CertificateName,
		ServerID:          r.ServerID,
		ServerName:        r.ServerName,
		Directory:         r.Identity.Directory,
		AutoSync:          r.AutoSync,
		CurrentVersionID:  r.CurrentVersionID,
		NotAfter:          r.NotAfter,
		VerifiedVersionID: r.VerifiedVersionID,
		VerifiedAt:        parseTimePtr(r.VerifiedAt),
		State:             state,
		LastTaskID:        r.LastTaskID,
		LastAttemptAt:     parseTimePtr(r.LastAttemptAt),
		Reason:            reason,
	}
}

func queryTargetRows(ctx context.Context, q queryer, where string, args ...any) ([]targetRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT
			t.id, t.certificate_id, c.name, c.directory_name,
			t.server_id, s.name, t.revision, t.auto_sync,
			t.target_identity_json, t.directory_identity,
			c.current_version_id,
			t.verified_version_id, t.verified_at, t.verified_publication_id,
			t.last_task_id, t.last_attempt_at, t.last_publication_id, t.last_result,
			t.needs_review, t.frozen, t.reason,
			coalesce((SELECT st.task_id FROM certificate_sync_tasks st WHERE st.target_id=t.id AND st.active=1 LIMIT 1), '')
		FROM certificate_sync_targets t
		JOIN certificates c ON c.id = t.certificate_id
		JOIN servers s ON s.id = t.server_id
		`+where+`
		ORDER BY s.name ASC, c.name ASC, t.id ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]targetRow, 0)
	for rows.Next() {
		var r targetRow
		var autoInt, reviewInt, frozenInt int
		var identRaw string
		if err := rows.Scan(
			&r.ID, &r.CertificateID, &r.CertificateName, &r.DirectoryName,
			&r.ServerID, &r.ServerName, &r.Revision, &autoInt,
			&identRaw, &r.DirectoryIdentity,
			&r.CurrentVersionID,
			&r.VerifiedVersionID, &r.VerifiedAt, &r.VerifiedPublicationID,
			&r.LastTaskID, &r.LastAttemptAt, &r.LastPublicationID, &r.LastResult,
			&reviewInt, &frozenInt, &r.Reason, &r.ActiveTaskID,
		); err != nil {
			return nil, err
		}
		r.AutoSync = autoInt != 0
		r.NeedsReview = reviewInt != 0
		r.Frozen = frozenInt != 0
		_ = json.Unmarshal([]byte(identRaw), &r.Identity)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].CurrentVersionID != nil && *out[i].CurrentVersionID != "" {
			var raw string
			if err := q.QueryRowContext(ctx, `SELECT data_json FROM certificate_versions WHERE certificate_id=? AND id=?`, out[i].CertificateID, *out[i].CurrentVersionID).Scan(&raw); err == nil {
				var v struct {
					NotAfter *time.Time `json:"not_after"`
				}
				if json.Unmarshal([]byte(raw), &v) == nil && v.NotAfter != nil {
					t := v.NotAfter.In(clock.Location())
					out[i].NotAfter = &t
				}
			}
		}
	}
	return out, nil
}

func (s *Service) ListByCertificate(ctx context.Context, certID string) ([]Target, error) {
	if _, err := readCertMeta(ctx, s.db, certID); err != nil {
		return nil, err
	}
	rows, err := queryTargetRows(ctx, s.db, "WHERE t.certificate_id=?", certID)
	if err != nil {
		return nil, err
	}
	out := make([]Target, 0, len(rows))
	var curPub publicationInfo
	if len(rows) > 0 {
		curPub, err = currentPublication(ctx, s.db, certID, rows[0].CurrentVersionID)
		if err != nil {
			return nil, err
		}
	}
	for _, r := range rows {
		out = append(out, r.toDTO(curPub))
	}
	return out, nil
}

func (s *Service) ListByServer(ctx context.Context, serverID string) ([]Target, error) {
	if _, err := s.servers.GetByID(ctx, serverID); err != nil {
		if errors.Is(err, server.ErrNotFound) {
			return nil, missing("server", serverID)
		}
		return nil, err
	}
	rows, err := queryTargetRows(ctx, s.db, "WHERE t.server_id=?", serverID)
	if err != nil {
		return nil, err
	}
	out := make([]Target, 0, len(rows))
	pubCache := map[string]publicationInfo{}
	for _, r := range rows {
		pub, ok := pubCache[r.CertificateID]
		if !ok {
			pub, err = currentPublication(ctx, s.db, r.CertificateID, r.CurrentVersionID)
			if err != nil {
				return nil, err
			}
			pubCache[r.CertificateID] = pub
		}
		out = append(out, r.toDTO(pub))
	}
	return out, nil
}

func (s *Service) Request(ctx context.Context, key string) (RequestReceipt, error) {
	uid, err := uuid.Parse(key)
	if err != nil || uid == uuid.Nil || uid.String() != key {
		return RequestReceipt{}, invalid("key")
	}
	var status int
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT status, data_json FROM certificate_sync_requests WHERE key=?`, key).Scan(&status, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return RequestReceipt{Status: 0}, nil
	}
	if err != nil {
		return RequestReceipt{}, err
	}
	return RequestReceipt{Status: status, Data: json.RawMessage(raw)}, nil
}

type change struct {
	status   int
	scopeID  string
	result   any
	apply    func(*sql.Tx) error
	wakeTask bool
}

func (s *Service) mutate(ctx context.Context, key, action, scopeID string, input any, prepare func() (change, error)) (Reply, error) {
	uid, err := uuid.Parse(key)
	if err != nil || uid == uuid.Nil || uid.String() != key {
		return Reply{}, invalid("Idempotency-Key")
	}
	digest, err := s.files.Digest([]byte(encode([]any{"cert_sync_request", key, action, scopeID, input})))
	if err != nil {
		return Reply{}, unavailable("key_unavailable")
	}
	replay := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) (Reply, bool, error) {
		var reply Reply
		var saved, raw string
		err := q.QueryRowContext(ctx, `SELECT digest, status, data_json FROM certificate_sync_requests WHERE key=?`, key).Scan(&saved, &reply.Status, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return reply, false, nil
		}
		if err != nil {
			return reply, false, err
		}
		if !hmac.Equal([]byte(saved), []byte(digest)) {
			return Reply{}, false, conflict("idempotency_key")
		}
		reply.Data = json.RawMessage(raw)
		return reply, true, nil
	}
	if res, ok, err := replay(s.db); ok || err != nil {
		return res, err
	}
	ch, err := prepare()
	if err != nil {
		if res, ok, rerr := replay(s.db); ok || rerr != nil {
			return res, rerr
		}
		return Reply{}, err
	}
	s.gate.RLock()
	defer s.gate.RUnlock()
	if s.stopped {
		return Reply{}, unavailable("stopping")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Reply{}, err
	}
	defer tx.Rollback()
	if res, ok, err := replay(tx); ok || err != nil {
		return res, err
	}
	if err := ch.apply(tx); err != nil {
		return Reply{}, err
	}
	raw, err := json.Marshal(ch.result)
	if err != nil {
		return Reply{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO certificate_sync_requests(key, action, scope_id, digest, status, data_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		key, action, ch.scopeID, digest, ch.status, string(raw), stamp(s.now()),
	); err != nil {
		return Reply{}, err
	}
	if err := tx.Commit(); err != nil {
		return Reply{}, err
	}
	if ch.wakeTask && s.tasks != nil {
		s.tasks.NotifyPending()
	}
	s.Wake()
	return Reply{Status: ch.status, Data: raw}, nil
}

func (s *Service) enter() (func(), bool) {
	if s.opts.Enter == nil {
		return func() {}, true
	}
	return s.opts.Enter()
}
