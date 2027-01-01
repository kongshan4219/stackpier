package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/filegate"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// The synchronous probe endpoint has a hard limit (API protocol §4.2).
const maxProbeTimeoutSec = 10

// ConnectionInvalidator evicts cached persistent remote connections for a server
// after connection-affecting configuration changes, host key trust updates, or deletion.
type ConnectionInvalidator interface {
	Invalidate(serverID string)
}

// Service orchestrates server inventory CRUD, validation, probing, and host key trust.
type Service struct {
	files                     fileOperations
	fileStagingDir            string
	FileOwners                func(context.Context, string, int64) ([]string, error)
	repo                      *Repository
	exec                      remote.Executor
	offlineMu                 sync.Mutex
	pendingOffline            map[string]offlineObservation
	activeProbes              int
	probesDrained             chan struct{} // non-nil once admission is closed
	offlineDrainErr           error
	invMu                     sync.RWMutex
	invalidator               ConnectionInvalidator
	defaultMonitorIntervalSec int
	probeTimeoutSec           int
	logger                    *slog.Logger
}

// NewService constructs a server domain service.
func NewService(
	repo *Repository,
	exec remote.Executor,
	defaultMonitorIntervalSec int,
	probeTimeoutSec int,
	logger *slog.Logger,
) *Service {
	if defaultMonitorIntervalSec < MinMonitorIntervalSec {
		defaultMonitorIntervalSec = DefaultMonitorIntervalSec
	}
	if probeTimeoutSec < 1 {
		probeTimeoutSec = DefaultProbeTimeoutSec
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		repo:                      repo,
		exec:                      exec,
		defaultMonitorIntervalSec: defaultMonitorIntervalSec,
		probeTimeoutSec:           probeTimeoutSec,
		logger:                    logger,
	}
}

// SetConnectionInvalidator attaches an optional connection invalidator notified after
// connection-affecting server mutations, host key trust updates, or server deletion.
func (s *Service) SetConnectionInvalidator(inv ConnectionInvalidator) {
	if s == nil {
		return
	}
	s.invMu.Lock()
	s.invalidator = inv
	s.invMu.Unlock()
}

func (s *Service) invalidateConnection(serverID string) {
	if s == nil {
		return
	}
	s.invMu.RLock()
	inv := s.invalidator
	s.invMu.RUnlock()
	if inv != nil {
		inv.Invalidate(serverID)
	}
}

// Create validates input, applies configured defaults, and persists a new server record.
func (s *Service) Create(ctx context.Context, in CreateInput) (Server, error) {
	name, err := validateName(in.Name)
	if err != nil {
		return Server{}, err
	}
	host, err := validateHost(in.Host)
	if err != nil {
		return Server{}, err
	}

	port := DefaultPort
	if in.Port != nil {
		port = *in.Port
	}
	if err := validatePort(port); err != nil {
		return Server{}, err
	}

	username, err := validateUsername(in.Username)
	if err != nil {
		return Server{}, err
	}
	if err := validateAuthType(in.AuthType); err != nil {
		return Server{}, err
	}
	if err := validateSSHSecret(in.AuthType, in.SSHSecret); err != nil {
		return Server{}, err
	}

	managedRootRaw := DefaultManagedRoot
	if in.ManagedRoot != nil {
		managedRootRaw = *in.ManagedRoot
	}
	managedRoot, err := ValidateManagedRoot(managedRootRaw)
	if err != nil {
		return Server{}, err
	}
	backupCacheRoot := ""
	if in.BackupCacheRoot != nil {
		backupCacheRoot, err = ValidateBackupCacheRoot(*in.BackupCacheRoot, managedRoot)
		if err != nil {
			return Server{}, err
		}
	}
	backupLocalStream := false
	if in.BackupLocalStream != nil {
		backupLocalStream = *in.BackupLocalStream
	}

	if in.UseSudo != nil && *in.UseSudo {
		return Server{}, validationError("use_sudo", "root_required", "sudo escalation is no longer supported")
	}

	monitorEnabled := true
	if in.MonitorEnabled != nil {
		monitorEnabled = *in.MonitorEnabled
	}

	monitorIntervalSec := s.defaultMonitorIntervalSec
	if in.MonitorIntervalSec != nil {
		monitorIntervalSec = *in.MonitorIntervalSec
	}
	if err := validateMonitorIntervalSec(monitorIntervalSec); err != nil {
		return Server{}, err
	}

	now := clock.FormatRFC3339(clock.Now())
	srv := Server{
		ID:                 uuid.NewString(),
		Name:               name,
		Host:               host,
		Port:               port,
		Username:           username,
		AuthType:           in.AuthType,
		SSHSecret:          in.SSHSecret,
		SSHPassphrase:      in.SSHPassphrase,
		HostKeyFingerprint: "",
		ManagedRoot:        managedRoot,
		BackupCacheRoot:    backupCacheRoot,
		BackupLocalStream:  backupLocalStream,
		MonitorEnabled:     monitorEnabled,
		MonitorIntervalSec: monitorIntervalSec,
		Status:             StatusUnknown,
		LastError:          "",
		Capabilities:       Capabilities{},
		LastSeenAt:         nil,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	if err := s.repo.Create(ctx, srv); err != nil {
		return Server{}, err
	}

	s.logger.Info("server created",
		slog.String("server_id", srv.ID),
		slog.String("host", srv.Host),
		slog.Int("port", srv.Port),
	)
	return srv, nil
}

// Get retrieves a single server record by ID.
func (s *Service) Get(ctx context.Context, id string) (Server, error) {
	srv, err := s.repo.GetByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}
	if d := s.repo.deletions; d != nil {
		srv.Deletion, err = d.latest(ctx, id)
	}
	return srv, err
}

