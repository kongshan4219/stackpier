package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// Service orchestrates server inventory CRUD, validation, probing, and host key trust.
type Service struct {
	repo                      *Repository
	exec                      remote.Executor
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

	useSudo := false
	if in.UseSudo != nil {
		useSudo = *in.UseSudo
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
		UseSudo:            useSudo,
		ManagedRoot:        managedRoot,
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
	return srv, nil
}

// List returns all server records.
func (s *Service) List(ctx context.Context) ([]Server, error) {
	return s.repo.List(ctx)
}

// Patch partially updates a server record. Omitted pointer fields preserve their stored values.
// Changing host or port automatically clears host_key_fingerprint and resets status to unknown.
func (s *Service) Patch(ctx context.Context, id string, in PatchInput) (Server, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Server{}, notFoundError(id)
	}
	if err != nil {
		return Server{}, err
	}

	next := existing
	endpointChanged := false

	if in.Name != nil {
		name, err := validateName(*in.Name)
		if err != nil {
			return Server{}, err
		}
		next.Name = name
	}
	if in.Host != nil {
		host, err := validateHost(*in.Host)
		if err != nil {
			return Server{}, err
		}
		if host != existing.Host {
			endpointChanged = true
		}
		next.Host = host
	}
	if in.Port != nil {
		if err := validatePort(*in.Port); err != nil {
			return Server{}, err
		}
		if *in.Port != existing.Port {
			endpointChanged = true
		}
		next.Port = *in.Port
	}
	if in.Username != nil {
		username, err := validateUsername(*in.Username)
		if err != nil {
			return Server{}, err
		}
		next.Username = username
	}
	if in.AuthType != nil {
		if err := validateAuthType(*in.AuthType); err != nil {
			return Server{}, err
		}
		next.AuthType = *in.AuthType
	}
	if in.SSHSecret != nil {
		next.SSHSecret = *in.SSHSecret
	}
	if in.SSHSecret != nil || in.AuthType != nil {
		if err := validateSSHSecret(next.AuthType, next.SSHSecret); err != nil {
			return Server{}, err
		}
	}
	if in.SSHPassphrase != nil {
		next.SSHPassphrase = *in.SSHPassphrase
	}
	if in.UseSudo != nil {
		next.UseSudo = *in.UseSudo
	}
	if in.ManagedRoot != nil {
		managedRoot, err := ValidateManagedRoot(*in.ManagedRoot)
		if err != nil {
			return Server{}, err
		}
		next.ManagedRoot = managedRoot
	}
	if in.MonitorEnabled != nil {
		next.MonitorEnabled = *in.MonitorEnabled
	}
	if in.MonitorIntervalSec != nil {
		if err := validateMonitorIntervalSec(*in.MonitorIntervalSec); err != nil {
			return Server{}, err
		}
		next.MonitorIntervalSec = *in.MonitorIntervalSec
	}

	if endpointChanged {
		next.HostKeyFingerprint = ""
		next.Status = StatusUnknown
		next.LastError = ""
	}
	next.UpdatedAt = clock.FormatRFC3339(clock.Now())

	if err := s.repo.Update(ctx, next); err != nil {
		if errors.Is(err, ErrNotFound) {
			return Server{}, notFoundError(id)
		}
		return Server{}, err
	}

	s.logger.Info("server updated",
		slog.String("server_id", next.ID),
		slog.String("host", next.Host),
		slog.Int("port", next.Port),
		slog.Bool("endpoint_changed", endpointChanged),
	)
	return next, nil
}

// Delete removes a server if no workloads reference it.
func (s *Service) Delete(ctx context.Context, id string) error {
	err := s.repo.Delete(ctx, id)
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

	s.logger.Info("server deleted", slog.String("server_id", id))
	return nil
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
