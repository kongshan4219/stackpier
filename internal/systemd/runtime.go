// Package systemd assembles the systemd workload slice for the HTTP server.
package systemd

import (
	"context"
	"database/sql"
	"log/slog"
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
	completed  <-chan struct{}
	Artifacts  *artifact.Service
	Workloads  *workload.Service
	Tasks      *task.Service
	Operations *workload.Operations
}

func New(db *sql.DB, cfg config.Config, servers *server.Repository, exec remote.Executor, logger *slog.Logger) *Runtime {
	sd := driver.NewSystemdDriver(exec, nil)
	cd := driver.NewDockerComposeDriver(exec, nil)
	w := workload.NewService(db, logger, workload.NewDraftDirectoryCheck(sd, cd, cfg))
	completed := make(chan struct{}, 1)
	t := task.NewService(db, nil, task.WithCompletionSignal(completed), task.WithLogger(logger), task.WithMaxConcurrency(cfg.TaskMaxConcurrency), task.WithOutputMaxBytes(cfg.TaskOutputMaxBytes))
	w.SetActiveTaskCheck(t.ActiveTaskIDTx)
	a := artifact.NewService(db, cfg.DataDir, cfg.MaxArtifactSizeBytes, w.ArtifactReferenceCheck(t.ReferencedWorkloadIDsTx))
	a.SetLogger(logger)
	o := workload.NewOperations(
		w,
		t,
		servers,
		sd,
		cd,
		cfg,
	)
	t.SetRunner(o)
	return &Runtime{completed: completed, Artifacts: a, Workloads: w, Tasks: t, Operations: o}
}

func (r *Runtime) Start(ctx context.Context) error {
	if err := r.Operations.InitializeHistory(ctx); err != nil {
		return err
	}
	if err := r.Artifacts.Cleanup(ctx); err != nil {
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