// List returns all server records.
func (s *Service) List(ctx context.Context) ([]Server, error) {
	list, err := s.repo.List(ctx)
	if err == nil && s.repo.deletions != nil {
		for i := range list {
			list[i].Deletion, err = s.repo.deletions.latest(ctx, list[i].ID)
			if err != nil {
				return nil, err
			}
		}
	}
	return list, err
}

const dbWriteTimeout = 5 * time.Second

// Patch partially updates a server record. Omitted pointer fields preserve their stored values.
// Changing host or port automatically clears host_key_fingerprint and resets status to unknown.
func (s *Service) Patch(ctx context.Context, id string, in PatchInput) (Server, error) {
	// Keep connection invalidation in the same operation as the DB mutation.
	release, err := s.repo.AcquireOperation(ctx, id)
	if err != nil {
		return Server{}, err
	}
	defer release()
	if err := filegate.Check(s.repo.db, id, ""); err != nil {
		return Server{}, err
	}
	var (
		endpointChanged   bool
		connectionChanged bool
	)
	updated, err := s.repo.updateInTxLocked(ctx, id, func(existing Server) (Server, bool, error) {
		next := existing
		changed := false
		connChanged := false

		if in.Name != nil {
			name, err := validateName(*in.Name)
			if err != nil {
				return Server{}, false, err
			}
			next.Name = name
		}
		if in.Host != nil {
			host, err := validateHost(*in.Host)
			if err != nil {
				return Server{}, false, err
			}
			if host != existing.Host {
				changed = true
				connChanged = true
			}
			next.Host = host
		}
		if in.Port != nil {
			if err := validatePort(*in.Port); err != nil {
				return Server{}, false, err
			}
			if *in.Port != existing.Port {
				changed = true
				connChanged = true
			}
			next.Port = *in.Port
		}
		if in.Username != nil {
			username, err := validateUsername(*in.Username)
			if err != nil {
				return Server{}, false, err
			}
			if username != existing.Username {
				connChanged = true
			}
			next.Username = username
		}
		if in.AuthType != nil {
			if err := validateAuthType(*in.AuthType); err != nil {
				return Server{}, false, err
			}
			if *in.AuthType != existing.AuthType {
				connChanged = true
			}
			next.AuthType = *in.AuthType
		}
		if in.SSHSecret != nil {
			if *in.SSHSecret != existing.SSHSecret {
				connChanged = true
			}
			next.SSHSecret = *in.SSHSecret
		}
		if in.SSHSecret != nil || in.AuthType != nil {
			if err := validateSSHSecret(next.AuthType, next.SSHSecret); err != nil {
				return Server{}, false, err
			}
		}
		if in.SSHPassphrase != nil {
			if *in.SSHPassphrase != existing.SSHPassphrase {
				connChanged = true
			}
			next.SSHPassphrase = *in.SSHPassphrase
		}
		if in.UseSudo != nil && *in.UseSudo {
			return Server{}, false, validationError("use_sudo", "root_required", "sudo escalation is no longer supported")
		}
		next.UseSudo = false
		if in.ManagedRoot != nil {
			managedRoot, err := ValidateManagedRoot(*in.ManagedRoot)
			if err != nil {
				return Server{}, false, err
			}
			next.ManagedRoot = managedRoot
		}
		if in.BackupCacheRoot != nil {
			cacheRoot, err := ValidateBackupCacheRoot(*in.BackupCacheRoot, next.ManagedRoot)
			if err != nil {
				return Server{}, false, err
			}
			next.BackupCacheRoot = cacheRoot
		} else if in.ManagedRoot != nil && next.BackupCacheRoot != "" {
			if _, err := ValidateBackupCacheRoot(next.BackupCacheRoot, next.ManagedRoot); err != nil {
				return Server{}, false, err
			}
		}
		if in.BackupLocalStream != nil {
			next.BackupLocalStream = *in.BackupLocalStream
		}
		if in.MonitorEnabled != nil {
			next.MonitorEnabled = *in.MonitorEnabled
		}
		if in.MonitorIntervalSec != nil {
			if err := validateMonitorIntervalSec(*in.MonitorIntervalSec); err != nil {
				return Server{}, false, err
			}
			next.MonitorIntervalSec = *in.MonitorIntervalSec
		}

		if existing.Username != "root" {
			// The old login and its credentials remain untouched until a new root
			// credential has actually authenticated on the very same endpoint.
			if next.Username != "root" || in.SSHSecret == nil || strings.TrimSpace(*in.SSHSecret) == "" {
				return Server{}, false, validationError("username", "root_required", "请在原服务器记录中填写 root 凭据")
			}
			if next.Host != existing.Host || next.Port != existing.Port || next.ManagedRoot != existing.ManagedRoot {
				return Server{}, false, validationError("host", "root_migration_endpoint", "迁移 root 连接时不得同时修改端点或受管目录")
			}
			if s.exec == nil {
				return Server{}, false, remote.RootRequired()
			}
			verifyCtx, cancel := context.WithTimeout(ctx, time.Duration(s.probeTimeoutSec)*time.Second)
			defer cancel()
			if in.SSHPassphrase == nil {
				next.SSHPassphrase = ""
			}
			t := remote.Target{ServerID: "root-migration-" + uuid.NewString(), Host: next.Host, Port: next.Port, Username: "root", AuthType: next.AuthType,
				Secret: next.SSHSecret, Passphrase: next.SSHPassphrase, HostKeyFingerprint: existing.HostKeyFingerprint}
			learned := ""
			if existing.HostKeyFingerprint == "" {
				t.OnHostKeyLearned = func(_ context.Context, fp string) error { learned = fp; return nil }
			}
			res, e := s.exec.Exec(verifyCtx, t, "LC_ALL=C id -u")
			s.invalidateConnection(t.ServerID)
			if e != nil {
				appErr, _ := s.mapRemoteError(verifyCtx, e, next, "root-migration", s.probeTimeoutSec)
				return Server{}, false, appErr
			}
			if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "0" {
				return Server{}, false, remote.RootRequired()
			}
			if existing.HostKeyFingerprint == "" {
				if learned == "" {
					return Server{}, false, apperr.New(http.StatusConflict, apperr.CodeSSHHostKeyMismatch, "未确认 root SSH 主机指纹", nil)
				}
				next.HostKeyFingerprint = learned
			}
		}
		next.UpdatedAt = clock.FormatRFC3339(clock.Now())
		endpointChanged = changed
		connectionChanged = connChanged
		return next, changed, nil
	})
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}

	if connectionChanged {
		s.invalidateConnection(updated.ID)
	}

	s.logger.Info("server updated",
		slog.String("server_id", updated.ID),
		slog.String("host", updated.Host),
		slog.Int("port", updated.Port),
		slog.Bool("endpoint_changed", endpointChanged),
	)
	return updated, nil
}

