package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// The SSH protocol and file transfer steps are identical for both runtimes.
type projectDriver interface {
	Project(context.Context, driver.WorkloadRef, driver.ProjectCommand) (driver.Site, error)
	StageProject(context.Context, driver.WorkloadRef, string) (driver.ProjectStage, func(), error)
	PutProject(context.Context, driver.WorkloadRef, string, string, io.Reader) error
}

func (o *Operations) projectDriver(kind string) projectDriver {
	if kind == TypeDockerCompose {
		return o.compose
	}
	return o.systemd
}

// A run owns one workload's deployment state, never its editable configuration.
type projectRun struct {
	restore       *driver.RestoreCommand
	receipt       *driver.RestoreReceipt
	o             *Operations
	w             Workload
	job           *task.Execution
	ref           driver.WorkloadRef
	input         projectInput
	stage         string
	step          int64
	timerShutdown string
	recovering    bool
	compose       *driver.ComposePlan
	prepared      *driver.ComposeSite
	newEngine     bool
	sample        *projectVolumeSample
	wait          int
	outer         context.Context
}

func (o *Operations) runProject(ctx context.Context, e *task.Execution) (task.ExecutionResult, error) {
	var result task.ExecutionResult
	w, err := o.workloads.Get(ctx, e.WorkloadID)
	if err != nil {
		return result, err
	}
	if w.restoreAbandoned() {
		return result, projectConflict("source_unverified")
	}
	ref, secrets, _, err := o.reference(ctx, w)
	if err != nil {
		return result, err
	}
	r := &projectRun{o: o, w: w, job: e, ref: ref, stage: "prepare", recovering: w.Runtime.Incomplete}
	if err = json.Unmarshal(e.InputJSON, &r.input); err != nil {
		return result, err
	}
	for _, value := range r.input.Env {
		secrets = append(secrets, value)
	}
	if err = e.AddSecrets(secrets...); err != nil {
		return result, err
	}
	if r.input.Destination != destination(ref) || w.TemplateID != e.Task.TemplateID {
		return result, projectConflict("destination_changed")
	}
	seconds := 300
	if e.Task.Action == "deploy" {
		seconds = o.cfg.DeployTimeoutSec
		if seconds <= 0 {
			seconds = config.DefaultDeployTimeoutSec
		}
		r.w.Spec, _ = json.Marshal(r.input.Program)
		r.w.Env = r.input.Env
	}
	startingRestore := w.InitialBackup != nil && (e.Task.Action == "start" || e.Task.Action == "restart")
	if w.Type == TypeDockerCompose && (e.Task.Action == "deploy" && r.input.Desired == "running" || startingRestore) {
		r.wait = o.cfg.ComposeWaitTimeoutSec
		if r.wait <= 0 {
			r.wait = config.DefaultComposeWaitTimeoutSec
		}
		r.outer = ctx
	}
	exec, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	// A manual volume operation that started before admission must finish
	// before we inspect the Engine. Later requests see this active task.
	if w.Type == TypeDockerCompose && (e.Task.Action == "deploy" || e.Task.Action == "remove") {
		unlock, lockErr := o.servers.AcquireOperation(exec, w.ServerID)
		if lockErr != nil {
			return result, lockErr
		}
		unlock()
	}
	if e.Task.Action == "deploy" {
		err = r.deploy(exec)
	} else {
		err = r.control(exec)
		starting := e.Task.Action == "start" || e.Task.Action == "restart"
		if err != nil && starting && w.Type == TypeDockerCompose && siteError(err).Reason == "volume_mismatch" {
			// Includes drift first detected by the last remote check.
			r.w.Runtime.Unverified = true
		}
	}
	if err != nil {
		if (exec.Err() == context.DeadlineExceeded && (r.stage != "publish" || r.wait == 0)) || errors.Is(err, context.DeadlineExceeded) {
			err = apperr.New(504, apperr.CodeSSHTimeout, "远端操作超时", map[string]any{"reason": "timeout"})
		}
		var app *apperr.AppError
		if !errors.As(err, &app) && !errors.Is(err, context.Canceled) {
			err = apperr.New(500, apperr.CodeInternalError, "无法核实执行结果，请检查现场", map[string]any{"reason": "unverified"})
		}
		err = redactOperationError(err, secrets)
		result.SyncFailureStage = r.stage
	}
	result.OnCompleteTx = func(ctx context.Context, tx *sql.Tx) error {
		if err != nil {
			if e.Task.Action == "deploy" && w.InitialBackup != nil {
				if e2 := flagRestoreReview(ctx, tx, e.Task.ID); e2 != nil {
					return e2
				}
			}
			issue := siteError(err)
			details := map[string]any{"stage": r.stage, "reason": issue.Reason}
			if issue.Reason == "compose_up" && r.wait > 0 {
				details["stage"] = "readiness"
			}
			if r.timerShutdown != "" {
				details["timer_shutdown"] = r.timerShutdown
			}
			if r.step != 0 {
				details["version"] = r.step
			}
			if issue.Service != "" {
				details["service"] = issue.Service
			}
			if issue.Path != "" {
				details["path"] = issue.Path
			}
			if issue.Reason == "preview_stale" {
				details["action"] = "preview_again"
			}
			data, _ := json.Marshal(details)
			if _, e2 := tx.ExecContext(ctx, "UPDATE tasks SET error_details=? WHERE id=?", string(data), e.Task.ID); e2 != nil {
				return e2
			}
		}
		if err == nil && (e.Task.Action == "deploy" || e.Task.Action == "remove") {
			if e2 := r.releaseReferences(ctx, tx, e.Task.Action == "remove" && w.DeployedRevision > 0); e2 != nil {
				return e2
			}
			if e.Task.Action == "remove" && r.input.Mode == "full" {
				_, e2 := tx.ExecContext(ctx, "DELETE FROM workloads WHERE id=?", w.ID)
				return e2
			}
		}
		if e2 := r.persist(ctx, tx); e2 != nil {
			return e2
		}
		if err == nil {
			if e2 := r.completeRestore(ctx, tx); e2 != nil {
				return e2
			}
		}
		if err == nil && e.Task.Action == "deploy" {
			if e2 := recordPublication(ctx, tx, r.w, r.input.Desired); e2 != nil {
				return e2
			}
		}
		if err == nil && r.sample != nil {
			return r.sample.publishProject(ctx, tx, e.Task.ID)
		}
		return nil
	}
	return result, err
}

