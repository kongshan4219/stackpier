package certificate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
)

func (s *Service) execute(parent context.Context, id string) {
	r, err := readRun(parent, s.db, id)
	if err != nil || r.Status != "running" && r.Status != "pending" {
		return
	}
	now := s.now()
	r.Status = "running"
	if r.StartedAt == nil {
		r.StartedAt = &now
	}
	if err = s.save(parent, s.db, r); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	var progressMu sync.Mutex
	progress := func(domain, stage, status string) {
		progressMu.Lock()
		defer progressMu.Unlock()
		r.Stage = stage
		r.Stages = append(r.Stages, Stage{domain, stage, status})
		if s.save(ctx, s.db, r) != nil {
			cancel()
		}
	}
	s.perform(ctx, r, progress)
	if parent.Err() != nil {
		return
	} // The persisted running row owns recovery.
	if r.Status == "running" {
		r.Status = "succeeded"
	}
	ended := s.now()
	r.EndedAt = &ended
	stageStatus := r.Status
	if r.Reason == "cleanup_failed" && r.Status == "succeeded" {
		stageStatus = "failed"
	}
	r.Stages = append(r.Stages, Stage{"", r.Stage, stageStatus})
	_ = s.finish(parent, r)
}

func (s *Service) perform(ctx context.Context, r *execution, progress func(string, string, string)) {
	if r.NotificationOnly {
		s.retryNotification(ctx, r)
		return
	}
	if r.CertificateID == nil {
		progress("", "account", "running")
		if err := s.issuer.ContinueAccount(ctx, value(r.AccountID)); err != nil {
			r.Status, r.Reason = "failed", "ca_rejected"
			var ae *apperr.AppError
			if errors.As(err, &ae) && ae.Code == apperr.CodeCertificateUnavailable {
				r.Status, r.Reason = "needs_review", "key_unavailable"
			} else {
				r.RetryableStages = []string{"account"}
			}
		}
		return
	}
	if r.CleanupOnly {
		s.cleanup(ctx, r)
		return
	}
	// File journal takes precedence over any CA request, including after a
	// crash in the window between the directory exchange and database commit.
	if vid, err := s.files.Recover(ctx, r.OriginalID); !errors.Is(err, sql.ErrNoRows) {
		r.Stage = "publish"
		s.published(r, vid, err)
		return
	}
	d := r.Definition
	c, err := readRecord(ctx, s.db, d.ID)
	if err != nil || c.Revision != d.Revision || value(c.Current) != value(r.BeforeVersionID) {
		r.review("identity_changed")
		return
	}
	state, identity, err := s.files.Inspect(ctx, d.ID, d.DirectoryName)
	if err != nil || identity != r.Identity || state != "unpublished" && state != "consistent" {
		r.review("path_conflict")
		return
	}
	if r.Operation == "check" && !r.Due {
		r.Status = "skipped"
		return
	}
	if r.VerifyOnly {
		// Without an order or a file intent there is nothing to reconcile.
		// In particular, a restored preflight is not authority to create an order.
		var exists bool
		if e := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM certificate_orders WHERE run_id=?)", r.OriginalID).Scan(&exists); e != nil {
			r.review("outcome_unknown")
			return
		}
		if !exists {
			r.Status = "skipped"
			return
		}
	}
	if err = s.files.Supported(); err != nil {
		if errors.Is(err, material.ErrKey) {
			r.review("key_unavailable")
		} else if errors.Is(err, material.ErrTrust) {
			r.review("public_roots_unavailable")
		} else {
			r.review("publish_unsupported")
		}
		return
	}
	op := material.Operation{RunID: r.OriginalID, CertificateID: d.ID, Directory: d.DirectoryName, Identity: r.Identity, Revision: d.Revision, Domains: d.domains()}
	switch r.Operation {
	case "delete":
		progress("", "delete", "running")
		s.published(r, "", s.files.Delete(ctx, op))
		return
	case "delete_version":
		progress("", "delete", "running")
		s.published(r, "", s.files.DeleteVersion(ctx, op, r.VersionID))
		return
	case "restore":
		progress("", "publish", "running")
		vid, e := s.files.Restore(ctx, op, r.VersionID)
		s.published(r, vid, e)
		return
	}
	var in material.Input
	source := "import"
	if r.Operation == "import" {
		var sealed []byte
		if err = s.db.QueryRowContext(ctx, "SELECT sealed_input FROM certificate_runs WHERE id=?", r.OriginalID).Scan(&sealed); err != nil {
			r.review("outcome_unknown")
			return
		}
		plain, e := s.files.Open("import", r.OriginalID, sealed)
		if e != nil || json.Unmarshal(plain, &in) != nil {
			r.review("key_unavailable")
			return
		}
	} else {
		source = "acme"
		if err = s.transaction(ctx, func(tx *sql.Tx) error { return s.issuer.Check(tx, r.Plan) }); err != nil {
			s.providerBlocked(ctx, r, "credential_denied")
			return
		}
		result, e := s.issuer.Issue(ctx, r.OriginalID, r.Plan, progress)
		r.ProviderNotBefore = result.RetryAfter
		if result.CleanupState != "" {
			r.CleanupState = result.CleanupState
		}
		if e != nil {
			switch result.Reason {
			case "provider_unavailable", "dns_timeout", "dns_query_timeout", "dns_query_failed", "rate_limited":
				r.fail(result.Reason, s.now(), result.RetryAfter)
			case "ca_rejected", "invalid_material":
				r.Status, r.Reason = "failed", result.Reason
			case "credential_denied", "key_unavailable", "identity_changed":
				s.providerBlocked(ctx, r, result.Reason)
			default:
				r.review("outcome_unknown")
			}
			return
		}
		in = material.Input{FullchainPEM: result.FullchainPEM, PrivateKeyPEM: result.PrivateKeyPEM}
		if err = s.transaction(ctx, func(tx *sql.Tx) error { return s.issuer.Check(tx, r.Plan) }); err != nil {
			r.review("identity_changed")
			return
		}
	}
	progress("", "validate", "running")
	var exact []string
	if source == "acme" {
		exact = op.Domains
	}
	candidate, e := s.files.Validate(in, exact)
	if e != nil || source == "acme" && candidate.KeyAlgorithm != d.KeyAlgorithm {
		r.Status, r.Reason = "failed", "invalid_material"
		return
	}
	progress("", "validate", "succeeded")
	progress("", "publish", "running")
	vid, e := s.files.Publish(ctx, op, source, in)
	s.published(r, vid, e)
}

