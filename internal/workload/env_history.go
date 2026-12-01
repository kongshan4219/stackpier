package workload

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// InitializeHistory runs under the process storage locks, before recovery drops
// interrupted executions. The key lives outside SQLite and survives API key rotation.
func (o *Operations) InitializeHistory(ctx context.Context) error {
	if err := os.MkdirAll(o.cfg.DataDir, 0700); err != nil {
		return err
	}
	name := filepath.Join(o.cfg.DataDir, ".env-history.key")
	key, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		var used bool
		if err := o.workloads.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workload_env_history)`).Scan(&used); err != nil {
			return err
		}
		if used {
			return errors.New("environment history key missing")
		}
		key = make([]byte, 32)
		rand.Read(key)
		tmp, err := os.CreateTemp(o.cfg.DataDir, ".env-key-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if _, err := tmp.Write(key); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		if err := os.Rename(tmp.Name(), name); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	o.history, err = cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Capture available environments when upgrading a database with existing work.
	rows, err := tx.QueryContext(ctx, `
 SELECT id, config_revision, env_json FROM workloads AS w
 WHERE deployed_revision > 0 AND env_json != '{}' AND NOT EXISTS (
   SELECT 1 FROM workload_env_history WHERE workload_id=w.id AND revision=w.config_revision
 )
 UNION ALL
 SELECT workload_id, json_extract(input_json,'$.Workload.config_revision'), json_extract(input_json,'$.Workload.env')
 FROM task_executions WHERE json_type(input_json,'$.Workload.env')='object'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		var revision int
		if err := rows.Scan(&id, &revision, &raw); err != nil {
			return err
		}
		var env map[string]string
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return err
		}
		if err := o.rememberEnv(ctx, tx, id, revision, env); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func historyAAD(id string, revision int) []byte { return []byte(fmt.Sprintf("%s/%d", id, revision)) }

func (o *Operations) rememberEnv(ctx context.Context, tx *sql.Tx, id string, revision int, env map[string]string) error {
	values := make([]string, 0, len(env))
	for _, v := range env {
		if v != "" {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	sealed := o.history.Seal(nil, nil, raw, historyAAD(id, revision))
	_, err = tx.ExecContext(ctx, `INSERT INTO workload_env_history(server_id,slug,workload_id,revision,sealed_values)
 SELECT server_id,slug,id,?,? FROM workloads WHERE id=? ON CONFLICT DO NOTHING`, revision, sealed, id)
	return err
}

func (o *Operations) historicalSecrets(ctx context.Context, w Workload) ([]string, error) {
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT workload_id,revision,sealed_values FROM workload_env_history WHERE server_id=? AND slug=?`, w.ServerID, w.Slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var secrets []string
	for rows.Next() {
		var revision int
		var sealed []byte
		var id string
		if err := rows.Scan(&id, &revision, &sealed); err != nil {
			return nil, err
		}
		raw, err := o.history.Open(nil, nil, sealed, historyAAD(id, revision))
		if err != nil {
			return nil, errors.New("cannot read environment redaction history")
		}
		var values []string
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
		secrets = append(secrets, values...)
	}
	return secrets, rows.Err()
}