func (r *projectRun) releaseReferences(ctx context.Context, tx *sql.Tx, clearMounts bool) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM recovery_version_refs WHERE workload_id=?", r.w.ID); err != nil {
		return err
	}
	if clearMounts && r.w.Type == TypeDockerCompose {
		return r.clearVolumeSample(ctx, tx)
	}
	return nil
}

type projectWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (r *projectRun) persist(ctx context.Context, db projectWriter) error {
	w := r.w
	if w.Runtime.Intent != "" {
		w.Touched = 1
	}
	runtime, _ := json.Marshal(w.Runtime)
	now := clock.FormatRFC3339(clock.Now())
	res, err := db.ExecContext(ctx, `UPDATE workloads SET remote_touched=?,runtime_json=?,synced_version=?,deployed_version=?,deployed_revision=?,observed_state=?,updated_at=?,last_synced_at=coalesce(?,last_synced_at)
 WHERE id=? AND EXISTS (SELECT 1 FROM tasks WHERE id=? AND workload_id=? AND status='running')`,
		w.Touched, string(runtime), w.Synced, w.Deployed, w.DeployedRevision, w.ObservedState, now, w.LastSyncedAt, w.ID, r.job.Task.ID, w.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return projectConflict("claim_lost")
	}
	return nil
}

func (r *projectRun) command(ctx context.Context, c driver.ProjectCommand) (driver.Site, error) {
	c.Identity = identity(r.w)
	c.Compose = composeCommand(r.w)
	if c.Compose != nil {
		c.Compose.Wait = r.wait
		if c.Op == "images" || c.Op == "publish" {
			c.Compose.Candidate = r.compose
			if r.prepared != nil {
				c.Compose.Volumes = r.prepared.Volumes
			}
		}
	}
	return r.o.projectDriver(r.w.Type).Project(ctx, r.ref, c)
}

func (r *projectRun) observe(site driver.Site) {
	now := clock.FormatRFC3339(clock.Now())
	r.w.LastSyncedAt = &now
	r.w.ObservedState = site.Unit
	if site.Compose != nil {
		r.w.Runtime.Services = site.Compose.Services
	}
	if r.w.Runtime.Removed {
		r.w.ObservedState = "uninstalled"
	}
}
func (r *projectRun) checkPlan(p *syncPlan) error {
	if len(p.Preview.Conflicts) > 0 {
		conflict := p.Preview.Conflicts[0]
		r.step = conflict.Version
		return apperr.New(409, apperr.CodeConflict, conflict.Message, map[string]any{"reason": conflict.Reason, "path": conflict.Path})
	}
	for key, hash := range p.Scope {
		if r.input.Scope[key] != hash {
			pieces := strings.SplitN(key, "/", 3)
			r.step, _ = strconv.ParseInt(pieces[0], 10, 64)
			return apperr.New(409, apperr.CodeConflict, "发现未确认的路径变化，请重新预览", map[string]any{"reason": "preview_stale", "path": pieces[2]})
		}
	}
	return nil
}

