package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
)

// Default runtime parameters for 7x24 host metric collection, backoff, and retention.
const (
	DefaultSampleTimeout           = 10 * time.Second
	DefaultRetentionDays           = 7
	DefaultOfflineFailureThreshold = 3
	DefaultMaxBackoff              = 5 * time.Minute
	DefaultTickInterval            = 1 * time.Second
	DefaultCleanupInterval         = 1 * time.Hour

	dbWriteTimeout = 5 * time.Second
)

// ServerStore abstracts the server inventory persistence operations required by monitor.Service.
// *server.Repository satisfies this interface directly.
type ServerStore interface {
	List(ctx context.Context) ([]server.Server, error)
	GetByID(ctx context.Context, id string) (server.Server, error)
	LearnHostKeyFingerprint(ctx context.Context, id, expectedHost string, expectedPort int, fingerprint, updatedAt string) error
	MarkOnlineForEndpoint(ctx context.Context, id, expectedHost string, expectedPort int, lastSeenAt, updatedAt string) error
	MarkOfflineForEndpoint(ctx context.Context, id, expectedHost string, expectedPort int, lastError, updatedAt string) error
}

var _ ServerStore = (*server.Repository)(nil)

// Options configures timeouts, retention, offline threshold, backoff, and scheduling intervals.
type Options struct {
	SampleTimeout           time.Duration
	RetentionDays           int
	OfflineFailureThreshold int
	MaxBackoff              time.Duration
	TickInterval            time.Duration
	CleanupInterval         time.Duration
	Now                     func() time.Time
	Logger                  *slog.Logger
}

type serverEndpoint struct {
	host string
	port int
}

type serverState struct {
	endpoint            serverEndpoint
	prevCPU             *CPUSnapshot
	prevNet             *NetSnapshot
	consecutiveFailures int
	nextRunAt           time.Time
}

// Service orchestrates 7x24 remote host metric collection, offline detection with exponential
// backoff, retention cleanup, and latest/historical metric queries.
type Service struct {
	repo    *Repository
	servers ServerStore
	exec    remote.Executor
	opts    Options

	mu       sync.Mutex
	states   map[string]*serverState
	inFlight map[string]struct{}
}

// NewService constructs a monitor Service with default values applied for any zero/non-positive options.
func NewService(repo *Repository, servers ServerStore, exec remote.Executor, opts Options) *Service {
	if opts.SampleTimeout <= 0 {
		opts.SampleTimeout = DefaultSampleTimeout
	}
	if opts.RetentionDays <= 0 {
		opts.RetentionDays = DefaultRetentionDays
	}
	if opts.OfflineFailureThreshold <= 0 {
		opts.OfflineFailureThreshold = DefaultOfflineFailureThreshold
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = DefaultMaxBackoff
	}
	if opts.TickInterval <= 0 {
		opts.TickInterval = DefaultTickInterval
	}
	if opts.CleanupInterval <= 0 {
		opts.CleanupInterval = DefaultCleanupInterval
	}
	if opts.Now == nil {
		opts.Now = clock.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	return &Service{
		repo:     repo,
		servers:  servers,
		exec:     exec,
		opts:     opts,
		states:   make(map[string]*serverState),
		inFlight: make(map[string]struct{}),
	}
}

// GetLatest returns the most recent metric sample for serverID.
// Missing servers return 404 NOT_FOUND; existing servers with no samples yet return (nil, nil).
func (s *Service) GetLatest(ctx context.Context, serverID string) (*MetricSample, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.servers == nil || s.repo == nil {
		return nil, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "monitor service is not configured", nil)
	}

	if _, err := s.servers.GetByID(ctx, serverID); err != nil {
		if errors.Is(err, server.ErrNotFound) {
			return nil, serverNotFoundError(serverID)
		}
		return nil, err
	}

	return s.repo.GetLatest(ctx, serverID)
}

// QueryHistory validates server existence and time-range/step query parameters, fetches samples
// in Asia/Shanghai (+08:00) RFC 3339 order, and optionally downsamples into fixed-width buckets.
func (s *Service) QueryHistory(ctx context.Context, serverID, fromRaw, toRaw, stepRaw string) ([]MetricSample, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.servers == nil || s.repo == nil {
		return nil, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "monitor service is not configured", nil)
	}

	if _, err := s.servers.GetByID(ctx, serverID); err != nil {
		if errors.Is(err, server.ErrNotFound) {
			return nil, serverNotFoundError(serverID)
		}
		return nil, err
	}

	q, err := ParseHistoryParams(fromRaw, toRaw, stepRaw, s.now())
	if err != nil {
		return nil, err
	}

	fromRFC3339, toRFC3339, ok := q.SQLiteBounds()
	if !ok {
		return make([]MetricSample, 0), nil
	}

	samples, err := s.repo.ListRange(ctx, serverID, fromRFC3339, toRFC3339)
	if err != nil {
		return nil, err
	}
	if q.Step > 0 {
		return Downsample(samples, q.Step), nil
	}
	if samples == nil {
		return make([]MetricSample, 0), nil
	}
	return samples, nil
}