// Delete removes a server if no workloads reference it.
func (s *Service) Delete(ctx context.Context, id string) error {
	release, err := s.repo.AcquireOperation(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if err := filegate.Check(s.repo.db, id, ""); err != nil {
		return err
	}
	err = s.repo.deleteLocked(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return notFoundError(id)
	}
	if errors.Is(err, ErrServerHasWorkloads) {
		details := map[string]any{"server_id": id}
		if count, ok := s.repo.CountWorkloads(ctx, id); ok {
			details["workload_count"] = count
		}
		return apperr.New(
			http.StatusConflict,
			apperr.CodeServerHasWorkloads,
			"server still has associated workloads and cannot be deleted",
			details,
		)
	}
	if err != nil {
		return err
	}

	s.invalidateConnection(id)
	s.logger.Info("server deleted", slog.String("server_id", id))
	return nil
}

// Probe synchronously verifies SSH connectivity, learns host key on first connect,
// collects host hardware/OS metadata and capabilities within the probe deadline, and
// updates the server record's status accordingly.
func (s *Service) Probe(ctx context.Context, id string) (Server, error) {
	if s.repo != nil {
		release, e := s.repo.Observe(ctx, id)
		if e != nil {
			return Server{}, e
		}
		defer release()
	}
	s.offlineMu.Lock()
	if s.probesDrained != nil {
		s.offlineMu.Unlock()
		return Server{}, errors.New("probe service is shut down")
	}
	s.activeProbes++
	s.offlineMu.Unlock()
	defer func() {
		s.offlineMu.Lock()
		s.activeProbes-- // probe() has already enqueued any deferred write
		s.notifyDrainedLocked()
		s.offlineMu.Unlock()
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	timeoutSec := min(s.probeTimeoutSec, maxProbeTimeoutSec)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	result, err := s.probe(ctx, id, timeoutSec)
	switch ctx.Err() {
	case context.Canceled:
		return Server{}, context.Canceled
	case context.DeadlineExceeded:
		timeoutErr, _ := s.mapRemoteError(ctx, context.DeadlineExceeded, Server{}, "probe", timeoutSec)
		return Server{}, timeoutErr
	}
	return result, err
}

func (s *Service) probe(ctx context.Context, id string, timeoutSec int) (Server, error) {
	if s.exec == nil {
		return Server{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}

	srv, err := s.repo.GetByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}

	if srv.Username != "root" || srv.UseSudo {
		return Server{}, remote.RootRequired()
	}

	observation := func(reason string) offlineObservation {
		return offlineObservation{id: srv.ID, host: srv.Host, port: srv.Port, generation: srv.observationGeneration, reason: reason, at: clock.FormatRFC3339(clock.Now())}
	}
	defer func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			_, reason := s.mapRemoteError(ctx, context.DeadlineExceeded, srv, "probe", timeoutSec)
			s.queueOffline(observation(reason))
		}
	}()
	target := s.repo.RemoteTarget(srv)

	res, err := s.exec.Exec(ctx, target, BuildProbeCommand(srv.UseSudo))
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			s.logger.Info("server probe canceled by caller",
				slog.String("server_id", srv.ID),
				slog.String("host", srv.Host),
				slog.Int("port", srv.Port),
			)
			return Server{}, ctx.Err()
		}
		if errors.Is(err, ErrEndpointChanged) {
			return Server{}, endpointChangedError()
		}
		if errors.Is(err, ErrNotFound) {
			return Server{}, notFoundError(id)
		}

		appErr, lastErr := s.mapRemoteError(ctx, err, srv, "probe", timeoutSec)
		details, _ := appErr.Details.(map[string]any)
		if appErr.Code == apperr.CodeRemotePermissionDenied && details["reason"] == "root_required" {
			_ = s.repo.markProbeOffline(ctx, observation("root_required"))
			return Server{}, appErr
		}
		markErr := s.repo.markProbeOffline(ctx, observation(lastErr))
		if markErr != nil && ctx.Err() == nil {
			if errors.Is(markErr, ErrEndpointChanged) {
				return Server{}, endpointChangedError()
			}
			if !errors.Is(markErr, ErrNotFound) {
				s.logger.Warn("failed to mark server offline after probe failure",
					slog.String("server_id", srv.ID),
					slog.String("reason", redactSecrets(markErr.Error(), srv.SSHSecret, srv.SSHPassphrase)),
				)
			}
		}
		s.logger.Warn("server probe failed",
			slog.String("server_id", srv.ID),
			slog.String("host", srv.Host),
			slog.Int("port", srv.Port),
			slog.String("error_code", appErr.Code),
			slog.String("reason", lastErr),
		)
		return Server{}, appErr
	}

	if res.ExitCode != 0 {
		lastErr := fmt.Sprintf("remote probe command exited with code %d", res.ExitCode)
		if markErr := s.repo.markProbeOffline(ctx, observation(lastErr)); errors.Is(markErr, ErrEndpointChanged) {
			return Server{}, endpointChangedError()
		}
		s.logger.Warn("server probe exited non-zero",
			slog.String("server_id", srv.ID),
			slog.Int("exit_code", res.ExitCode),
		)
		return Server{}, apperr.New(http.StatusBadGateway, apperr.CodeSSHConnectFailed, lastErr, nil)
	}

	info, err := ParseProbeOutput(res.Stdout)
	if err != nil {
		lastErr := "failed to parse remote probe output"
		if markErr := s.repo.markProbeOffline(ctx, observation(lastErr)); errors.Is(markErr, ErrEndpointChanged) {
			return Server{}, endpointChangedError()
		}
		s.logger.Warn("server probe output parse failed",
			slog.String("server_id", srv.ID),
		)
		return Server{}, apperr.New(http.StatusBadGateway, apperr.CodeSSHConnectFailed, lastErr, nil)
	}

	now := clock.FormatRFC3339(clock.Now())
	if err := s.repo.UpdateProbeResultForEndpoint(ctx, srv.ID, srv.Host, srv.Port, ProbeUpdate{
		OSInfo:           info.OSInfo,
		Arch:             info.Arch,
		CPUCores:         info.CPUCores,
		MemoryTotalBytes: info.MemoryTotalBytes,
		Capabilities:     info.Capabilities,
		LastSeenAt:       now,
		UpdatedAt:        now,
	}); err != nil {
		if errors.Is(err, ErrEndpointChanged) {
			return Server{}, endpointChangedError()
		}
		if errors.Is(err, ErrNotFound) {
			return Server{}, notFoundError(id)
		}
		return Server{}, err
	}

	updated, err := s.repo.GetByID(ctx, srv.ID)
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}

	s.logger.Info("server probe succeeded",
		slog.String("server_id", updated.ID),
		slog.String("host", updated.Host),
		slog.Int("port", updated.Port),
		slog.String("os_info", updated.OSInfo),
		slog.String("arch", updated.Arch),
	)
	return updated, nil
}

