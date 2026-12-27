// Package filegate coordinates live file writes with durable task admission.
package filegate

import (
	"context"
	"database/sql"
	"sync"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

type scope struct {
	db               *sql.DB
	server, workload string
}

var mu sync.Mutex
var active = map[scope]bool{}

// Check runs inside the task admission transaction. A blank workload covers the server.
func Check(db *sql.DB, server, workload string) error {
	mu.Lock()
	defer mu.Unlock()
	for k := range active {
		if k.db == db && k.server == server && (k.workload == "" || workload == "" || k.workload == workload) {
			return apperr.New(409, apperr.CodeWorkloadBusy, "文件操作进行中，请稍后重试", nil)
		}
	}
	return nil
}

// Acquire holds the store's single connection only for admission, never for SSH I/O.
func Acquire(ctx context.Context, db *sql.DB, server, workload string) (func(), error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = Check(db, server, workload); err != nil {
		return nil, err
	}
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT coalesce(
 (SELECT id FROM tasks WHERE server_id=?1 AND status IN ('pending','running') AND (?2='' OR workload_id=?2 OR workload_id IS NULL) LIMIT 1),
 (SELECT operation_id FROM backup_claims WHERE server_id=?1 AND (?2='' OR workload_id=?2) LIMIT 1),
 (SELECT id FROM server_deletions WHERE server_id=?1 AND status='running'),'')`, server, workload).Scan(&owner)
	if err != nil {
		return nil, err
	}
	if owner != "" {
		return nil, apperr.New(409, apperr.CodeWorkloadBusy, "任务正在占用，请完成后重试", map[string]any{"active_task_id": owner})
	}
	k := scope{db, server, workload}
	mu.Lock()
	active[k] = true
	mu.Unlock()
	return func() { mu.Lock(); delete(active, k); mu.Unlock() }, nil
}