// A rejected preflight has no external effects to reconcile. Keep the
// failure visible, while allowing the user to correct the configuration.
func (s *Service) providerBlocked(ctx context.Context, r *execution, reason string) {
	var intent bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_orders WHERE run_id=?)
 OR EXISTS(SELECT 1 FROM certificate_file_operations WHERE run_id=?)`, r.OriginalID, r.OriginalID).Scan(&intent)
	if err != nil || intent {
		r.review(reason)
		return
	}
	r.Status, r.Reason = "failed", reason
}

func (r *execution) review(reason string) {
	r.Status = "needs_review"
	r.Reason = reason
	r.NextRetryAt = nil
	r.RetryableStages = []string{}
}

func (r *execution) fail(reason string, now, earliest time.Time) {
	if r.ProviderNotBefore.After(earliest) {
		earliest = r.ProviderNotBefore
	}
	r.ProviderNotBefore = earliest
	r.Status = "failed"
	r.Reason = reason
	r.RetryableStages = []string{r.Stage}
	t := retryAt(now, r.Attempt, earliest)
	r.NextRetryAt = &t
}

func (s *Service) published(r *execution, vid string, err error) {
	if err != nil {
		if vid != "" {
			// The publisher only returns an ID alongside an error once
			// the new current directory and version are committed. Resume
			// the file journal to remove old staging, never order again.
			r.AfterVersionID = &vid
			r.fail("file_cleanup_failed", s.now(), time.Time{})
			r.Status = "succeeded"
			return
		}
		switch {
		case errors.Is(err, material.ErrKey):
			r.review("key_unavailable")
		case errors.Is(err, material.ErrConflict), errors.Is(err, material.ErrProtected):
			r.review("path_conflict")
		case errors.Is(err, material.ErrInvalid):
			r.Status, r.Reason = "failed", "invalid_material"
		case errors.Is(err, material.ErrUnknown):
			r.review("outcome_unknown")
		default:
			r.fail("publish_failed", s.now(), time.Time{})
		}
		return
	}
	r.AfterVersionID = optional(vid)
	if vid != "" && vid == value(r.BeforeVersionID) {
		r.Status = "skipped"
	}
	if r.CleanupState == "needs_review" || r.CleanupState == "pending" {
		r.Stages = append(r.Stages, Stage{"", "publish", "succeeded"})
		r.Stage = "cleanup"
		if r.CleanupState == "needs_review" {
			r.review("cleanup_failed")
		} else {
			r.fail("cleanup_failed", s.now(), time.Time{})
			r.Status = "succeeded"
		}
	}
}

func (s *Service) cleanup(ctx context.Context, r *execution) {
	r.Stage = "cleanup"
	state, earliest, err := s.issuer.CleanupWithRetry(ctx, r.OriginalID)
	r.ProviderNotBefore = earliest
	r.CleanupState = state
	if state == "needs_review" {
		r.review("cleanup_failed")
		return
	}
	if err != nil || state == "pending" {
		r.fail("cleanup_failed", s.now(), earliest)
	}
}

func (s *Service) finish(ctx context.Context, r *execution) error {
	if r.Status == "failed" && (r.Reason == "ca_rejected" || r.Reason == "invalid_material") {
		// Terminal orders can still own TXT records. Keep the original
		// failure in the audit and retry only the outstanding records.
		if r.CleanupState == "pending" || r.CleanupState == "needs_review" {
			r.Stage = "cleanup"
			if r.CleanupState == "pending" {
				r.fail(r.Reason, s.now(), time.Time{})
			} else {
				r.review(r.Reason)
			}
			r.Stages = append(r.Stages, Stage{"", "cleanup", r.CleanupState})
		}
	}
	var v *material.Version
	if r.CertificateID != nil && r.Operation != "delete" {
		vid := value(r.AfterVersionID)
		if vid == "" {
			vid = value(r.BeforeVersionID)
		}
		if vid != "" {
			if actual, e := s.Version(ctx, *r.CertificateID, vid); e == nil {
				v = &actual
			}
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if r.CleanupOnly && r.Status == "succeeded" {
			for p := r; p.CleanupOnly && p.ParentRunID != nil; {
				parent, e := readRun(ctx, tx, *p.ParentRunID)
				if e != nil {
					return e
				}
				parent.CleanupState = r.CleanupState
				if e = s.save(ctx, tx, parent); e != nil {
					return e
				}
				p = parent
			}
		}
		if r.Operation == "delete" && r.Status == "succeeded" {
			if _, err := tx.ExecContext(ctx, `UPDATE certificate_runs SET data_json=json_remove(data_json,'$.Definition','$.Plan','$.Identity','$.OriginalID','$.VersionID','$.Operation','$.next_retry_at'),sealed_input=NULL WHERE certificate_id=?`, r.CertificateID); err != nil {
				return err
			}
			r.Definition = Definition{}
			r.Identity, r.OriginalID = "", ""
		} else if r.CertificateID != nil && !r.NotificationOnly {
			if err := s.events(ctx, tx, r, v); err != nil {
				return err
			}
		}
		if r.Operation == "import" && (r.Status == "succeeded" || r.Status == "skipped" || r.Reason == "invalid_material") {
			if _, err := tx.ExecContext(ctx, "UPDATE certificate_runs SET sealed_input=NULL WHERE id=?", r.OriginalID); err != nil {
				return err
			}
		}
		return s.save(ctx, tx, r)
	})
}