type offlineObservation struct {
	id, host, reason, at string
	port                 int
	generation           int64
	deadline             time.Time
}

// StopProbes closes admission without blocking other shutdown stages. Probes
// already admitted can still enqueue their observations before leaving.
func (s *Service) StopProbes() {
	s.offlineMu.Lock()
	defer s.offlineMu.Unlock()
	if s.probesDrained == nil {
		s.probesDrained = make(chan struct{})
		s.notifyDrainedLocked()
	}
}

// Called on first seal, producer departure, or worker exit. Once sealed and
// idle, neither a producer nor a worker can appear again.
func (s *Service) notifyDrainedLocked() {
	if s.probesDrained != nil && s.activeProbes == 0 && s.pendingOffline == nil {
		close(s.probesDrained)
	}
}

// Shutdown waits for admitted probes and their deferred writes. A timeout
// leaves admission closed and does not prevent another caller from waiting.
func (s *Service) Shutdown(ctx context.Context) error {
	s.StopProbes()
	select {
	case <-s.probesDrained:
		return s.offlineDrainErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Coalesce by server. One short-lived worker drains pending writes without extending
// a caller's deadline. The SQLite predicate also covers monitor successes and ABA edits.
func (s *Service) queueOffline(obs offlineObservation) {
	s.offlineMu.Lock()
	defer s.offlineMu.Unlock()
	if s.pendingOffline == nil {
		s.pendingOffline = make(map[string]offlineObservation)
		go s.flushOffline()
	}
	if prev, ok := s.pendingOffline[obs.id]; ok && prev.generation > obs.generation {
		return
	}
	obs.deadline = time.Now().Add(dbWriteTimeout)
	s.pendingOffline[obs.id] = obs
}

func (s *Service) flushOffline() {
	for {
		s.offlineMu.Lock()
		if len(s.pendingOffline) == 0 {
			s.pendingOffline = nil
			s.notifyDrainedLocked()
			s.offlineMu.Unlock()
			return
		}
		var obs offlineObservation
		for id, o := range s.pendingOffline {
			obs = o
			delete(s.pendingOffline, id)
			break
		}
		s.offlineMu.Unlock()
		ctx, cancel := context.WithDeadline(context.Background(), obs.deadline)
		err := s.repo.markProbeOffline(ctx, obs)
		cancel()
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrEndpointChanged) {
			s.offlineMu.Lock()
			if s.probesDrained != nil && s.offlineDrainErr == nil {
				s.offlineDrainErr = err
			}
			s.offlineMu.Unlock()
			s.logger.Warn("failed to persist expired probe", slog.String("server_id", obs.id))
		}
	}
}

// TrustHostKey requires explicit confirmChange == true, reconnects to fetch the remote
// SSH host public key fingerprint, and overwrites the stored fingerprint in SQLite.
func (s *Service) TrustHostKey(ctx context.Context, id string, confirmChange bool) (Server, error) {
	if s.repo != nil {
		release, e := s.repo.Observe(ctx, id)
		if e != nil {
			return Server{}, e
		}
		defer release()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !confirmChange {
		return Server{}, validationError("confirm_change", "must_be_true", "confirm_change must be true to trust a new host key")
	}
	if s.exec == nil {
		return Server{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}

	srv, err := s.repo.GetByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}
	if srv.Username != "root" || srv.UseSudo {
		return Server{}, remote.RootRequired()
	}
	if targetIDs, err := certificateSyncTargetIDs(ctx, s.repo.db, id); err != nil {
		return Server{}, err
	} else if len(targetIDs) > 0 {
		return Server{}, syncTargetsExistError(id, targetIDs)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, time.Duration(s.probeTimeoutSec)*time.Second)
	defer cancel()

	target := remote.Target{
		ServerID: srv.ID,
		Host:     srv.Host,
		Port:     srv.Port,
		Username: srv.Username,
	}

	fp, err := s.exec.FetchHostKey(fetchCtx, target)
	if err != nil {
		if errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) && !errors.Is(fetchCtx.Err(), context.DeadlineExceeded) {
			return Server{}, ctx.Err()
		}
		appErr, reason := s.mapRemoteError(fetchCtx, err, srv, "trust-host-key", s.probeTimeoutSec)
		s.logger.Warn("server trust-host-key failed",
			slog.String("server_id", srv.ID),
			slog.String("host", srv.Host),
			slog.Int("port", srv.Port),
			slog.String("error_code", appErr.Code),
			slog.String("reason", reason),
		)
		return Server{}, appErr
	}
	fp = strings.TrimSpace(fp)
	if fp == "" {
		return Server{}, apperr.New(http.StatusBadGateway, apperr.CodeSSHConnectFailed, "remote server returned an empty host key fingerprint", nil)
	}

	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), dbWriteTimeout)
	defer dbCancel()
	now := clock.FormatRFC3339(clock.Now())
	unlock, err := s.repo.AcquireOperation(dbCtx, id)
	if err != nil {
		return Server{}, err
	}
	defer unlock()
	if err = filegate.Check(s.repo.db, id, ""); err != nil {
		return Server{}, err
	}
	if err := s.repo.TrustHostKeyFingerprint(dbCtx, srv.ID, srv.Host, srv.Port, fp, now); err != nil {
		if errors.Is(err, ErrEndpointChanged) {
			return Server{}, endpointChangedError()
		}
		if errors.Is(err, ErrNotFound) {
			return Server{}, notFoundError(id)
		}
		return Server{}, err
	}

	s.invalidateConnection(srv.ID)

	updated, err := s.repo.GetByID(dbCtx, srv.ID)
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}

	s.logger.Info("server host key fingerprint updated",
		slog.String("server_id", updated.ID),
		slog.String("host", updated.Host),
		slog.Int("port", updated.Port),
		slog.String("fingerprint", updated.HostKeyFingerprint),
	)
	return updated, nil
}