func (r *projectRun) prepareFiles(ctx context.Context, p *syncPlan, stage string) ([]string, error) {
	var hashes []string
	sent := map[string]bool{}
	for _, s := range p.Steps {
		for _, op := range s.ops {
			if op.SHA == "" || sent[op.SHA] {
				continue
			}
			src, err := r.o.workloads.templates.OpenSnapshot(r.w.TemplateID, s.version.Number, op.Path)
			if err != nil {
				return nil, err
			}
			err = r.o.projectDriver(r.w.Type).PutProject(ctx, r.ref, stage, op.SHA, src)
			src.Close()
			if err != nil {
				return nil, err
			}
			hashes = append(hashes, op.SHA)
			sent[op.SHA] = true
		}
	}
	if len(hashes) > 0 {
		if _, err := r.command(ctx, driver.ProjectCommand{Op: "verify", Stage: stage, Hashes: hashes}); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

// A changed site may require file content that was not staged. Never
// discover that after stopping the old deployment.
func (r *projectRun) checkedPlan(ctx context.Context, hashes []string) (*syncPlan, driver.Site, error) {
	p, site, err := r.o.plan(ctx, r.w, r.ref, r.input.Target)
	if err != nil {
		return nil, site, err
	}
	if err = r.checkPlan(p); err != nil {
		return nil, site, err
	}
	for _, step := range p.Steps {
		for _, op := range step.ops {
			if op.SHA != "" && !slices.Contains(hashes, op.SHA) {
				return nil, site, stalePreview()
			}
		}
	}
	return p, site, nil
}

type stagedTransfer struct {
	driver.ProjectStage
	Task, Scope string
}

func (r *projectRun) stageScope() string {
	return objectHash([]any{identity(r.w), destination(r.ref), r.ref.Target.HostKeyFingerprint, r.ref.Target.Username})
}

// Only an explicitly requested retry or removal may clean up the interrupted
// transfer. Do not infer ownership from the directory prefix or scan /tmp.
func (r *projectRun) interruptedStage(ctx context.Context, precheck bool) error {
	s := r.w.Runtime.Stage
	if s == nil {
		return nil
	}
	if s.Scope != r.stageScope() || !strings.HasPrefix(s.Dir, driver.StageDirPrefix+s.Task+"-") {
		return projectConflict("destination_changed")
	}
	var failed bool
	err := r.o.workloads.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks
 WHERE id=? AND workload_id=? AND server_id=? AND action='deploy' AND status='failed')`,
		s.Task, r.w.ID, r.w.ServerID).Scan(&failed)
	if err != nil {
		return err
	}
	if !failed {
		return projectConflict("unverified_ownership")
	}
	op := "discard_stage"
	if precheck {
		op = "check_stage"
	}
	if _, err = r.command(ctx, driver.ProjectCommand{Op: op, Stage: s.Dir, StageOwner: s.Owner}); err != nil || precheck {
		return err
	}
	r.w.Runtime.Stage = nil
	return nil
}

// The signed scope was checked before pausing. A smaller inventory is safe
// only if all the entries that disappeared were confirmed extra deletions.
func unchangedAfterPause(before, after driver.Site, extras []string) bool {
	left := after.Entries
	for _, e := range before.Entries {
		if len(left) > 0 && left[0] == e {
			left = left[1:]
		} else if _, ok := slices.BinarySearch(extras, e.Path); !ok {
			return false
		}
	}
	return len(left) == 0
}

func (r *projectRun) deploy(ctx context.Context) error {
	if err := r.recoverRetained(ctx); err != nil {
		return err
	}
	w := &r.w
	p, _, err := r.o.plan(ctx, *w, r.ref, r.input.Target)
	if err != nil {
		return err
	}
	if err = r.checkPlan(p); err != nil {
		return err
	}
	if err = r.interruptedStage(ctx, false); err != nil {
		return err
	}
	var calendars []string
	if w.Type == TypeSystemdTimer {
		calendars, err = ResolveTimerSchedules(r.input.Program.ScheduleType, r.input.Program.Schedule)
		if err != nil {
			return err
		}
	}
	var units driver.ProjectUnits
	render := driver.RenderEnvFile
	if w.Type == TypeDockerCompose {
		render = driver.RenderComposeEnvFile
	} else {
		units, err = r.input.Program.Units(r.ref.ManagedRoot, w.Slug, w.ID, w.Type, calendars)
		if err != nil {
			return err
		}
	}
	env, err := render(r.input.Env)
	if err != nil {
		return err
	}
	transfer, cleanup, err := r.o.projectDriver(r.w.Type).StageProject(ctx, r.ref, r.job.Task.ID)
	if err != nil {
		return err
	}
	defer func() {
		cleanup()
		w.Runtime.Stage = nil
	}()
	w.Runtime.Stage = &stagedTransfer{ProjectStage: transfer, Task: r.job.Task.ID, Scope: r.stageScope()}
	if err = r.persist(ctx, r.o.workloads.db); err != nil {
		return err
	}
	stage := transfer.Dir
	fmt.Fprintln(r.job.Output, "[prepare] 校验并暂存所需文件")
	hashes, err := r.prepareFiles(ctx, p, stage)
	if err != nil {
		return err
	}
	p, site, err := r.checkedPlan(ctx, hashes)
	if err != nil {
		return err
	}
	if p.Compose != nil {
		if err = r.prepareCompose(ctx, p, site, stage, env); err != nil {
			return err
		}
		// Image preparation can take minutes. Recheck the preview before any change.
		p, site, err = r.checkedPlan(ctx, hashes)
		if err != nil {
			return err
		}
		r.compose = p.Compose
		if err = r.bindCompose(ctx, site); err != nil {
			return err
		}
	}
	if !site.Exists {
		// Fence draft deletion and destination changes even if the SSH reply is lost.
		w.Runtime.Intent = r.job.Task.ID
		if err = r.persist(ctx, r.o.workloads.db); err != nil {
			return err
		}
		site, err = r.command(ctx, driver.ProjectCommand{Op: "establish", Expected: &site})
		if err != nil {
			check, e := r.command(ctx, driver.ProjectCommand{Op: "inspect"})
			if site.Error != "" {
				// Explicit refusal before the atomic move is not a lost acknowledgement.
				if site.Error == "namespace_occupied" || site.Error == "preview_stale" || site.Error == "identity_mismatch" {
					w.Runtime.Intent = ""
				}
				return err
			}
			if e != nil || !check.Exists || check.Manifest != nil || check.Plan != nil || check.Release != nil || len(check.Entries) != 0 || check.Unit != "absent" {
				return err
			}
			site = check
		}
	}
	w.Touched = 1
	w.Runtime.Intent = ""
	w.Runtime.FullRemoval = nil
	w.Runtime.KeepRemoval = nil
	w.Runtime.Removed = false
	if err = r.persist(ctx, r.o.workloads.db); err != nil {
		return err
	}
	if r.prepared != nil {
		if err = r.prepareVolumeLedger(ctx); err != nil {
			return err
		}
	}
	previous := site
	if site.Unit != "absent" && (p.Compose == nil || r.input.Desired == "stopped" || slices.ContainsFunc(p.Steps, func(s syncStep) bool { return len(s.ops) > 0 })) {
		r.stage = "pause"
		var extras []string
		if len(p.Steps) > 0 {
			extras = p.Steps[0].extraDeletes
		}
		site, err = r.command(ctx, driver.ProjectCommand{Op: "pause", Expected: &site, ExtraDeletes: extras})
		if err != nil {
			return err
		}
		if !unchangedAfterPause(previous, site, extras) {
			if previous.Unit == "running" || previous.Unit == "enabled" {
				_, _ = r.command(ctx, driver.ProjectCommand{Op: "start", Expected: &site})
			}
			return stalePreview()
		}
	}
	r.observe(site)
	r.stage = "sync"
	if w.restoreTarget() != 0 && w.InitialBackup != nil && w.InitialBackup.Phase == "bound" {
		if err = r.restoreProgress(ctx, "deploying_files", "", nil); err != nil {
			return err
		}
	}
	if p.Settled {
		if site.Plan != nil {
			site, err = r.command(ctx, driver.ProjectCommand{Op: "settle", Expected: &site})
			if err != nil {
				return err
			}
		}
		if site.Manifest == nil || site.Plan != nil || !w.Runtime.knownManifest(site) || !matchesFiles(site.Manifest.Entries, entriesByPath(site.Entries)) {
			return projectConflict("sync_unverified")
		}
		w.Synced = &site.Manifest.Version
		w.Runtime.SyncTask = site.Manifest.Task
		w.Runtime.ManifestHash = objectHash(site.Manifest)
		w.Runtime.StepTask = ""
		w.Runtime.StepTarget = nil
		w.Runtime.PlanHash = ""
		w.Runtime.PriorPlanHash = ""
		w.Runtime.StepHash = ""
		w.Runtime.Unverified = true
		if err = r.persist(ctx, r.o.workloads.db); err != nil {
			return err
		}
	}
	for i, s := range p.Steps {
		r.step = s.version.Number
		fmt.Fprintf(r.job.Output, "[sync] %d/%d · %d\n", i+1, len(p.Steps), r.step)
		var resume driver.Site
		if i == 0 && !p.Settled && !r.recovering && previous.Plan == nil {
			resume = previous
		}
		site, err = r.syncStep(ctx, site, s, stage, i == len(p.Steps)-1, resume)
		if err != nil {
			return err
		}
	}
	if w.restoreTarget() != 0 {
		r.stage = "restore"
		site, err = r.restoreData(ctx, site, p.Preview.Restore, stage, hashes)
		if err != nil {
			return err
		}
	}
	if r.wait > 0 {
		if err = ctx.Err(); err != nil {
			return err
		}
		deadline, _ := ctx.Deadline()
		pub, cancel := context.WithDeadline(r.outer, deadline.Add(time.Duration(r.wait)*time.Second))
		defer cancel()
		return r.publish(pub, site, units, env)
	}
	return r.publish(ctx, site, units, env)
}

func (r *projectRun) syncStep(ctx context.Context, before driver.Site, s syncStep, stage string, last bool, resume driver.Site) (driver.Site, error) {
	w := &r.w
	n := s.version.Number
	plan := &driver.SyncPlan{ID: w.ID, Task: r.job.Task.ID, From: w.Synced, To: n, Ops: s.ops}
	owner := identity(*w)
	manifest := &driver.RemoteVersion{ID: w.ID, Task: r.job.Task.ID, Template: owner.Template, TemplateID: owner.TemplateID, Version: n, Entries: s.version.Entries}
	previous := w.Runtime
	w.Runtime.PriorPlanHash = ""
	if before.Plan != nil {
		w.Runtime.PriorPlanHash = objectHash(before.Plan)
	}
	w.Runtime.StepTask = plan.Task
	w.Runtime.StepTarget = &n
	w.Runtime.PlanHash = objectHash(plan)
	w.Runtime.StepHash = objectHash(manifest)
	w.Runtime.Incomplete = true
	if err := r.persist(ctx, r.o.workloads.db); err != nil {
		return before, err
	}
	executable := ""
	if last {
		executable = r.input.Program.Executable
	}
	site, err := r.command(ctx, driver.ProjectCommand{Op: "sync", Expected: &before, Stage: stage, Plan: plan,
		Manifest: manifest, ExtraDeletes: s.extraDeletes, Executable: executable, ResumeState: resume.Unit, ResumeEnabled: resume.Enabled})
	if err != nil {
		check, e := r.command(ctx, driver.ProjectCommand{Op: "inspect"})
		if e != nil {
			return before, err
		}
		if objectHash(check.Manifest) != objectHash(manifest) {
			if objectHash(check.Plan) == objectHash(before.Plan) && objectHash(check.Manifest) == objectHash(before.Manifest) {
				w.Runtime = previous
				r.observe(check)
			}
			return before, err
		}
		site = check
	}
	if site.Plan != nil || objectHash(site.Manifest) != objectHash(manifest) || !matchesFiles(manifest.Entries, entriesByPath(site.Entries)) {
		return site, projectConflict("sync_unverified")
	}
	w.Synced = &n
	w.Runtime.SyncTask = plan.Task
	w.Runtime.ManifestHash = objectHash(site.Manifest)
	w.Runtime.StepHash = ""
	w.Runtime.StepTask = ""
	w.Runtime.StepTarget = nil
	w.Runtime.PlanHash = ""
	w.Runtime.PriorPlanHash = ""
	w.Runtime.Incomplete = !last || r.recovering
	if last {
		w.Runtime.Unverified = true
	}
	return site, r.persist(ctx, r.o.workloads.db)
}

func (r *projectRun) publish(ctx context.Context, site driver.Site, units driver.ProjectUnits, env string) error {
	r.stage = "publish"
	w := &r.w
	fmt.Fprintln(r.job.Output, "[publish] 发布最终版本")
	release := &driver.Release{ID: w.ID, Task: r.job.Task.ID, Version: r.input.Target, Revision: r.input.Revision, At: clock.FormatRFC3339(clock.Now())}
	if r.prepared != nil {
		release.Images = r.prepared.Images
		// Keep the known IDs until a fresh observation proves the outcome.
		w.Runtime.Compose.File = r.compose.File
		w.Runtime.Compose.Services = r.compose.Services
		w.Runtime.Compose.Completed = r.prepared.Proof.Completed
	}
	w.Runtime.PublishTask = release.Task
	w.Runtime.PendingReleaseHash = objectHash(release)
	if w.Type != TypeDockerCompose {
		w.Runtime.PendingUnitSHA = digest(units.Service)
	}
	if w.Type == TypeSystemdTimer {
		w.Runtime.PendingTimerSHA = digest(units.Timer)
	}
	w.Runtime.PendingEnvSHA = digest(env)
	w.Runtime.PendingDesired = r.input.Desired
	w.Runtime.PendingExecutable = r.input.Program.Executable
	if err := r.persist(ctx, r.o.workloads.db); err != nil {
		return err
	}
	if r.prepared != nil {
		r.refreshKnownMounts(ctx)
		defer func() {
			if r.sample == nil {
				r.recheckAfterFailure(ctx)
			}
		}()
	}
	if r.restore != nil {
		if err := r.restoreProgress(ctx, "publish_intent", "", nil); err != nil {
			return err
		}
	}
	out, err := r.command(ctx, driver.ProjectCommand{Op: "publish", Expected: &site, Unit: units.Service, Timer: units.Timer, Env: env, Desired: r.input.Desired, Release: release, Restore: r.restore})
	if w.Type == TypeSystemdTimer {
		r.timerShutdown = out.TimerShutdown
		if r.timerShutdown == "" {
			r.timerShutdown = "unconfirmed"
		}
	}
	if out.Logs != "" {
		_, _ = io.WriteString(r.job.Output, out.Logs)
	}
	if err != nil {
		check, e := r.command(ctx, driver.ProjectCommand{Op: "inspect"})
		if e != nil {
			return err
		}
		out = check
	}
	r.observe(out)
	if out.Compose != nil {
		// Keep observed IDs for safe cleanup even on failure. Only
		// confirmPublication may install a new baseline for control.
		w.Runtime.Compose = out.Compose.Proof
		w.Runtime.Compose.MountSHA = ""
	}
	published := *w
	if !confirmPublication(&published, out) {
		if out.Compose != nil && (out.Release == nil || out.Release.Task != w.Runtime.PublishTask) {
			// The failed attempt's observed IDs now stand on their own. Its
			// temporary config path can no longer authorize new containers.
			w.Runtime.PublishTask = ""
		}
		if w.Type != TypeDockerCompose && publishedIntact(*w, out) {
			w.Runtime.Unverified = false
			w.Runtime.PublishTask = ""
			w.Runtime.PendingReleaseHash = ""
			w.Runtime.PendingUnitSHA = ""
			w.Runtime.PendingTimerSHA = ""
			w.Runtime.PendingEnvSHA = ""
			w.Runtime.PendingDesired = ""
			w.Runtime.PendingExecutable = ""
		}
		if err != nil {
			return err
		}
		return projectConflict("release_unverified")
	}
	if r.prepared != nil {
		sample := composePublicationSample(w.ID, r.ref, out)
		if err := r.o.observeReleasedVolumes(ctx, *w, r.ref, sample); err != nil {
			return err
		}
		r.sample = sample
	}
	if r.restore != nil {
		if err := r.o.library.Journal(ctx, r.restore.ID, "consumed", w.ID, w.ServerID); err != nil {
			return err
		}
	}
	r.receipt = out.Restore
	*w = published
	return nil
}

// The same evidence is required for an immediate reply and for a delayed
// acknowledgement. A running unit by itself does not prove publication.
func confirmPublication(w *Workload, s driver.Site) bool {
	a := w.Runtime
	if a.PublishTask == "" || s.Release == nil || s.Release.Task != a.PublishTask || !a.knownRelease(s) || !restoreConsumed(*w, s) ||
		s.Plan != nil || s.Manifest == nil || !a.knownManifest(s) || s.Manifest.Version != s.Release.Version || s.Release.Version != version(w.Synced) ||
		!verifiedState(*w, s) || s.UnitSHA != a.PendingUnitSHA || s.TimerSHA != a.PendingTimerSHA || s.EnvSHA != a.PendingEnvSHA ||
		!matchesFiles(s.Manifest.Entries, entriesByPath(s.Entries)) {
		return false
	}
	w.Deployed = &s.Release.Version
	w.DeployedRevision = s.Release.Revision
	w.Runtime = runtimeState{SyncTask: s.Manifest.Task, ManifestHash: a.ManifestHash, ReleaseTask: a.PublishTask, ReleaseHash: a.PendingReleaseHash,
		UnitSHA: s.UnitSHA, TimerSHA: s.TimerSHA, EnvSHA: s.EnvSHA, ReleasedExecutable: a.PendingExecutable}
	if s.Compose != nil {
		w.Runtime.Compose = s.Compose.Proof
		w.Runtime.Services = s.Compose.Services
	}
	return true
}

// A later observation may repair progress, never the already terminal task.
// A newer probe or task invalidates the observation before any reference is released.
func (o *Operations) acceptReceipt(ctx context.Context, w Workload, ref driver.WorkloadRef, site driver.Site, generation int64) (Workload, error) {
	if w.restoreTarget() != 0 {
		if err := o.library.Journal(ctx, w.InitialBackup.ID, "consumed", w.ID, w.ServerID); err != nil {
			return Workload{}, err
		}
	}
	var sample *projectVolumeSample
	if w.Type == TypeDockerCompose {
		sample = composePublicationSample(w.ID, ref, site)
		release, err := o.servers.AcquireOperation(ctx, w.ServerID)
		if err != nil {
			return Workload{}, err
		}
		defer release()
	}
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return w, err
	}
	defer tx.Rollback()
	data, _ := json.Marshal(w.Runtime)
	now := clock.FormatRFC3339(clock.Now())
	res, err := tx.ExecContext(ctx, `UPDATE workloads SET deployed_version=?,deployed_revision=?,runtime_json=?,observed_state=?,updated_at=?,last_synced_at=?
 WHERE id=? AND sync_generation=? AND json_extract(runtime_json,'$.PublishTask')=?
 AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, w.Deployed, w.DeployedRevision, string(data), site.Unit, now, now, w.ID, generation, w.Runtime.ReleaseTask, w.ID)
	if err != nil {
		return Workload{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Workload{}, err
	} else if n == 1 {
		if err := consumeRestore(ctx, tx, w, site.Restore); err != nil {
			return Workload{}, err
		}
		if w.ConfigRevision == w.DeployedRevision {
			if err := recordPublication(ctx, tx, w, w.DesiredState); err != nil {
				return Workload{}, err
			}
		}
		if sample != nil {
			if err := sample.publishProject(ctx, tx, w.Runtime.ReleaseTask); err != nil {
				return Workload{}, err
			}
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM recovery_version_refs WHERE workload_id=?", w.ID); err != nil {
			return Workload{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Workload{}, err
	}
	if n == 1 && sample != nil {
		// Only the accepted observation can retire prior uses. The server
		// operation gate still excludes volume refresh and new mutations.
		if err := o.observeReleasedVolumes(ctx, w, ref, sample); err != nil {
			return Workload{}, err
		}
	}
	return o.workloads.Get(ctx, w.ID)
}

func publishedIntact(w Workload, s driver.Site) bool {
	return s.Plan == nil && s.Manifest != nil && w.Runtime.knownManifest(s) && w.Runtime.knownRelease(s) && s.Release != nil && s.Release.Task == w.Runtime.ReleaseTask && s.Release.ID == w.ID &&
		s.Release.Version == version(w.Deployed) && s.Release.Revision == w.DeployedRevision && s.Manifest.Task == w.Runtime.SyncTask &&
		s.Manifest.Version == s.Release.Version && w.ownsManifest(s) && s.EnvSHA == w.Runtime.EnvSHA && s.UnitSHA == w.Runtime.UnitSHA &&
		s.TimerSHA == w.Runtime.TimerSHA && (w.Type != TypeSystemdTimer || s.TimerSHA != "") &&
		(s.UnitSHA != "" || w.Type == TypeDockerCompose && composeIntact(w, s)) && s.EnvSHA != "" && matchesFiles(s.Manifest.Entries, entriesByPath(s.Entries))
}

func (r *projectRun) control(ctx context.Context) error {
	action := r.job.Task.Action
	r.stage = action
	w := &r.w
	full := action == "remove" && r.input.Mode == "full"
	var site driver.Site
	var err error
	if full {
		site, err = r.inspectRemoval(ctx, false)
		if err == nil && !site.Exists {
			// Only the local task transaction remains. Do not repeat down or remove.
			if w.Type == TypeDockerCompose {
				return r.o.observeReleasedVolumes(ctx, *w, r.ref, nil)
			}
			return nil
		}
	} else {
		site, err = r.command(ctx, driver.ProjectCommand{Op: "inspect"})
	}
	if err != nil {
		return err
	}
	if !site.Exists || w.Touched == 0 && w.Runtime.Intent == "" {
		return projectConflict("identity_mismatch")
	}
	if !w.Runtime.knownUnit(site) {
		return projectConflict("unit_identity")
	}
	if action == "start" || action == "restart" || action == "trigger" {
		if w.Runtime.blockReason() != "" {
			return projectConflict(w.Runtime.blockReason())
		}
		if w.Type == TypeDockerCompose {
			mounts := w.Runtime.Compose.MountSHA
			if mounts == "" || site.Compose == nil || site.Compose.Proof.MountSHA != mounts {
				return apperr.New(409, apperr.CodeConflict, "无法按上次发布核实容器挂载，请检查后重新部署", map[string]string{"reason": "volume_mismatch"})
			}
		}
		if !publishedIntact(*w, site) {
			w.Runtime.Unverified = true
			return projectConflict("release_unverified")
		}
	}
	if action == "remove" {
		kept, err := r.verifyRemoval(ctx, site)
		if err != nil {
			return err
		}
		if err = r.interruptedStage(ctx, false); err != nil {
			return err
		}
		if kept && !full {
			r.markUninstalled()
			return nil
		}
	}
	if action == "remove" && w.Type == TypeDockerCompose {
		site, err = r.downCompose(ctx, site)
		if err != nil {
			return err
		}
	}
	if action == "remove" {
		prior := w.Runtime
		intent := removalIntent{Task: r.job.Task.ID, Scope: r.removalScope()}
		if full {
			w.Runtime.FullRemoval = &intent
		} else {
			hash, managed := retainedPaths(site)
			w.Runtime.KeepRemoval = &keepRemovalIntent{removalIntent: intent, RetainedHash: hash, Managed: managed}
			w.Runtime.FullRemoval = nil
		}
		if err = r.persist(ctx, r.o.workloads.db); err != nil {
			w.Runtime = prior
			return err
		}
	}
	out, err := r.command(ctx, driver.ProjectCommand{Op: action, Mode: r.input.Mode, Expected: &site, Executable: w.Runtime.ReleasedExecutable})
	if err != nil {
		if full && out.Error != "" {
			w.Runtime.FullRemoval = nil
		}
		if action == "remove" && !full && (out.Error == "preview_stale" || out.Error == "identity_mismatch" || out.Error == "timer_running") {
			w.Runtime.KeepRemoval = nil
		}
		if out.Logs != "" {
			_, _ = io.WriteString(r.job.Output, out.Logs)
		}
		if w.Type == TypeSystemdTimer {
			if observed, e := r.command(ctx, driver.ProjectCommand{Op: "inspect"}); e == nil {
				r.observe(observed)
			}
		}
		return err
	}
	if action == "remove" {
		if r.input.Mode == "full" && out.Exists || r.input.Mode == "keep_data" && (!out.Exists || out.Manifest != nil || out.Plan != nil || out.Release != nil || out.EnvSHA != "" || out.UnitSHA != "" || out.TimerSHA != "" || out.Unit != "absent") {
			return projectConflict("remove_unverified")
		}
		r.markUninstalled()
		return nil
	} else if w.Type == TypeDockerCompose {
		r.receipt = out.Restore
		r.observe(out)
		return nil
	} else if w.Type == TypeSystemdTimer {
		r.receipt = out.Restore
		r.observe(out)
		if action == "start" && (out.Unit != "enabled" || !out.Enabled) || action == "stop" && (out.Unit != "disabled" || out.Enabled) ||
			action == "trigger" && (out.Unit != site.Unit || out.Enabled != site.Enabled) {
			return projectConflict("control_failed")
		}
		return nil
	} else if action == "stop" && out.Unit != "stopped" || action != "stop" && out.Unit != "running" {
		return projectConflict("control_failed")
	}
	r.receipt = out.Restore
	r.observe(out)
	return nil
}
