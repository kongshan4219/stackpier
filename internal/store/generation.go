package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"
)

//go:embed m6.sql
var baseline string

const projectRuntimeSchema = `
ALTER TABLE workloads ADD COLUMN runtime_json TEXT NOT NULL DEFAULT '{}';
UPDATE stackpier_metadata SET schema_version=2 WHERE id=1;
`

const lifecycleSchema = `
CREATE TABLE server_deletions (
 id TEXT PRIMARY KEY NOT NULL,
 server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
 status TEXT NOT NULL,
 records_only INTEGER NOT NULL DEFAULT 0,
 scope_json TEXT NOT NULL DEFAULT '{}',
 progress_json TEXT NOT NULL
);
CREATE UNIQUE INDEX server_deletion_active ON server_deletions(server_id) WHERE status='running';
UPDATE stackpier_metadata SET schema_version=3 WHERE id=1;
`

const templateIdentitySchema = `
ALTER TABLE project_templates ADD COLUMN template_id TEXT NOT NULL DEFAULT '';
UPDATE project_templates SET template_id=lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) ||
 '-4' || substr(hex(randomblob(2)),2) || '-' || substr('89ab',1+(random() & 3),1) ||
 substr(hex(randomblob(2)),2) || '-' || hex(randomblob(6)));
CREATE UNIQUE INDEX project_template_identity ON project_templates(template_id);
ALTER TABLE workloads ADD COLUMN template_identity TEXT NOT NULL DEFAULT 'uuid'
 CHECK(template_identity IN ('legacy','migrating','uuid'));
UPDATE workloads SET template_identity='legacy' WHERE remote_touched<>0 OR deployed_version IS NOT NULL
 OR synced_version IS NOT NULL OR coalesce(json_extract(runtime_json,'$.Intent'),'')<>''
 OR json_extract(runtime_json,'$.Stage') IS NOT NULL;
UPDATE stackpier_metadata SET schema_version=4 WHERE id=1;
`

//go:embed template_uuid.sql
var templateUUIDSchema string

//go:embed backup_tasks.sql
var backupTaskSchema string

//go:embed backup_library.sql
var backupLibrarySchema string

//go:embed backup_workload.sql
var backupWorkloadSchema string

//go:embed backup_plan.sql
var backupPlanSchema string

//go:embed certificate.sql
var certificateSchema string

//go:embed certificate_sync.sql
var certificateSyncSchema string

//go:embed backup_v2.sql
var backupV2Schema string

//go:embed backup_progress.sql
var backupProgressSchema string

//go:embed backup_v3.sql
var backupV3Schema string

const rootSSHSchema = `
CREATE TABLE server_root_migrations (
 server_id TEXT PRIMARY KEY REFERENCES servers(id) ON DELETE CASCADE,
 username TEXT NOT NULL, use_sudo INTEGER NOT NULL,
 host TEXT NOT NULL, port INTEGER NOT NULL, managed_root TEXT NOT NULL,
 fingerprint TEXT NOT NULL, verified INTEGER NOT NULL DEFAULT 0 CHECK(verified IN (0,1))
);
INSERT INTO server_root_migrations(server_id,username,use_sudo,host,port,managed_root,fingerprint,verified)
 SELECT id,username,use_sudo,host,port,managed_root,host_key_fingerprint,username='root'
 FROM servers WHERE username<>'root' OR use_sudo<>0;
UPDATE servers SET use_sudo=0, capabilities_json=json_remove(capabilities_json,'$.sudo') WHERE username='root';
UPDATE servers SET status='root_required',last_error='root_required',monitor_enabled=0,capabilities_json=json_remove(capabilities_json,'$.sudo') WHERE username<>'root';
UPDATE backup_plans SET enabled=0,revision=revision+1,next_at='',plan_json=json_set(plan_json,'$.enabled',json('false'),'$.revision',revision+1)
 WHERE enabled=1 AND id IN (SELECT m.plan_id FROM backup_members m JOIN workloads w ON w.id=m.workload_id JOIN servers s ON s.id=w.server_id WHERE s.username<>'root');
UPDATE certificate_sync_targets SET auto_sync=0,revision=revision+1,reason='root_required' WHERE server_id IN (SELECT id FROM servers WHERE username<>'root');
UPDATE certificate_sync_targets SET target_identity_json=json_set(target_identity_json,'$.use_sudo',json('false')) WHERE server_id IN (SELECT id FROM servers WHERE username='root') AND json_extract(target_identity_json,'$.username')='root';
UPDATE stackpier_metadata SET schema_version=11 WHERE id=1;
`

