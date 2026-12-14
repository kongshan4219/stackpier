// Package systemd assembles the systemd workload slice for the HTTP server.
package systemd

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type Runtime struct {
	Deletions  *server.Deletions
	completed  <-chan struct{}
	Artifacts  *artifact.Service
	Projects   *artifact.Projects
	Workloads  *workload.Service
	Tasks      *task.Service
	Operations *workload.Operations
}

func New(db *sql.DB, cfg config.Config, servers *server.Repository, exec remote.Executor, logger *slog.Logger) *Runtime {
	if cfg.ArtifactDir == "" {
		cfg.ArtifactDir = filepath.Join(cfg.DataDir, "artifacts")
	}
	if cfg.MaxArtifactSizeBytes == 0 {
		cfg.MaxArtifactSizeBytes = config.DefaultMaxArtifactSizeBytes
	}
	return newRuntime(db, cfg, servers, exec, logger, false)
}

// NewM5Fixture assembles the historical integration test environment only.
func NewM5Fixture(db *sql.DB, cfg config.Config, servers *server.Repository, exec remote.Executor, logger *slog.Logger) *Runtime {
	return newRuntime(db, cfg, servers, exec, logger, true)
}

func newRuntime(db *sql.DB, cfg config.Config, servers *server.Repository, exec remote.Executor, logger *slog.Logger, historical bool) *Runtime {
	sd := driver.NewSystemdDriver(exec, nil)
	cd := driver.NewDockerComposeDriver(exec, nil)
	w := workload.NewService(db, logger, workload.NewDraftDirectoryCheck(sd, cd, cfg))
	completed := make(chan struct{}, 1)
	t := task.NewService(db, nil, task.WithCompletionSignal(completed), task.WithLogger(logger), task.WithMaxConcurrency(cfg.TaskMaxConcurrency), task.WithOutputMaxBytes(cfg.TaskOutputMaxBytes))
	w.SetActiveTaskCheck(t.ActiveTaskIDTx)
	var projects *artifact.Projects
	var a *artifact.Service
	if !historical {
		projects = artifact.NewProjects(db, cfg.ArtifactDir, cfg.MaxArtifactSizeBytes)
		t.UseProjectTemplates()
		w.UseProjectTemplates(projects)
	} else {
		servers.EnableM5FixtureMappings()
		a = artifact.NewService(db, cfg.DataDir, cfg.MaxArtifactSizeBytes, w.ArtifactReferenceCheck(t.ReferencedWorkloadIDsTx))
		a.SetLogger(logger)
	}
	o := workload.NewOperations(
		w,
		t,
		servers,
		sd,
		cd,
		cfg,
	)
	var deletions *server.Deletions
	if projects != nil {
		projects.SetHistoryCheck(o.HistoryBoundary)
		projects.SetRenameCheck(o.PrepareTemplateRename)
		deletions = servers.EnableDeletions(o)
	}
	t.SetRunner(o)
	return &Runtime{Deletions: deletions, completed: completed, Projects: projects, Artifacts: a, Workloads: w, Tasks: t, Operations: o}
}

func (r *Runtime) Start(ctx context.Context) error {
	if err := r.Operations.InitializeHistory(ctx); err != nil {
		return err
	}
	if r.Projects != nil {
		if err := r.Deletions.Recover(ctx); err != nil {
			return err
		}
		if err := r.Projects.Start(ctx); err != nil {
			return err
		}
	} else if err := r.Artifacts.Cleanup(ctx); err != nil {
		return err
	}
	if err := r.Operations.Recover(ctx); err != nil {
		return err
	}
	return r.Tasks.Start(context.WithoutCancel(ctx))
}

func (r *Runtime) RunRefresh(ctx context.Context) {
	runRefresh(ctx, r.completed, r.Operations.Refresh)
}

func runRefresh(ctx context.Context, completed <-chan struct{}, refresh func(context.Context)) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-completed:
		}
		refresh(ctx)
	}
}
