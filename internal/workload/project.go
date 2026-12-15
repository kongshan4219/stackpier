package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type ProjectStatus struct {
	InitialBackup      *InitialBackup `json:"initial_backup,omitempty"`
	ServerDeleting     bool           `json:"server_deleting"`
	detail             bool
	TemplateName       string       `json:"template_name"`
	TemplateID         string       `json:"template_id"`
	LegacyTemplateName string       `json:"legacy_template_name"`
	TemplateIdentity   string       `json:"template_identity"`
	Latest             *int64       `json:"latest_version"`
	Deployed           *int64       `json:"deployed_version"`
	Synced             *int64       `json:"synced_version"`
	Touched            int          `json:"touched"`
	Runtime            runtimeState `json:"runtime"`
	Validated          *int64       `json:"validated_version,omitempty"`
}

// Task identities are separate: a step, the latest sync and the last
// published configuration may all have different owners.
type runtimeState struct {
	Compose            driver.ComposeProof
	Services           []driver.ProjectService
	FullRemoval        *removalIntent     `json:",omitempty"`
	KeepRemoval        *keepRemovalIntent `json:",omitempty"`
	Stage              *stagedTransfer    `json:",omitempty"`
	Intent             string
	PlanHash           string
	PriorPlanHash      string `json:",omitempty"`
	ManifestHash       string
	StepHash           string
	ReleaseHash        string
	PendingReleaseHash string
	PendingUnitSHA     string
	PendingTimerSHA    string
	PendingEnvSHA      string
	PendingDesired     string
	PendingExecutable  string
	PublishTask        string
	SyncTask           string
	ReleaseTask        string
	StepTask           string
	StepTarget         *int64
	Incomplete         bool
	Unverified         bool
	Removed            bool
	UnitSHA            string
	TimerSHA           string
	EnvSHA             string
	ReleasedExecutable string
}

// Recovery metadata is independent of the editable configuration and secret inputs.
func (r runtimeState) knownPlan(s driver.Site) bool {
	if s.Plan == nil {
		return true
	}
	hash := objectHash(s.Plan)
	if s.Plan.Task == r.StepTask {
		return hash == r.PlanHash
	}
	// The last inspected plan can still be on disk if the manager died
	// before its replacement. Its digest includes the original task ID.
	return hash == r.PriorPlanHash && s.Plan.To == version(r.StepTarget) &&
		(s.Manifest == nil || s.Manifest.Task != r.StepTask)
}

func (r runtimeState) knownRelease(s driver.Site) bool {
	if s.Release == nil {
		return r.ReleaseTask == ""
	}
	h := objectHash(s.Release)
	return r.ReleaseTask != "" && s.Release.Task == r.ReleaseTask && h == r.ReleaseHash ||
		r.PublishTask != "" && s.Release.Task == r.PublishTask && h == r.PendingReleaseHash
}

func (r runtimeState) knownManifest(s driver.Site) bool {
	if s.Manifest == nil {
		return r.SyncTask == ""
	}
	h := objectHash(s.Manifest)
	return r.SyncTask != "" && s.Manifest.Task == r.SyncTask && h == r.ManifestHash ||
		r.StepTask != "" && s.Manifest.Task == r.StepTask && h == r.StepHash
}

func (r runtimeState) knownUnit(s driver.Site) bool {
	return (s.UnitSHA == "" || s.UnitSHA == r.UnitSHA || s.UnitSHA == r.PendingUnitSHA) &&
		(s.TimerSHA == "" || s.TimerSHA == r.TimerSHA || s.TimerSHA == r.PendingTimerSHA)
}

func (r runtimeState) blockReason() string {
	if r.Incomplete {
		return "sync_incomplete"
	}
	if r.Unverified {
		return "release_unverified"
	}
	return ""
}