var m6Schemas = [...]string{baseline, projectRuntimeSchema, lifecycleSchema, templateIdentitySchema, templateUUIDSchema,
	strings.Join([]string{backupTaskSchema, backupLibrarySchema, backupWorkloadSchema, backupPlanSchema}, "\n"), certificateSchema, certificateSyncSchema, backupV2Schema, backupProgressSchema, rootSSHSchema, backupV3Schema}

// A pre-v0.6 rename may have stopped while changing a legacy remote
// identity. Only the original version can finish that operation safely.
func checkTemplateMigration(ctx context.Context, tx *sql.Tx, version int) error {
	query := "SELECT '',template_name FROM project_templates"
	if version == 4 {
		query = "SELECT template_id,template_name FROM project_templates"
		var pending bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workloads WHERE template_identity='migrating')").Scan(&pending); err != nil {
			return err
		}
		if pending {
			return errors.New("存在未完成的模板身份迁移，请先用原版本完成重命名后再升级")
		}
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			return err
		}
		if u, e := uuid.Parse(id); version == 4 && (e != nil || u.String() != id) {
			return fmt.Errorf("模板 %q 的 UUID 无效", name)
		}
		if u, e := uuid.Parse(name); e == nil && u.String() == name {
			return fmt.Errorf("模板 %q 的名称与 UUID 路径冲突，请先用原版本改名", name)
		}
	}
	return rows.Err()
}

// Open is called under the process's storage locks. Inspect a disposable
// copy so SQLite can recover committed WAL frames without modifying the source.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("empty db_path")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fresh, err := inspectDatabase(ctx, path, nil)
	if err != nil {
		return nil, fmt.Errorf("db_path %s: %w，请检查路径，另设新的 db_path 或恢复兼容的备份", path, err)
	}
	if fresh {
		if err = os.MkdirAll(filepath.Dir(path), dbDirPerm); err != nil {
			return nil, err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, dbFilePerm)
		if err != nil {
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
	}
	return openSQLite(ctx, path, false, fresh)
}

// Inspect reads an isolated copy, including committed WAL frames. It never
// initializes or migrates the source. The connection is valid only in visit.
func Inspect(ctx context.Context, path string, visit func(*sql.DB, int) error) error {
	fresh, err := inspectDatabase(ctx, path, visit)
	if err == nil && fresh {
		return os.ErrNotExist
	}
	return err
}