func (s *Service) mapRemoteError(opCtx context.Context, err error, srv Server, operation string, timeoutSec int) (*apperr.AppError, string) {
	var mismatchErr *remote.HostKeyMismatchError
	if errors.As(err, &mismatchErr) {
		msg := "ssh host key fingerprint does not match stored fingerprint"
		return apperr.New(
			http.StatusConflict,
			apperr.CodeSSHHostKeyMismatch,
			msg,
			map[string]any{
				"expected_fingerprint": mismatchErr.ExpectedFingerprint,
				"observed_fingerprint": mismatchErr.ObservedFingerprint,
			},
		), msg
	}

	var timeoutErr *remote.TimeoutError
	if errors.As(err, &timeoutErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(opCtx.Err(), context.DeadlineExceeded) {
		msg := fmt.Sprintf("ssh %s timed out after %ds", operation, timeoutSec)
		return apperr.New(
			http.StatusGatewayTimeout,
			apperr.CodeSSHTimeout,
			msg,
			map[string]any{"timeout_sec": timeoutSec},
		), msg
	}

	var authErr *remote.AuthError
	if errors.As(err, &authErr) {
		msg := "ssh authentication failed"
		return apperr.New(http.StatusBadGateway, apperr.CodeSSHAuthFailed, msg, nil), msg
	}

	var connectErr *remote.ConnectError
	if errors.As(err, &connectErr) {
		msg := "failed to connect to remote ssh server"
		return apperr.New(http.StatusBadGateway, apperr.CodeSSHConnectFailed, msg, nil), msg
	}

	var appErr *apperr.AppError
	if errors.As(err, &appErr) {
		sanitized := redactSecrets(appErr.Message, srv.SSHSecret, srv.SSHPassphrase)
		return apperr.New(appErr.Status, appErr.Code, sanitized, appErr.Details), sanitized
	}

	msg := fmt.Sprintf("ssh %s failed due to internal error", operation)
	return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, msg, nil), msg
}

func redactSecrets(msg string, secrets ...string) string {
	out := msg
	for _, secret := range secrets {
		if secret != "" {
			out = strings.ReplaceAll(out, secret, "[REDACTED]")
		}
	}
	return out
}

// RemoteTarget binds first-use trust to the endpoint that was actually dialed.
func (r *Repository) RemoteTarget(s Server) remote.Target {
	return remote.Target{
		ServerID: s.ID, Host: s.Host, Port: s.Port, Username: s.Username,
		AuthType: s.AuthType, Secret: s.SSHSecret, Passphrase: s.SSHPassphrase,
		HostKeyFingerprint: s.HostKeyFingerprint, UseSudo: s.UseSudo,
		OnHostKeyLearned: func(ctx context.Context, fp string) error {
			return r.LearnHostKeyFingerprint(ctx, s.ID, s.Host, s.Port, fp, clock.FormatRFC3339(clock.Now()))
		},
	}
}

func endpointChangedError() *apperr.AppError {
	return apperr.New(
		http.StatusConflict,
		apperr.CodeConflict,
		"server host or port changed while remote operation was in flight",
		map[string]any{"field": "host"},
	)
}

func notFoundError(id string) *apperr.AppError {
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