func (w Workload) marshalProject() ([]byte, error) {
	var reason *string
	if why := w.Runtime.blockReason(); why != "" {
		reason = &why
	}
	result := map[string]any{"id": w.ID, "server_id": w.ServerID, "slug": w.Slug, "type": w.Type,
		"name": w.Name, "description": w.Description, "spec_json": w.Spec, "env_json": w.Env, "desired_state": w.DesiredState,
		"template_name": w.TemplateName, "template_id": w.TemplateID, "latest_version": w.Latest, "synced_version": w.Synced, "deployed_version": w.Deployed,
		"config_revision": w.ConfigRevision, "deployed_revision": w.DeployedRevision, "has_pending_changes": w.HasPendingChanges,
		"observed_state": w.ObservedState, "last_synced_at": w.LastSyncedAt, "created_at": w.CreatedAt, "updated_at": w.UpdatedAt,
		"sync_incomplete": w.Runtime.Incomplete, "sync_target_version": w.Runtime.StepTarget, "start_block_reason": reason,
		"remote_touched": w.Touched != 0 || w.Runtime.Intent != "", "uninstalled": w.Runtime.Removed, "server_deleting": w.ServerDeleting}
	if w.Type == TypeDockerCompose && w.detail {
		result["compose_services"] = nil
		if w.ObservedState != ObservedStateServerOffline {
			services := slices.Clone(w.Runtime.Services)
			for i, s := range services {
				services[i].Containers = slices.Clone(s.Containers)
				for j := range services[i].Containers {
					services[i].Containers[j].ID = ""
					services[i].Containers[j].Image = ""
				}
			}
			result["compose_services"] = services
		}
	}
	if w.Validated != nil {
		result["validated_version"] = w.Validated
	}
	if w.InitialBackup != nil {
		result["initial_backup"] = w.InitialBackup
	}
	return json.Marshal(result)
}

func projectConflict(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "当前状态不允许此操作，请重新核对", map[string]any{"reason": reason})
}
func busy(id string) error {
	return apperr.New(409, apperr.CodeWorkloadBusy, "已有任务正在执行或等待执行", map[string]string{"active_task_id": id})
}

func noNull(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case map[string]any:
		for _, child := range x {
			if !noNull(child) {
				return false
			}
		}
	case []any:
		for _, child := range x {
			if !noNull(child) {
				return false
			}
		}
	}
	return true
}

func decodeProject(w *Workload, fields map[string]json.RawMessage, create bool) error {
	if len(fields) == 0 {
		return validationError("body", "required", "请填写工作负载配置")
	}
	old := w.TemplateID
	allowed := map[string]any{"template_name": &w.TemplateName, "name": &w.Name, "description": &w.Description, "desired_state": &w.DesiredState, "spec_json": &w.Spec, "env_json": &w.Env}
	allowed["template_id"] = &w.TemplateID
	allowed["initial_backup"] = &w.InitialBackup
	var clear bool
	if !create {
		allowed["clear_initial_backup"] = &clear
	}
	if fields["initial_backup"] != nil {
		w.InitialBackup = nil
	}
	if create {
		allowed["server_id"] = &w.ServerID
		allowed["type"] = &w.Type
		allowed["slug"] = &w.Slug
	}
	if fields["env_json"] != nil {
		w.Env = nil
	}
	for k, raw := range fields {
		var check any
		dst, ok := allowed[k]
		if !ok || json.Unmarshal(raw, &check) != nil || !noNull(check) || json.Unmarshal(raw, dst) != nil {
			return validationError(k, "invalid_value", "字段无效或不受支持")
		}
	}
	if fields["clear_initial_backup"] != nil && (!clear || fields["initial_backup"] != nil) {
		return validationError("clear_initial_backup", "invalid_value", "请明确解除绑定或重新选择")
	}
	if clear || fields["initial_backup"] != nil {
		if w.Touched != 0 || w.Runtime.Intent != "" || w.DeployedRevision > 0 || !clear && w.InitialBackup != nil && w.InitialBackup.Phase != "" {
			return projectConflict("restore_consumed")
		}
		if clear {
			w.InitialBackup = nil
		}
	}
	if w.Type != TypeBinary && w.Type != TypeSystemdService && w.Type != TypeSystemdTimer && w.Type != TypeDockerCompose {
		return validationError("type", "unsupported", "请选择支持的工作负载类型")
	}
	if _, err := validateServerID(w.ServerID); err != nil {
		return err
	}
	if err := ValidateSlug(w.Slug); err != nil {
		return err
	}
	var err error
	if w.Name, err = validateName(w.Name); err != nil {
		return err
	}
	if w.Description, err = validateDescription(w.Description); err != nil {
		return err
	}
	if w.DesiredState == "" {
		return validationError("desired_state", "required", "请选择期望状态")
	}
	if err = validateDesiredState(w.Type, w.DesiredState); err != nil {
		return err
	}
	if old != w.TemplateID && !create {
		if w.Touched != 0 || w.Runtime.Intent != "" {
			return projectConflict("template_bound")
		}
		if w.InitialBackup != nil && fields["initial_backup"] == nil {
			return projectConflict("restore_bound")
		}
		if fields["env_json"] == nil {
			w.Env = nil
		}
		if fields["spec_json"] == nil {
			return validationError("spec_json", "required", "更换模板时请重新填写程序配置")
		}
	}
	if w.Env, err = validateEnv(w.Env); err != nil {
		return err
	}
	if w.Env == nil {
		w.Env = map[string]string{}
	}
	render := driver.RenderEnvFile
	if w.Type == TypeDockerCompose {
		render = driver.RenderComposeEnvFile
	}
	if _, err = render(w.Env); err != nil {
		return err
	}
	var spec map[string]json.RawMessage
	var program driver.ProjectProgram
	if json.Unmarshal(w.Spec, &spec) != nil || json.Unmarshal(w.Spec, &program) != nil {
		return validationError("spec_json", "invalid_value", "请填写对应类型的运行配置")
	}
	keys := []string{"working_dir", "run_user"}
	switch w.Type {
	case TypeDockerCompose:
		keys = []string{"compose_file"}
	case TypeBinary:
		keys = append(keys, "executable", "args", "restart_policy")
	case TypeSystemdService:
		keys = append(keys, "exec_start", "restart_policy")
	case TypeSystemdTimer:
		keys = append(keys, "exec_start", "schedule_type", "schedule", "persistent")
	}
	for k := range spec {
		if !slices.Contains(keys, k) {
			return validationError("spec_json."+k, "unknown_field", "不支持此配置项")
		}
	}
	if w.Type == TypeSystemdTimer {
		if _, err = ResolveTimerSchedules(program.ScheduleType, program.Schedule); err != nil {
			return err
		}
	}
	if err = program.Normalize(w.Type); err != nil {
		return err
	}
	w.Spec, err = json.Marshal(program)
	return err
}

