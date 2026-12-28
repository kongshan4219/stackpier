package systemd

// Historical M5 fixtures are explicit and separate from the released server.
// This constructor and start method are referenced only by the test suites.
import (
	"context"
	"database/sql"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"log/slog"
)

func NewM5Fixture(db *sql.DB, cfg config.Config, servers *server.Repository, exec remote.Executor, logger *slog.Logger) *Runtime {
	r := assembleRuntime(db, cfg, servers, exec, logger)
	servers.EnableM5FixtureMappings()
	r.Operations.EnableM5Fixture()
	r.Artifacts = artifact.NewService(db, cfg.DataDir, cfg.MaxArtifactSizeBytes, r.Workloads.ArtifactReferenceCheck(r.Tasks.ReferencedWorkloadIDsTx))
	r.Artifacts.SetLogger(logger)
	r.Tasks.SetRunner(task.RunnerFunc(r.Operations.RunM5Fixture))
	return r
}
func (r *Runtime) StartM5Fixture(ctx context.Context) error {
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