func inspectDatabase(ctx context.Context, path string, visit func(*sql.DB, int) error) (bool, error) {
	info, err := os.Lstat(path)
	fresh := errors.Is(err, os.ErrNotExist)
	if !fresh && err != nil {
		return false, err
	}
	if !fresh && (!info.Mode().IsRegular() || info.Size() == 0) {
		return false, errors.New("数据库为空或类型异常")
	}
	var files []string
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		aux, e := os.Lstat(path + suffix)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return false, e
		}
		if fresh || !aux.Mode().IsRegular() {
			return false, fmt.Errorf("遗留或异常的 SQLite 辅助文件 %s", suffix)
		}
		// SQLite rebuilds the shared-memory index from the WAL in our copy.
		if suffix != "-shm" {
			files = append(files, suffix)
		}
	}
	if fresh {
		return true, nil
	}
	dir, err := os.MkdirTemp("", "stackpier-inspect-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	target := filepath.Join(dir, "inspect.db")
	for _, suffix := range append([]string{""}, files...) {
		if err := copyDatabaseFile(path+suffix, target+suffix); err != nil {
			return false, err
		}
	}
	db, err := sql.Open("sqlite", target)
	if err != nil {
		return false, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, "PRAGMA trusted_schema=OFF"); err != nil {
		return false, err
	}
	var gen string
	var version int
	err = db.QueryRowContext(ctx, "SELECT format_generation,schema_version FROM stackpier_metadata WHERE id=1").Scan(&gen, &version)
	if err != nil {
		return false, errors.New("无法识别数据库，旧版或损坏的文件不能用于 M6")
	}
	if gen != "M6" || (version < 1 || version > len(m6Schemas)) {
		return false, errors.New("数据库格式代际或结构版本不受支持")
	}
	var result string
	if err = db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil || result != "ok" {
		return false, errors.New("SQLite 完整性检查失败")
	}
	if err = checkSchema(ctx, db, version); err != nil || visit == nil {
		return false, err
	}
	return false, visit(db, version)
}

type schemaReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// The reference uses only embedded DDL and can be shared by new installations,
// startup checks and the final in-transaction migration check.
var latestDefinitions = sync.OnceValues(func() (map[string]string, error) {
	return referenceDefinitions(context.Background(), len(m6Schemas))
})

func referenceDefinitions(ctx context.Context, version int) (map[string]string, error) {
	reference, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer reference.Close()
	schema := strings.Join(m6Schemas[:version], "")
	if _, err = reference.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	return schemaDefinitions(ctx, reference)
}

func checkSchema(ctx context.Context, db schemaReader, version int) error {
	var want map[string]string
	var err error
	if version == len(m6Schemas) {
		want, err = latestDefinitions()
	} else {
		want, err = referenceDefinitions(ctx, version)
	}
	if err != nil {
		return err
	}
	got, err := schemaDefinitions(ctx, db)
	if err != nil || !maps.Equal(want, got) {
		return errors.New("M6 数据库结构不完整或不匹配")
	}
	return nil
}

func schemaDefinitions(ctx context.Context, db schemaReader) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT name,sql FROM sqlite_schema WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	defs := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			return nil, err
		}
		defs[name] = def
	}
	return defs, rows.Err()
}

// Rebuilding tasks with FK enforcement would cascade deletes into child
// tables. Only this private connection may run with foreign_keys disabled.
func migrateGeneration(ctx context.Context, db *sql.DB, version int) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer func() {
		_, restore := conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON")
		err = errors.Join(err, restore)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if version > 0 && version <= 4 {
		if err = checkTemplateMigration(ctx, tx, version); err != nil {
			return err
		}
	}
	if version < 5 {
		if _, err = tx.ExecContext(ctx, strings.Join(m6Schemas[version:5], "")); err != nil {
			return err
		}
	}
	counts := func() ([4]int64, error) {
		var c [4]int64
		err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM tasks), (SELECT count(*) FROM task_executions),
 (SELECT count(*) FROM task_version_refs), (SELECT count(*) FROM compose_volume_deploy_sources)`).Scan(&c[0], &c[1], &c[2], &c[3])
		return c, err
	}
	before, err := counts()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, strings.Join(m6Schemas[max(5, version):], "\n")); err != nil {
		return err
	}
	after, err := counts()
	if err != nil || before != after {
		return errors.New("升级后任务、执行输入、版本引用或卷归属记录不匹配")
	}
	if err = checkSchema(ctx, tx, len(m6Schemas)); err != nil {
		return err
	}
	var check string
	if err = tx.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		return errors.New("升级后 SQLite 完整性检查失败")
	}
	var invalid bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil || invalid {
		return errors.New("升级后外键检查失败")
	}
	if _, err = tx.ExecContext(ctx, "UPDATE stackpier_metadata SET schema_version=? WHERE id=1", len(m6Schemas)); err != nil {
		return err
	}
	return tx.Commit()
}

func copyDatabaseFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, dbFilePerm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