// CollectOnce performs a single SSH metric probe for srv, computes CPU/network deltas against
// endpoint-bound snapshots, persists the sample and server online/offline state, and updates
// backoff scheduling. Parent context cancellation aborts cleanly without counting failures or
// marking an online server offline.
func (s *Service) CollectOnce(ctx context.Context, srv server.Server) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.repo == nil || s.servers == nil || s.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "monitor service dependencies are not configured", nil)
	}

	ep := serverEndpoint{host: srv.Host, port: srv.Port}
	prevCPU, prevNet := s.prepareCollectionSnapshots(srv.ID, ep)
	return s.collectOnce(ctx, srv, ep, prevCPU, prevNet)
}

func (s *Service) collectOnce(
	ctx context.Context,
	srv server.Server,
	ep serverEndpoint,
	prevCPU *CPUSnapshot,
	prevNet *NetSnapshot,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.repo == nil || s.servers == nil || s.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "monitor service dependencies are not configured", nil)
	}

	if repo, ok := s.servers.(*server.Repository); ok {
		release, err := repo.Observe(ctx, srv.ID)
		if err != nil {
			return err
		}
		defer release()
		if _, err = repo.GetByID(ctx, srv.ID); err != nil {
			return err
		}
	}
	if srv.Username != "root" || srv.UseSudo {
		return remote.RootRequired()
	}
	cmd := BuildMetricCommand(prevCPU == nil)
	sampleCtx, sampleCancel := context.WithTimeout(ctx, s.opts.SampleTimeout)
	defer sampleCancel()

	target := remote.Target{
		ServerID:           srv.ID,
		Host:               srv.Host,
		Port:               srv.Port,
		Username:           srv.Username,
		AuthType:           srv.AuthType,
		Secret:             srv.SSHSecret,
		Passphrase:         srv.SSHPassphrase,
		HostKeyFingerprint: srv.HostKeyFingerprint,
		UseSudo:            srv.UseSudo,
		OnHostKeyLearned: func(_ context.Context, fingerprint string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			fp := strings.TrimSpace(fingerprint)
			if fp == "" {
				return errors.New("remote server returned an empty host key fingerprint")
			}
			dbCtx, dbCancel := context.WithTimeout(ctx, dbWriteTimeout)
			defer dbCancel()
			nowRFC3339 := clock.FormatRFC3339(s.now())
			return s.servers.LearnHostKeyFingerprint(dbCtx, srv.ID, srv.Host, srv.Port, fp, nowRFC3339)
		},
	}

	res, err := s.exec.Exec(sampleCtx, target, cmd)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if errors.Is(err, server.ErrEndpointChanged) || errors.Is(err, server.ErrNotFound) {
			s.clearStateIfEndpointMatches(srv.ID, ep)
			return err
		}
		var ae *apperr.AppError
		if errors.As(err, &ae) && ae.Code == apperr.CodeRemotePermissionDenied {
			if details, _ := ae.Details.(map[string]any); details["reason"] == "root_required" {
				if repo, ok := s.servers.(*server.Repository); ok {
					_ = repo.MarkRootRequiredForEndpoint(ctx, srv.ID, srv.Host, srv.Port, clock.FormatRFC3339(s.now()))
				}
				return err
			}
		}
		lastErr := s.formatCollectError(sampleCtx, err, srv)
		return s.recordFailure(ctx, srv, ep, lastErr)
	}

	if res.ExitCode != 0 {
		lastErr := fmt.Sprintf("remote metric probe exited with code %d", res.ExitCode)
		return s.recordFailure(ctx, srv, ep, lastErr)
	}

	raw, parseErr := ParseMetricOutput(res.Stdout)
	if parseErr != nil {
		s.opts.Logger.Warn("failed to parse remote metric probe output",
			slog.String("server_id", srv.ID),
			slog.String("host", srv.Host),
			slog.Int("port", srv.Port),
			slog.String("reason", redactSecrets(parseErr.Error(), srv.SSHSecret, srv.SSHPassphrase)),
		)
		return s.recordFailure(ctx, srv, ep, "failed to parse remote metric output")
	}

	collectedAt := s.now()
	sample, nextCPU, nextNet := ComputeSample(srv.ID, collectedAt, raw, prevCPU, prevNet)

	dbCtx, dbCancel, err := s.newDBWriteContext(ctx)
	if err != nil {
		return err
	}
	defer dbCancel()

	// Verify endpoint match and mark server online before inserting the metric sample so a
	// concurrent host/port change never stores a sample belonging to the old host.
	if err := s.servers.MarkOnlineForEndpoint(dbCtx, srv.ID, srv.Host, srv.Port, sample.CollectedAt, sample.CollectedAt); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, server.ErrEndpointChanged) || errors.Is(err, server.ErrNotFound) {
			s.clearStateIfEndpointMatches(srv.ID, ep)
			return err
		}
		reason := redactSecrets(err.Error(), srv.SSHSecret, srv.SSHPassphrase)
		s.bumpNextRunIfEndpointMatches(srv.ID, ep, collectedAt.Add(serverInterval(srv)))
		s.opts.Logger.Warn("failed to mark server online after metric collection",
			slog.String("server_id", srv.ID),
			slog.String("host", srv.Host),
			slog.Int("port", srv.Port),
			slog.String("reason", reason),
		)
		return errors.New(reason)
	}

	if _, err := s.repo.InsertSample(dbCtx, sample); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		reason := redactSecrets(err.Error(), srv.SSHSecret, srv.SSHPassphrase)
		s.bumpNextRunIfEndpointMatches(srv.ID, ep, collectedAt.Add(serverInterval(srv)))
		s.opts.Logger.Warn("failed to insert metric sample",
			slog.String("server_id", srv.ID),
			slog.String("host", srv.Host),
			slog.Int("port", srv.Port),
			slog.String("reason", reason),
		)
		return errors.New(reason)
	}

	s.commitSuccess(srv.ID, ep, nextCPU, nextNet, collectedAt.Add(serverInterval(srv)))
	return nil
}

