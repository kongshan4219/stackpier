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

var m6Schemas = [...]string{baseline, projectRuntimeSchema, lifecycleSchema, templateIdentitySchema, templateUUIDSchema}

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
	fresh, err := inspectDatabase(ctx, path)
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

func inspectDatabase(ctx context.Context, path string) (bool, error) {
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
	reference, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return false, err
	}
	defer reference.Close()
	schema := strings.Join(m6Schemas[:version], "")
	if _, err = reference.ExecContext(ctx, schema); err != nil {
		return false, err
	}
	want, err := schemaDefinitions(ctx, reference)
	if err != nil {
		return false, err
	}
	got, err := schemaDefinitions(ctx, db)
	if err != nil || !maps.Equal(want, got) {
		return false, errors.New("M6 数据库结构不完整或不匹配")
	}
	return false, nil
}

func schemaDefinitions(ctx context.Context, db *sql.DB) (map[string]string, error) {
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
