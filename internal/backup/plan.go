package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/schedule"
)

type Runner interface {
	PlannedSource(context.Context, string) (Source, error)
	BackupSource(context.Context, string) (Source, error)
	EnqueueBackup(context.Context, Run) (string, error)
	ReconcileBackup(context.Context, Run) (string, error)
}

type Controller struct {
	EnterBackup    func() (func(), bool)
	db             *sql.DB
	lib            *Library
	cfg            config.Config
	runner         Runner
	now            func() time.Time
	mu             sync.Mutex
	attemptActions sync.Map
	finishing      map[string]bool
	jobs           sync.WaitGroup
}

func NewController(db *sql.DB, l *Library, cfg config.Config, r Runner) *Controller {
	return &Controller{db: db, lib: l, cfg: cfg, runner: r, now: time.Now, finishing: map[string]bool{}}
}

type Timing struct {
	Cron     string `json:"cron"`
	Timezone string `json:"timezone"`
	CatchUp  *bool  `json:"catch_up"`
}

type Retry struct {
	MaxRetries int `json:"max_retries"`
	Interval   int `json:"interval_sec"`
}

type Member struct {
	ID         string     `json:"member_id"`
	WorkloadID string     `json:"workload_id"`
	Requires   []string   `json:"requires_success"`
	OnFailure  string     `json:"on_failure"`
	Retention  *Retention `json:"retention,omitempty"`
	Approved   string     `json:"approved_digest,omitempty"`
	Source     Source     `json:"source"`
	Reason     string     `json:"reason,omitempty"`
}

type Group struct {
	Mode    string   `json:"mode"`
	Members []Member `json:"members"`
}

type Trigger struct {
	From      string `json:"from_at"`
	Scheduled string `json:"scheduled_at"`
	Status    string `json:"status"`
	BatchID   string `json:"batch_id,omitempty"`
	Kind      string `json:"trigger,omitempty"`
}

type Plan struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Revision     int         `json:"revision"`
	Enabled      bool        `json:"enabled"`
	Schedule     Timing      `json:"schedule"`
	Retry        Retry       `json:"retry"`
	Retention    Retention   `json:"retention"`
	WebhookIDs   []string    `json:"webhook_ids"`
	Groups       []Group     `json:"groups"`
	Rules        []Rule      `json:"rules"`
	Next         []time.Time `json:"next_runs,omitempty"`
	LastBatch    string      `json:"last_batch_id,omitempty"`
	LastStatus   string      `json:"last_status,omitempty"`
	LastTriggers []Trigger   `json:"last_triggers,omitempty"`
}

func planInvalid(field string) error {
	return apperr.New(400, apperr.CodeValidationError, "请核对备份配置", map[string]any{"field": field})
}

func planConflict(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "备份范围或状态已改变", map[string]any{"reason": reason})
}

func planRead(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(404, apperr.CodeNotFound, "记录不存在", nil)
	}
	return err
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func planHash(v any) string {
	sum := sha256.Sum256([]byte(jsonText(v)))
	return hex.EncodeToString(sum[:])
}