// PurgeExpired deletes metric samples older than RetentionDays using an Asia/Shanghai (+08:00)
// RFC 3339 cutoff and returns the number of deleted rows.
func (s *Service) PurgeExpired(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.repo == nil {
		return 0, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "monitor repository is not configured", nil)
	}

	dbCtx, dbCancel, err := s.newDBWriteContext(ctx)
	if err != nil {
		return 0, err
	}
	defer dbCancel()

	cutoff := s.now().Add(-time.Duration(s.opts.RetentionDays) * 24 * time.Hour)
	cutoffRFC3339 := clock.FormatRFC3339(cutoff)

	deleted, err := s.repo.DeleteBefore(dbCtx, cutoffRFC3339)
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		s.opts.Logger.Info("purged expired metric samples",
			slog.Int64("deleted", deleted),
			slog.String("cutoff", cutoffRFC3339),
			slog.Int("retention_days", s.opts.RetentionDays),
		)
	}
	return deleted, nil
}

func (s *Service) now() time.Time {
	return s.opts.Now().In(clock.Location())
}

func (s *Service) newDBWriteContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, func() {}, err
	}
	dbCtx, cancel := context.WithTimeout(parent, dbWriteTimeout)
	return dbCtx, cancel, nil
}

func (s *Service) prepareCollectionSnapshots(serverID string, ep serverEndpoint) (*CPUSnapshot, *NetSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.states[serverID]
	if !ok || st.endpoint != ep {
		st = &serverState{endpoint: ep}
		s.states[serverID] = st
		return nil, nil
	}

	var prevCPU *CPUSnapshot
	if st.prevCPU != nil {
		c := *st.prevCPU
		prevCPU = &c
	}
	var prevNet *NetSnapshot
	if st.prevNet != nil {
		n := *st.prevNet
		prevNet = &n
	}
	return prevCPU, prevNet
}

func (s *Service) commitSuccess(serverID string, ep serverEndpoint, nextCPU CPUSnapshot, nextNet NetSnapshot, nextRunAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := s.states[serverID]
	if st == nil || st.endpoint != ep {
		return
	}
	cpuCopy := nextCPU
	netCopy := nextNet
	st.prevCPU = &cpuCopy
	st.prevNet = &netCopy
	st.consecutiveFailures = 0
	st.nextRunAt = nextRunAt
}

func (s *Service) clearStateIfEndpointMatches(serverID string, ep serverEndpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if st := s.states[serverID]; st != nil && st.endpoint == ep {
		delete(s.states, serverID)
	}
}

func (s *Service) bumpNextRunIfEndpointMatches(serverID string, ep serverEndpoint, nextRunAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if st := s.states[serverID]; st != nil && st.endpoint == ep {
		st.nextRunAt = nextRunAt
	}
}

func (s *Service) rollbackFailure(serverID string, ep serverEndpoint, prevFailures int, prevNextRunAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if st := s.states[serverID]; st != nil && st.endpoint == ep {
		st.consecutiveFailures = prevFailures
		st.nextRunAt = prevNextRunAt
	}
}

