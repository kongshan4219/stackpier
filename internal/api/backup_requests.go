package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
)

func readBackupRequest(w http.ResponseWriter, r *http.Request, db *sql.DB, key string) {
	var action, stamp, data string
	var status int
	err := db.QueryRowContext(r.Context(), "SELECT action,created_at,status,result_json FROM backup_requests WHERE request_key=?", key).Scan(&action, &stamp, &status, &data)
	if errors.Is(err, sql.ErrNoRows) {
		err = apperr.New(404, apperr.CodeNotFound, "未查到备份请求", nil)
	}
	if err != nil {
		WriteError(w, err)
		return
	}
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal([]byte(data), &envelope)
	result := map[string]any{"action": action, "created_at": stamp, "status": status, "request_key": key}
	for _, k := range []string{"batch_id", "task_id", "operation_id", "import_id", "backup_id", "attempt_id", "template_id", "id", "result_id"} {
		if id, ok := envelope.Data[k].(string); ok && id != "" {
			result[k] = id
			result["kind"] = strings.TrimSuffix(k, "_id")
			result["result_id"] = id
			break
		}
	}
	if kind, ok := envelope.Data["kind"].(string); ok {
		result["kind"] = kind
	}
	WriteData(w, 200, result)
}

func requiresKey(r *http.Request) bool {
	if r.Method != "PUT" && r.Method != "POST" && r.Method != "DELETE" && r.Method != "PATCH" {
		return false
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/")
	if strings.HasSuffix(path, "/preview") || strings.HasSuffix(path, "-preview") || strings.HasSuffix(path, "/download-ticket") {
		return false
	}
	if strings.HasPrefix(path, "backup-imports/") && strings.Contains(path, "/files/") {
		return false
	}
	return strings.HasPrefix(path, "backup-") || strings.HasPrefix(path, "workload-backups/") ||
		strings.HasPrefix(path, "workloads/") && (strings.Contains(path, "/restore/") || strings.HasSuffix(path, "/backups") || strings.HasSuffix(path, "/backup-config")) ||
		strings.HasPrefix(path, "project-templates/") && strings.HasSuffix(path, "/backup-config")
}

type acceptedResponse struct {
	stream bool
	out    http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *acceptedResponse) Header() http.Header { return w.out.Header() }
func (w *acceptedResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		if w.stream && status < 400 {
			w.out.WriteHeader(status)
		}
	}
}

func (w *acceptedResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	if w.stream && w.status < 400 {
		return w.out.Write(p)
	}
	return w.body.Write(p)
}

func (w *acceptedResponse) Unwrap() http.ResponseWriter { return w.out }

func (w *acceptedResponse) Flush() {
	if w.stream && w.status < 400 {
		if f, ok := w.out.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func backupGuard(db *sql.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requiresKey(r) {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Header.Get("Idempotency-Key")
		if uid, err := uuid.Parse(key); err != nil || uid == uuid.Nil || uid.String() != key {
			WriteError(w, invalidParameter("Idempotency-Key"))
			return
		}
		limit := MaxJSONBodyBytes
		if strings.HasPrefix(r.URL.Path, "/api/v1/backup-imports") {
			limit = maxImportBodyBytes
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			WriteError(w, mapDecodeError(err))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		canonical := raw
		if json.Valid(raw) {
			var value any
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if decoder.Decode(&value) == nil {
				canonical, _ = json.Marshal(value)
			}
		}
		sum := sha256.Sum256(canonical)
		digest := hex.EncodeToString(sum[:])
		action := r.Method + " " + r.URL.Path
		ctx := backup.WithRequestKey(r.Context(), key)
		res, err := db.ExecContext(ctx, `INSERT INTO backup_requests(request_key,action,digest,created_at) VALUES(?,?,?,?) ON CONFLICT(request_key) DO NOTHING`, key, action, digest, time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			WriteError(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var prior, hash, result string
			var status int
			if err = db.QueryRowContext(ctx, "SELECT action,digest,status,result_json FROM backup_requests WHERE request_key=?", key).Scan(&prior, &hash, &status, &result); err != nil {
				WriteError(w, err)
				return
			}
			if prior != action || hash != digest {
				WriteError(w, apperr.New(409, apperr.CodeConflict, "请求键已用于其他内容", map[string]string{"reason": "request_mismatch"}))
				return
			}
			if status == 0 {
				WriteError(w, apperr.New(409, apperr.CodeConflict, "请查询原请求的受理结果", map[string]string{"reason": "result_unknown"}))
				return
			}
			w.Header().Set("Content-Type", contentTypeJSON)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, result)
			return
		}
		// The key is reserved before dispatch. On a crash the task or operation
		// transaction has the final say. Never redispatch an unknown admission.
		r = r.WithContext(ctx)
		rec := &acceptedResponse{out: w, stream: strings.HasSuffix(r.URL.Path, "/download")}
		next.ServeHTTP(rec, r)
		if rec.stream && rec.status < 400 {
			_, _ = db.ExecContext(context.WithoutCancel(ctx), "UPDATE backup_requests SET status=202,result_json=? WHERE request_key=? AND status=0", `{"data":{"kind":"download","result_id":"stream_closed"}}`, key)
			return
		}
		if rec.status == 0 {
			rec.status = 200
		}
		if _, err = db.ExecContext(context.WithoutCancel(ctx), `UPDATE backup_requests SET status=?,result_json=? WHERE request_key=? AND (status=0 OR ?<400)`, rec.status, rec.body.String(), key, rec.status); err != nil {
			WriteError(w, err)
			return
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body.Bytes())
	})
}