func at(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (r Retention) validPolicy() bool {
	switch r.Mode {
	case "count":
		return r.Count > 0 && r.Days == 0
	case "duration":
		return r.Days > 0 && r.Count == 0
	case "calendar":
		return r.Count == 0 && r.Days == 0
	}
	return false
}

func (p *Plan) members() []*Member {
	var all []*Member
	for _, g := range p.Groups {
		for i := range g.Members {
			all = append(all, &g.Members[i])
		}
	}
	return all
}

func (p *Plan) future(now time.Time) error {
	clock, err := schedule.Parse(p.Schedule.Cron, p.Schedule.Timezone)
	if err != nil {
		return err
	}
	p.Next = nil
	for range 3 {
		now = clock.Next(now)
		if now.IsZero() {
			return planInvalid("schedule.cron")
		}
		p.Next = append(p.Next, now)
	}
	return nil
}

func uniqueStrings(values []string) bool {
	used := map[string]bool{}
	for _, v := range values {
		if v == "" || used[v] {
			return false
		}
		used[v] = true
	}
	return true
}

func (p *Plan) normalize(old *Plan, now time.Time) error {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || len(p.Name) > 240 || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
		return planInvalid("name")
	}
	if p.Schedule.Timezone == "" {
		p.Schedule.Timezone = "Asia/Shanghai"
	}
	if p.Schedule.CatchUp == nil {
		on := true
		p.Schedule.CatchUp = &on
	}
	if err := p.future(now); err != nil {
		return err
	}
	if p.Retry.Interval == 0 {
		p.Retry.Interval = 60
	}
	if p.Retry.MaxRetries < 0 || p.Retry.MaxRetries > 5 || p.Retry.Interval < 30 || p.Retry.Interval > 3600 {
		return planInvalid("retry")
	}
	if p.Retention == (Retention{}) {
		p.Retention = Retention{Mode: "count", Count: 7}
	}
	if !p.Retention.validPolicy() {
		return planInvalid("retention")
	}
	if p.WebhookIDs == nil {
		p.WebhookIDs = []string{}
	}
	if !uniqueStrings(p.WebhookIDs) {
		return planInvalid("webhook_ids")
	}
	previous := map[string]Member{}
	oldRules := map[string]bool{}
	p.Enabled = false
	p.LastBatch = ""
	p.LastStatus = ""
	p.LastTriggers = nil
	if old != nil {
		p.ID, p.Enabled = old.ID, old.Enabled
		for _, m := range old.members() {
			previous[m.ID] = *m
		}
		for _, r := range old.Rules {
			oldRules[r.ID] = true
		}
	} else {
		p.ID = uuid.NewString()
		p.Revision = 0
	}
	if len(p.Groups) == 0 || len(p.members()) > 1000 {
		return planInvalid("groups")
	}
	assigned := map[string]string{}
	workloads := map[string]bool{}
	all := []string{}
	for _, g := range p.Groups {
		if len(g.Members) == 0 || (g.Mode != "parallel" && g.Mode != "serial") {
			return planInvalid("groups")
		}
		for i := range g.Members {
			m := &g.Members[i]
			if m.Requires == nil {
				m.Requires = []string{}
			}
			if !uniqueStrings(m.Requires) {
				return planInvalid("requires_success")
			}
			for j, key := range m.Requires {
				if assigned[key] == "" {
					return planInvalid("requires_success")
				}
				m.Requires[j] = assigned[key]
			}
		}
		for i := range g.Members {
			m := &g.Members[i]
			key := m.ID
			if m.OnFailure == "" {
				m.OnFailure = "continue"
			}
			if m.WorkloadID == "" || workloads[m.WorkloadID] || assigned[key] != "" || m.Retention != nil && !m.Retention.validPolicy() || (m.OnFailure != "continue" && m.OnFailure != "stop") {
				return planInvalid("members")
			}
			workloads[m.WorkloadID] = true
			m.Source = Source{}
			m.Reason = ""
			m.Approved = ""
			if prior, ok := previous[key]; ok {
				m.Approved = prior.Approved
				m.Source = prior.Source
			} else {
				m.ID = uuid.NewString()
			}
			if key != "" {
				assigned[key] = m.ID
			}
			all = append(all, m.ID)
		}
	}
	if p.Rules == nil {
		p.Rules = []Rule{{ID: uuid.NewString(), MemberIDs: all, Compression: "gzip", DestinationIDs: []string{}, Retention: p.Retention}}
		return nil
	}
	seen := map[string]bool{}
	for i := range p.Rules {
		r := &p.Rules[i]
		if r.ID != "" && seen[r.ID] {
			return planInvalid("rule_id")
		}
		seen[r.ID] = true
		if !oldRules[r.ID] {
			r.ID = uuid.NewString()
		}
		if r.Retention == (Retention{}) {
			r.Retention = p.Retention
		}
		if r.Compression == "" {
			r.Compression = "gzip"
		}
		if r.DestinationIDs == nil {
			r.DestinationIDs = []string{}
		}
		if !r.Retention.validPolicy() || len(r.MemberIDs) == 0 || !uniqueStrings(r.MemberIDs) || !uniqueStrings(r.DestinationIDs) || (r.Compression != "none" && r.Compression != "gzip") {
			return planInvalid("rules")
		}
		for j, key := range r.MemberIDs {
			if assigned[key] == "" {
				return planInvalid("member_ids")
			}
			r.MemberIDs[j] = assigned[key]
		}
	}
	return nil
}

// Plan authorization covers the selected logical workload, registered server,
// template and destination policy. Script/config changes are authorized by
// template configuration and deployment, and bound separately per execution.
func (c *Controller) approval(p *Plan, m *Member) string {
	return c.planScope(p, m, false)
}