func (s *Service) recordFailure(ctx context.Context, srv server.Server, ep serverEndpoint, lastErr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	nowTime := s.now()
	interval := serverInterval(srv)

	s.mu.Lock()
	st := s.states[srv.ID]
	if st == nil {
		s.mu.Unlock()
		return errors.New(lastErr)
	}
	if st.endpoint != ep {
		s.mu.Unlock()
		return server.ErrEndpointChanged
	}
	prevFailures := st.consecutiveFailures
	prevNextRunAt := st.nextRunAt
	st.consecutiveFailures++
	failures := st.consecutiveFailures
	delay := s.failureRetryDelay(interval, failures)
	st.nextRunAt = nowTime.Add(delay)
	s.mu.Unlock()

	markedOffline := false
	if failures >= s.opts.OfflineFailureThreshold {
		dbCtx, dbCancel, err := s.newDBWriteContext(ctx)
		if err != nil {
			s.rollbackFailure(srv.ID, ep, prevFailures, prevNextRunAt)
			return err
		}
		nowRFC3339 := clock.FormatRFC3339(nowTime)
		markErr := s.servers.MarkOfflineForEndpoint(dbCtx, srv.ID, srv.Host, srv.Port, lastErr, nowRFC3339)
		dbCancel()

		if markErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				s.rollbackFailure(srv.ID, ep, prevFailures, prevNextRunAt)
				return ctxErr
			}
			if errors.Is(markErr, server.ErrEndpointChanged) || errors.Is(markErr, server.ErrNotFound) {
				s.clearStateIfEndpointMatches(srv.ID, ep)
				return markErr
			}
			s.opts.Logger.Warn("failed to mark server offline after metric collection failure",
				slog.String("server_id", srv.ID),
				slog.String("host", srv.Host),
				slog.Int("port", srv.Port),
				slog.String("reason", redactSecrets(markErr.Error(), srv.SSHSecret, srv.SSHPassphrase)),
			)
		} else {
			markedOffline = true
		}
	}

	s.opts.Logger.Warn("server metric collection failed",
		slog.String("server_id", srv.ID),
		slog.String("host", srv.Host),
		slog.Int("port", srv.Port),
		slog.Int("consecutive_failures", failures),
		slog.Bool("marked_offline", markedOffline),
		slog.Duration("next_retry_in", delay),
		slog.String("reason", lastErr),
	)
	return errors.New(lastErr)
}

func (s *Service) formatCollectError(sampleCtx context.Context, err error, srv server.Server) string {
	var mismatchErr *remote.HostKeyMismatchError
	if errors.As(err, &mismatchErr) {
		return "ssh host key fingerprint does not match stored fingerprint"
	}

	var timeoutErr *remote.TimeoutError
	if errors.As(err, &timeoutErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(sampleCtx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("ssh metric collection timed out after %s", s.opts.SampleTimeout)
	}

	var authErr *remote.AuthError
	if errors.As(err, &authErr) {
		return "ssh authentication failed"
	}

	var connectErr *remote.ConnectError
	if errors.As(err, &connectErr) {
		return "failed to connect to remote ssh server"
	}

	msg := strings.TrimSpace(redactSecrets(err.Error(), srv.SSHSecret, srv.SSHPassphrase))
	if msg == "" {
		return "metric collection failed"
	}
	return msg
}

func (s *Service) failureRetryDelay(interval time.Duration, consecutiveFailures int) time.Duration {
	if interval <= 0 {
		interval = time.Duration(server.DefaultMonitorIntervalSec) * time.Second
	}
	if consecutiveFailures < s.opts.OfflineFailureThreshold {
		return interval
	}

	capDelay := s.opts.MaxBackoff
	if interval > capDelay {
		capDelay = interval
	}

	steps := consecutiveFailures - s.opts.OfflineFailureThreshold + 1
	delay := interval
	for i := 0; i < steps; i++ {
		if delay >= capDelay || delay > capDelay/2 {
			return capDelay
		}
		delay *= 2
	}
	if delay > capDelay {
		return capDelay
	}
	return delay
}

func serverInterval(srv server.Server) time.Duration {
	sec := srv.MonitorIntervalSec
	if sec <= 0 {
		sec = server.DefaultMonitorIntervalSec
	}
	return time.Duration(sec) * time.Second
}

func redactSecrets(msg string, secrets ...string) string {
	out := msg
	for _, secret := range secrets {
		if secret != "" {
			out = strings.ReplaceAll(out, secret, "[REDACTED]")
		}
		if trimmed := strings.TrimSpace(secret); trimmed != "" && trimmed != secret {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	return out
}

func serverNotFoundError(id string) *apperr.AppError {
	return apperr.New(
		http.StatusNotFound,
		apperr.CodeNotFound,
		"server not found",
		map[string]any{
			"resource": "server",
			"id":       id,
		},
	)
}