func validateProgram(w Workload, v artifact.Version) error {
	var b driver.ProjectProgram
	if err := json.Unmarshal(w.Spec, &b); err != nil {
		return err
	}
	for _, field := range []struct{ name, path, kind string }{{"executable", b.Executable, "file"}, {"compose_file", b.ComposeFile, "file"}, {"working_dir", b.WorkingDir, "directory"}} {
		if field.path == "" || field.kind == "directory" && field.path == "." {
			continue
		}
		if !slices.ContainsFunc(v.Entries, func(e artifact.Entry) bool { return e.Path == field.path && e.Type == field.kind }) {
			return apperr.New(400, apperr.CodeValidationError, "所选路径在登记版本中不存在或类型不符", map[string]any{"reason": "invalid_path", "field": "spec_json." + field.name, "path": field.path, "version": v.Number})
		}
	}
	return nil
}

func (s *Service) SaveProject(ctx context.Context, id string, fields map[string]json.RawMessage) (Workload, error) {
	create := id == ""
	w := Workload{ID: uuid.NewString()}
	var err error
	if !create {
		w, err = s.Get(ctx, id)
		if err != nil {
			return Workload{}, err
		}
	}
	oldID := w.TemplateID
	// Resolve compatibility inputs once. A task or saved workload always pins an ID.
	if create || fields["template_name"] != nil || fields["template_id"] != nil {
		var id, name string
		if raw, ok := fields["template_id"]; ok && (json.Unmarshal(raw, &id) != nil || id == "") {
			return Workload{}, validationError("template_id", "invalid_value", "模板 ID 无效")
		}
		if raw, ok := fields["template_name"]; ok && (json.Unmarshal(raw, &name) != nil || name == "") {
			return Workload{}, validationError("template_name", "invalid_value", "模板名称无效")
		}
		if id == "" && name == "" {
			return Workload{}, validationError("template_id", "required", "请选择项目模板")
		}
		var actual, label string
		err = s.db.QueryRowContext(ctx, `SELECT template_id,template_name FROM project_templates
   WHERE (?='' OR template_id=?) AND (?='' OR template_name=?)`, id, id, name, name).Scan(&actual, &label)
		if errors.Is(err, sql.ErrNoRows) {
			return Workload{}, projectConflict("template_changed")
		}
		if err != nil {
			return Workload{}, err
		}
		fields = maps.Clone(fields)
		fields["template_id"], _ = json.Marshal(actual)
		fields["template_name"], _ = json.Marshal(label)
	}
	if err = s.applyDisasterConfig(ctx, &fields); err != nil {
		return Workload{}, err
	}
	if err = decodeProject(&w, fields, create); err != nil {
		return Workload{}, err
	}
	unlock, err := s.acquireServerOperation(ctx, w.ServerID)
	if err != nil {
		return Workload{}, err
	}
	defer unlock()
	srv, err := s.servers.GetByID(ctx, w.ServerID)
	if errors.Is(err, server.ErrNotFound) {
		return Workload{}, resourceNotFound("server", w.ServerID)
	}
	if err != nil {
		return Workload{}, err
	}
	if w.Touched == 0 && w.Runtime.Intent == "" {
		ref := driver.WorkloadRef{Target: s.servers.RemoteTarget(srv), ManagedRoot: srv.ManagedRoot, Slug: w.Slug, WorkloadDir: WorkloadDir(srv.ManagedRoot, w.Slug)}
		if err = s.checkDirectory(ctx, w.Type, ref); err != nil {
			return Workload{}, err
		}
	}
	release, err := s.templates.Reserve(w.TemplateID)
	if err != nil {
		return Workload{}, err
	}
	defer release()
	if fields["template_name"] != nil {
		var match bool
		if err = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM project_templates WHERE template_name=? AND template_id=?)", w.TemplateName, w.TemplateID).Scan(&match); err != nil {
			return Workload{}, err
		}
		if !match {
			return Workload{}, projectConflict("template_changed")
		}
	}
	versions, err := s.templates.Chain(ctx, w.TemplateID, w.restoreTarget(), 0)
	if err != nil {
		return Workload{}, err
	}
	v := versions[0]
	binding, err := s.planDraftBinding(ctx, w, versions, fields["initial_backup"] != nil || fields["clear_initial_backup"] != nil)
	if err != nil {
		return Workload{}, err
	}
	if err = validateProgram(w, v); err != nil {
		return Workload{}, err
	}
	if binding.changed && s.backupMark != nil {
		if err = s.backupMark(); err != nil {
			return Workload{}, err
		}
	}
	env, _ := json.Marshal(w.Env)
	now := clock.FormatRFC3339(clock.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Workload{}, err
	}
	defer tx.Rollback()
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO workloads(id,server_id,template_id,slug,name,description,type,spec_json,env_json,desired_state,created_at,updated_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, w.ID, w.ServerID, w.TemplateID, w.Slug, w.Name, w.Description, w.Type, string(w.Spec), string(env), w.DesiredState, now, now)
		if isUniqueConstraintError(err) {
			return Workload{}, slugConflictError()
		}
	} else {
		if err = checkBackupClaim(ctx, tx, w.ID); err != nil {
			return Workload{}, err
		}
		if oldID != w.TemplateID || binding.changed || w.restoreTarget() > 0 {
			active, e := s.getActiveTaskCheck()(ctx, tx, w.ID)
			if e != nil {
				return Workload{}, e
			}
			if active != "" {
				return Workload{}, busy(active)
			}
		}
		var res sql.Result
		res, err = tx.ExecContext(ctx, `UPDATE workloads SET name=?,description=?,template_id=?,desired_state=?,env_json=?,spec_json=?,config_revision=config_revision+1,updated_at=?
 WHERE id=? AND config_revision=? AND template_id=? AND (template_id=? OR (remote_touched=0 AND coalesce(json_extract(runtime_json,'$.Intent'),'')=''))`,
			w.Name, w.Description, w.TemplateID, w.DesiredState, string(env), string(w.Spec), now, w.ID, w.ConfigRevision, oldID, w.TemplateID)
		if err == nil {
			if n, _ := res.RowsAffected(); n != 1 {
				return Workload{}, projectConflict("configuration_changed")
			}
		}
	}
	if err != nil {
		return Workload{}, err
	}
	if err = binding.save(ctx, tx, w, now); err != nil {
		return Workload{}, err
	}
	saved, _, err := s.GetByIDTx(ctx, tx, w.ID)
	if err != nil {
		return Workload{}, err
	}
	saved.Validated = &v.Number
	return saved, tx.Commit()
}

func (s *Service) DeleteDraft(ctx context.Context, id string) error {
	if strings.TrimSpace(id) != id {
		return resourceNotFound("workload", id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w, _, err := s.GetByIDTx(ctx, tx, id)
	if err != nil {
		return err
	}
	release, err := s.servers.Observe(ctx, w.ServerID)
	if err != nil {
		return err
	}
	defer release()
	active, err := s.getActiveTaskCheck()(ctx, tx, id)
	if err != nil {
		return err
	}
	if active != "" {
		return busy(active)
	}
	if w.Touched != 0 || w.Runtime.Intent != "" || w.Deployed != nil {
		return apperr.New(409, apperr.CodeWorkloadRemoteActive, "已写入目标机或结果待核实，请使用卸载", nil)
	}
	if err = checkBackupClaim(ctx, tx, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM workloads WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}