// Keep compatibility with stored plans and frozen pre-upgrade batches.
func (c *Controller) planScope(p *Plan, m *Member, legacy bool) string {
	scope := []any{"plan-scope-v2", m.WorkloadID, m.Source.ServerID, m.Source.TemplateID, c.cfg.WorkloadBackupDir}
	if legacy {
		scope = []any{m.WorkloadID, m.Source.ServerID, m.Source.ApprovalDigest, c.cfg.WorkloadBackupDir}
	}
	if c.lib != nil {
		scope = append(scope, c.lib.StoreID())
	}
	for _, r := range p.Rules {
		if !slices.Contains(r.MemberIDs, m.ID) {
			continue
		}
		scope = append(scope, r.ID, r.MemberIDs, r.Compression, r.DestinationIDs)
		for _, id := range r.DestinationIDs {
			for _, d := range c.cfg.BackupDestinations {
				if id == d.ID {
					scope = append(scope, d)
					if c.lib != nil && c.lib.roots[id] != nil {
						scope = append(scope, c.lib.roots[id].ID)
					}
				}
			}
		}
	}
	return planHash(scope)
}

func (c *Controller) inspect(ctx context.Context, p *Plan, approve bool) {
	for _, m := range p.members() {
		lookup := c.runner.PlannedSource
		if approve {
			lookup = c.runner.BackupSource
		}
		src, err := lookup(ctx, m.WorkloadID)
		m.Reason = ""
		if err != nil || src.WorkloadID != m.WorkloadID || src.ApprovalDigest == "" {
			m.Reason = "source_unavailable"
			if err != nil {
				m.Reason = libraryReason(err)
			}
			continue
		}
		// A legacy authorization is accepted only for its original registered
		// source and unchanged destination/store policy. New runs freeze the
		// current full execution digest, never the historical script digest.
		prior := m.Source
		legacy := m.Approved != "" && m.Approved == c.planScope(p, m, true) &&
			prior.WorkloadID == src.WorkloadID && prior.ServerID == src.ServerID && prior.TemplateID == src.TemplateID
		m.Source = src
		d := c.approval(p, m)
		if approve || legacy {
			m.Approved = d
		} else if m.Approved != d {
			m.Reason = "plan_scope_changed"
		}
	}
}

func loadPlan(ctx context.Context, db *sql.DB, id string) (p Plan, err error) {
	var raw string
	err = db.QueryRowContext(ctx, "SELECT plan_json FROM backup_plans WHERE id=? AND deleted_at IS NULL", id).Scan(&raw)
	if err != nil {
		return p, planRead(err)
	}
	err = json.Unmarshal([]byte(raw), &p)
	return
}

