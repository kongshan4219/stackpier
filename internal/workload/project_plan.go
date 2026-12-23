package workload

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type projectChange struct {
	Service string `json:"service,omitempty"`
	Version int64  `json:"version,omitempty"`
	Path    string `json:"path,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}
type DeploymentPreview struct {
	BackupImpact     *deploymentBackupImpact   `json:"backup_impact,omitempty"`
	Restore          *restorePreview           `json:"restore,omitempty"`
	ExpiresAt        *time.Time                `json:"expires_at,omitempty"`
	Template         string                    `json:"template_name"`
	Deployed         *int64                    `json:"deployed_version"`
	Synced           *int64                    `json:"synced_version"`
	Target           int64                     `json:"target_version"`
	Sequence         []int64                   `json:"sync_versions"`
	Revision         int                       `json:"config_revision"`
	DeployedRevision int                       `json:"deployed_revision"`
	Pending          bool                      `json:"has_pending_changes"`
	Changes          map[string]int            `json:"file_changes"`
	Repairs          []projectChange           `json:"repairs"`
	Extras           []projectChange           `json:"extra_deletions"`
	Overwrites       []projectChange           `json:"unexpected_overwrites"`
	Conflicts        []projectChange           `json:"conflicts"`
	Create           []string                  `json:"create_directories"`
	Removed          []driver.RemovedContainer `json:"removed_services"`
	Token            string                    `json:"deploy_token,omitempty"`
}
type syncStep struct {
	version      artifact.Version
	ops          []driver.StepOperation
	extraDeletes []string
}
type syncPlan struct {
	Compose  bool
	Final    artifact.Version
	Preview  DeploymentPreview
	Steps    []syncStep
	Scope    map[string]string
	Versions []int64
	Settled  bool
}

func version(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
func identity(w Workload) driver.ProjectIdentity {
	id := driver.ProjectIdentity{Server: w.ServerID, ID: w.ID, Slug: w.Slug, Type: w.Type}
	if b := w.InitialBackup; b != nil {
		id.RestoreID, id.RestoreBackupID = b.ID, b.BackupID
	}
	if w.TemplateIdentity == "legacy" || w.TemplateIdentity == "migrating" {
		id.Template = w.LegacyTemplateName
	} else {
		id.TemplateID = w.TemplateID
	}
	return id
}

func (w Workload) ownsManifest(site driver.Site) bool {
	m := site.Manifest
	if m == nil || m.ID != w.ID {
		return false
	}
	if m.TemplateID != "" {
		return m.Template == "" && m.TemplateID == identity(w).TemplateID
	}
	// The last sync receipt predates the identity migration. Its exact
	// task and digest remain pinned until the next successful sync.
	return m.Template != "" && (m.Template == identity(w).Template || w.TemplateIdentity == "uuid" && w.Runtime.knownManifest(site))
}
func digest(s string) string  { v := sha256.Sum256([]byte(s)); return hex.EncodeToString(v[:]) }
func objectHash(v any) string { b, _ := json.Marshal(v); return digest(string(b)) }
func siteError(err error) projectChange {
	c := projectChange{Reason: "check_failed", Message: "无法核实目标机或快照"}
	var ae *apperr.AppError
	if errors.As(err, &ae) {
		c.Message = ae.Message
		switch d := ae.Details.(type) {
		case map[string]string:
			c.Reason = d["reason"]
			c.Path = d["path"]
		case map[string]any:
			c.Reason, _ = d["reason"].(string)
			c.Path, _ = d["path"].(string)
			c.Service, _ = d["service"].(string)
		}
	}
	return c
}
func newPlan(w Workload) *syncPlan {
	return &syncPlan{Scope: map[string]string{}, Preview: DeploymentPreview{
		Template: w.TemplateName, Deployed: w.Deployed, Synced: w.Synced, Target: version(w.Latest), Revision: w.ConfigRevision,
		DeployedRevision: w.DeployedRevision, Pending: w.ConfigRevision != w.DeployedRevision,
		Changes: map[string]int{"added": 0, "modified": 0, "deleted": 0}, Sequence: []int64{}, Repairs: []projectChange{}, Extras: []projectChange{}, Overwrites: []projectChange{}, Conflicts: []projectChange{}, Create: []string{}, Removed: []driver.RemovedContainer{},
	}}
}
func entriesByPath(entries []artifact.Entry) map[string]artifact.Entry {
	result := make(map[string]artifact.Entry, len(entries))
	for _, e := range entries {
		result[e.Path] = e
	}
	return result
}
func top(rel string) string { name, _, _ := strings.Cut(rel, "/"); return name }
func (p *syncPlan) issue(v int64, path, reason, message string) {
	p.Preview.Conflicts = append(p.Preview.Conflicts, projectChange{Version: v, Path: path, Reason: reason, Message: message})
}
func (p *syncPlan) change(dst *[]projectChange, v int64, e artifact.Entry, kind string) {
	*dst = append(*dst, projectChange{Version: v, Path: e.Path})
	p.Scope[fmt.Sprintf("%d/%s/%s", v, kind, e.Path)] = objectHash(e)
}

// Simulate every adjacent step, carrying only independent top-level data
// forward. Type replacements delete children before parents, then create
// parents before children. No recursive delete is inferred from a directory.
func (p *syncPlan) step(old, actual map[string]artifact.Entry, next artifact.Version, partial *driver.SyncPlan) map[string]artifact.Entry {
	v := next.Number
	managed := map[string]bool{}
	for name := range old {
		managed[top(name)] = true
	}
	previous := map[string]driver.StepOperation{}
	if partial != nil {
		for _, op := range partial.Ops {
			previous[op.Path] = op
		}
	}
	desired := entriesByPath(next.Entries)
	for name, op := range previous {
		if op.Action == "delete" {
			continue
		}
		f, ok := actual[name]
		if ok && f.Type == op.Type && f.SHA == op.SHA {
			managed[top(name)] = true
			old[name] = f
		}
	}
	result := map[string]artifact.Entry{}
	var deletes, writes []driver.StepOperation
	var extraDeletes []string
	names := make([]string, 0, len(actual))
	for k := range actual {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		f := actual[name]
		if !managed[top(name)] {
			result[name] = f
			if name == top(name) {
				if _, ok := desired[name]; ok {
					p.issue(v, name, "runtime_data_conflict", "该版本将占用独立运行数据")
				}
			}
			continue
		}
		prior, tracked := old[name]
		dest, wanted := desired[name]
		if tracked && prior.Type != f.Type {
			p.issue(v, name, "type_conflict", "现场类型与原清单不符")
			continue
		}
		if !tracked && wanted && dest.Type != f.Type {
			p.issue(v, name, "type_conflict", "新文件与现场类型冲突")
			continue
		}
		if !tracked && !wanted {
			p.change(&p.Preview.Extras, v, f, "delete")
			extraDeletes = append(extraDeletes, name)
		}
		if f.Type == "file" && (tracked && prior.SHA != f.SHA || !tracked && wanted) && (!wanted || dest.SHA != f.SHA) {
			p.change(&p.Preview.Overwrites, v, f, "overwrite")
		}
		if !wanted || dest.Type != f.Type {
			deletes = append(deletes, driver.StepOperation{Action: "delete", Path: name, Type: f.Type})
			if f.Type == "file" {
				p.Preview.Changes["deleted"]++
			}
		}
	}
	slices.Reverse(deletes)
	for _, dest := range next.Entries {
		name := dest.Path
		result[name] = dest
		actualEntry, found := actual[name]
		prior, tracked := old[name]
		if found && actualEntry.Type == dest.Type && actualEntry.SHA == dest.SHA {
			continue
		}
		action := "create"
		if tracked && (!found || prior.SHA != actualEntry.SHA) {
			action = "repair"
			p.change(&p.Preview.Repairs, v, dest, "repair")
		} else if found && actualEntry.Type == dest.Type {
			action = "update"
		}
		if dest.Type == "file" {
			if found && actualEntry.Type == dest.Type {
				p.Preview.Changes["modified"]++
			} else {
				p.Preview.Changes["added"]++
			}
		}
		writes = append(writes, driver.StepOperation{Action: action, Path: name, Type: dest.Type, SHA: dest.SHA})
	}
	p.Steps = append(p.Steps, syncStep{version: next, ops: append(append([]driver.StepOperation{}, deletes...), writes...), extraDeletes: extraDeletes})
	p.Preview.Sequence = append(p.Preview.Sequence, v)
	return result
}

func (p *syncPlan) simulate(w Workload, site driver.Site, chain []artifact.Version) {
	for _, v := range chain {
		p.Versions = append(p.Versions, v.Number)
	}
	if !site.Exists && w.Runtime.Intent != "" {
		p.issue(0, "state/identity.json", "identity_mismatch", "首次建立结果未确认，已保留原绑定。请核对原服务器和受管根目录，勿手工补建身份文件")
		return
	}
	if !site.Exists && w.Touched != 0 || site.Exists && w.Touched == 0 && w.Runtime.Intent == "" {
		p.issue(0, "", "identity_mismatch", "目标目录与实例建立记录不符")
		return
	}
	if !w.Runtime.knownRelease(site) {
		p.issue(0, "state/release.json", "unknown_release", "无法核实最近一次发布记录")
		return
	}
	if !w.Runtime.knownUnit(site) {
		p.issue(0, "", "unit_identity", "无法核实目标服务单元")
		return
	}
	actual := entriesByPath(site.Entries)
	var old []artifact.Entry
	start := 0
	current := version(w.Synced)
	plan := site.Plan
	if !w.Runtime.knownPlan(site) {
		p.issue(0, "state/sync-plan.json", "unknown_plan", "同步计划无法核实")
		return
	}
	if m := site.Manifest; m != nil {
		if !w.ownsManifest(site) {
			p.issue(0, "state/version.json", "identity_mismatch", "文件清单归属不符")
			return
		}
		committed := w.Runtime.StepTask != "" && m.Task == w.Runtime.StepTask && m.Version == version(w.Runtime.StepTarget)
		if !committed && (m.Task != w.Runtime.SyncTask || m.Version != current) {
			p.issue(m.Version, "state/version.json", "unknown_version", "同步版本无法核实")
			return
		}
		idx := slices.IndexFunc(chain, func(v artifact.Version) bool { return v.Number == m.Version })
		if idx < 0 || !slices.Equal(chain[idx].Entries, m.Entries) {
			p.issue(m.Version, "state/version.json", "manifest_mismatch", "文件清单与快照不符")
			return
		}
		if committed {
			p.Preview.Sequence = append(p.Preview.Sequence, m.Version)
			if !matchesFiles(m.Entries, actual) {
				p.issue(m.Version, "", "unverified_step", "已提交的同步步骤无法核验")
				return
			}
			p.Settled = true
			plan = nil
		}
		old = m.Entries
		start = idx
		if committed || start+1 < len(chain) && (plan != nil && plan.To != m.Version || m.Version == version(w.Deployed) && !w.Runtime.Incomplete) {
			start++
		}
	} else if current != 0 {
		p.issue(current, "state/version.json", "missing_manifest", "远端缺少已同步版本清单")
		return
	}
	if plan != nil && (start >= len(chain) || plan.ID != w.ID || plan.To != chain[start].Number) {
		p.issue(plan.To, "state/sync-plan.json", "unknown_plan", "未完成的步骤与版本链不符")
		return
	}
	for _, v := range chain[start:] {
		actual = p.step(entriesByPath(old), actual, v, plan)
		old = v.Entries
		plan = nil
	}
}
func matchesFiles(entries []artifact.Entry, actual map[string]artifact.Entry) bool {
	expected := entriesByPath(entries)
	for _, e := range entries {
		if f, ok := actual[e.Path]; !ok || f.Type != e.Type || f.SHA != e.SHA {
			return false
		}
	}
	for name := range actual {
		if _, managed := expected[top(name)]; managed {
			if _, ok := expected[name]; !ok {
				return false
			}
		}
	}
	return true
}

func (o *Operations) plan(ctx context.Context, w Workload, ref driver.WorkloadRef, target int64) (*syncPlan, driver.Site, error) {
	p := newPlan(w)
	if w.restoreTarget() != 0 {
		target = w.restoreTarget()
	}
	from := version(w.Synced)
	if from == 0 && w.Runtime.StepTarget != nil {
		from = *w.Runtime.StepTarget
	}
	chain, err := o.workloads.templates.Chain(ctx, w.TemplateID, from, target)
	if err != nil {
		return p, driver.Site{}, err
	}
	final := chain[len(chain)-1]
	if final.TemplateID != "" && final.TemplateID != w.TemplateID {
		return p, driver.Site{}, projectConflict("template_changed")
	}
	p.Preview.Target = final.Number
	if err = validateProgram(w, final); err != nil {
		return p, driver.Site{}, err
	}
	command := driver.ProjectCommand{Op: "inspect", Identity: identity(w), Compose: composeCommand(w)}
	if w.Type == TypeDockerCompose {
		p.Compose = true
		p.Final = final
	}
	if w.Type == TypeSystemdTimer {
		var program driver.ProjectProgram
		if err = json.Unmarshal(w.Spec, &program); err != nil {
			return p, driver.Site{}, err
		}
		command.Calendars, err = ResolveTimerSchedules(program.ScheduleType, program.Schedule)
		if err != nil {
			return p, driver.Site{}, err
		}
	}
	site, err := o.projectDriver(w.Type).Project(ctx, ref, command)
	if err != nil {
		return p, site, err
	}
	if w.Type == TypeDockerCompose {
		p.simulateCompose(w, site, final)
	} else {
		p.simulate(w, site, chain)
	}
	if err = o.workloads.restorePreview(ctx, w, p, site); err != nil {
		return p, site, err
	}
	return p, site, p.destinationScope(ref)
}

func (p *syncPlan) simulateCompose(w Workload, site driver.Site, final artifact.Version) {
	p.Versions = append(p.Versions, final.Number)
	if !site.Exists && w.Runtime.Intent != "" {
		p.issue(0, "state/identity.json", "identity_mismatch", "首次建立结果未确认，已保留原绑定。请核对原服务器和受管根目录，勿手工补建身份文件")
		return
	}
	if !site.Exists && w.Touched != 0 || site.Exists && w.Touched == 0 && w.Runtime.Intent == "" {
		p.issue(0, "", "identity_mismatch", "目标目录与实例建立记录不符")
		return
	}
	p.Preview.Sequence = []int64{final.Number}
	p.Steps = []syncStep{{version: final}}
	for _, e := range final.Entries {
		if e.Type == "file" {
			p.Preview.Changes["added"]++
		}
	}
}

func (p *syncPlan) destinationScope(ref driver.WorkloadRef) error {
	if p.Preview.Restore != nil {
		p.Scope["0/restore/destination"] = objectHash([]any{destination(ref), ref.Target.HostKeyFingerprint, ref.Target.Username, ref.Target.UseSudo})
	}
	return nil
}

func (o *Operations) preview(ctx context.Context, w Workload, ref driver.WorkloadRef) (*syncPlan, error) {
	ctx, cancel := queryContext(ctx, o.cfg.ProbeTimeoutSec)
	defer cancel()
	r := projectRun{o: o, w: w, ref: ref}
	var err error
	if w.restoreAbandoned() {
		err = projectConflict("source_unverified")
	} else {
		err = r.recoverRetained(ctx)
	}
	var p *syncPlan
	if err == nil {
		p, _, err = o.plan(ctx, r.w, ref, 0)
	} else {
		p = newPlan(w)
	}
	if err != nil {
		var ae *apperr.AppError
		if !errors.As(err, &ae) || ae.Status != 409 && ae.Status != 400 && !(w.restoreTarget() > 0 && (ae.Status == 422 || ae.Status == 503)) || ae.Code == apperr.CodeSSHHostKeyMismatch {
			return nil, err
		}
		p.Preview.Conflicts = append(p.Preview.Conflicts, siteError(err))
	}
	if w.Type == TypeDockerCompose {
		// A bind source may contain an interpolated environment value. Sign
		// the exact scope internally, show only redacted paths in the response.
		secrets := slices.Collect(maps.Values(w.Env))
		for i, rel := range p.Preview.Create {
			p.Preview.Create[i] = task.RedactString(rel, secrets...)
		}
		for i, c := range p.Preview.Conflicts {
			p.Preview.Conflicts[i].Path = task.RedactString(c.Path, secrets...)
		}
	}
	if len(p.Preview.Conflicts) == 0 {
		hash := objectHash([]any{w.ID, w.ServerID, ref.Target.Host, ref.Target.Port, ref.ManagedRoot, w.Slug, p.Preview, p.Scope, p.Versions})
		if p.Preview.Restore != nil {
			view := backup.Preview("restore_deploy", w.ID+"/"+hash, nil, nil)
			deadline := view["expires_at"].(time.Time)
			p.Preview.ExpiresAt = &deadline
			p.Preview.Token = hash + "." + view["confirm_token"].(string)
		} else {
			mac := hmac.New(sha256.New, o.deploymentKey[:])
			fmt.Fprintf(mac, "%s/%s", w.ID, hash)
			p.Preview.Token = hash + "." + hex.EncodeToString(mac.Sum(nil))
		}
	}
	return p, nil
}
func (o *Operations) PreviewProject(ctx context.Context, id string) (DeploymentPreview, error) {
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return DeploymentPreview{}, err
	}
	release, err := o.servers.Observe(ctx, w.ServerID)
	if err != nil {
		return DeploymentPreview{}, err
	}
	defer release()
	ref, _, _, err := o.reference(ctx, w)
	if err != nil {
		return DeploymentPreview{}, err
	}
	p, err := o.preview(ctx, w, ref)
	if err != nil {
		return DeploymentPreview{}, err
	}
	// Backup approval is advisory here. Do not bind the deployment token to
	// changes another administrator makes to a plan during this preview.
	if len(p.Preview.Conflicts) == 0 {
		p.Preview.BackupImpact, err = o.deploymentImpact(ctx, w, ref, p.Preview.Target)
		if err != nil {
			return DeploymentPreview{}, err
		}
	}
	return p.Preview, nil
}