func (c *Controller) Plan(ctx context.Context, id string) (p Plan, err error) {
	if p, err = loadPlan(ctx, c.db, id); err != nil {
		return
	}
	c.inspect(ctx, &p, false)
	err = p.future(c.now())
	if err != nil {
		return
	}
	err = c.db.QueryRowContext(ctx, "SELECT id,status FROM backup_batches WHERE plan_id=? ORDER BY created_at DESC,id DESC LIMIT 1", p.ID).Scan(&p.LastBatch, &p.LastStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	rows, err := c.db.QueryContext(ctx, `SELECT t.from_at,t.scheduled_at,t.status,coalesce(t.batch_id,''),coalesce(b.trigger,'')
		FROM backup_triggers t LEFT JOIN backup_batches b ON b.id=t.batch_id
		WHERE t.plan_id=? ORDER BY t.scheduled_at DESC LIMIT 5`, id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var tr Trigger
		if err := rows.Scan(&tr.From, &tr.Scheduled, &tr.Status, &tr.BatchID, &tr.Kind); err != nil {
			return p, err
		}
		p.LastTriggers = append(p.LastTriggers, tr)
	}
	return p, rows.Err()
}

func planIDs(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (c *Controller) Plans(ctx context.Context, enabled, server, workload string) ([]Plan, error) {
	ids, err := planIDs(ctx, c.db, "SELECT id FROM backup_plans WHERE deleted_at IS NULL ORDER BY created_at DESC,id DESC")
	if err != nil {
		return nil, err
	}
	list := []Plan{}
	for _, id := range ids {
		p, err := c.Plan(ctx, id)
		if err != nil {
			return nil, err
		}
		if (enabled == "true" && !p.Enabled) || (enabled == "false" && p.Enabled) {
			continue
		}
		for _, m := range p.members() {
			if (server == "" || server == m.Source.ServerID) && (workload == "" || workload == m.WorkloadID) {
				list = append(list, p)
				break
			}
		}
	}
	return list, nil
}

func LoadRetention(ctx context.Context, db *sql.DB, planID string) (string, map[string]Retention, []Rule, error) {
	p, err := loadPlan(ctx, db, planID)
	if err != nil {
		return "", nil, nil, err
	}
	byWorkload := map[string]Retention{}
	for _, m := range p.members() {
		r := p.Retention
		if m.Retention != nil {
			r = *m.Retention
		}
		byWorkload[m.WorkloadID] = r
	}
	return p.Schedule.Timezone, byWorkload, p.Rules, nil
}

func (c *Controller) mark() error {
	if err := c.lib.Ready(); err != nil {
		return err
	}
	return c.cfg.MarkBackupUsed(c.lib.StoreID())
}

func (c *Controller) SavePlan(ctx context.Context, id string, p Plan) (Plan, error) {
	if err := EnsureActiveV2(ctx, c.db); err != nil {
		return p, err
	}
	var old *Plan
	if id != "" {
		orig, err := loadPlan(ctx, c.db, id)
		if err != nil {
			return p, err
		}
		if p.Revision != orig.Revision {
			return p, revisionError(orig.Revision)
		}
		old = &orig
	}
	if err := p.normalize(old, c.now()); err != nil {
		return p, err
	}
	c.inspect(ctx, &p, false)
	if err := c.mark(); err != nil {
		return p, err
	}
	reset := old == nil || jsonText(p.Schedule) != jsonText(old.Schedule)
	return c.persist(ctx, p, reset, false)
}

func revisionError(n int) error {
	return apperr.New(409, apperr.CodeConflict, "计划修订已改变", map[string]any{"reason": "revision_changed", "revision": n})
}

func (c *Controller) persist(ctx context.Context, p Plan, reset, remove bool) (Plan, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	stamp := at(c.now())
	p.Revision++
	if err = p.future(c.now()); err != nil {
		return p, err
	}
	next := at(p.Next[0])
	if !p.Enabled {
		next = ""
	}
	if p.Revision == 1 {
		_, err = tx.ExecContext(ctx, "INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,created_at) VALUES(?,1,?,0,?,?,?)", p.ID, p.Name, jsonText(p), stamp, stamp)
	} else {
		var deleted any
		if remove {
			if err = checkIdle(ctx, tx, p.ID); err != nil {
				return p, err
			}
			deleted = stamp
		}
		result, e := tx.ExecContext(ctx, `UPDATE backup_plans SET revision=?,name=?,enabled=?,plan_json=?,cursor=CASE WHEN ? THEN ? ELSE cursor END,next_at=CASE WHEN ? THEN ? ELSE next_at END,deleted_at=? WHERE id=? AND revision=? AND deleted_at IS NULL`, p.Revision, p.Name, p.Enabled, jsonText(p), reset, stamp, reset, next, deleted, p.ID, p.Revision-1)
		if e != nil {
			return p, e
		}
		if n, _ := result.RowsAffected(); n != 1 {
			var current int
			if err = tx.QueryRowContext(ctx, "SELECT revision FROM backup_plans WHERE id=?", p.ID).Scan(&current); err != nil {
				return p, planRead(err)
			}
			return p, revisionError(current)
		}
		for _, table := range []string{"backup_members", "backup_rules"} {
			if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE plan_id=?", p.ID); err != nil {
				return p, err
			}
		}
	}
	if err != nil {
		return p, err
	}
	if !remove {
		for _, m := range p.members() {
			if _, err = tx.ExecContext(ctx, "INSERT INTO backup_members VALUES(?,?,?,?)", p.ID, m.ID, m.WorkloadID, jsonText(m)); err != nil {
				return p, err
			}
		}
		for _, r := range p.Rules {
			if _, err = tx.ExecContext(ctx, "INSERT INTO backup_rules VALUES(?,?,?)", p.ID, r.ID, jsonText(r)); err != nil {
				return p, err
			}
		}
	}
	if err = RecordRequestTx(ctx, tx, "plan", p.ID); err != nil {
		return p, err
	}
	return p, tx.Commit()
}

func checkIdle(ctx context.Context, tx *sql.Tx, id string) error {
	var active int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM backup_batches WHERE plan_id=? AND status IN ('queued','running','needs_review')", id).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return planConflict("plan_busy")
	}
	return nil
}
