package api

import (
	"database/sql"
	"log/slog"
	"net/http"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/auth"
	"github.com/kongshan4219/stackpier/internal/systemd"
)

const endpointNotFoundMessage = "endpoint not found"

type healthPayload struct {
	Status string `json:"status"`
}

// NewRouter builds the M0 HTTP router with health, auth verification, optional
// extension routes registered via register, and global Bearer Token middleware.
func NewRouter(masterKey string, logger *slog.Logger, register func(mux *http.ServeMux), updates ...*SystemUpdates) http.Handler {
	return NewManagementRouter(nil, masterKey, logger, register, updates...)
}

// NewManagementRouter adds durable request lookup and admission for M7.
func NewManagementRouter(db *sql.DB, masterKey string, logger *slog.Logger, register func(mux *http.ServeMux), updates ...*SystemUpdates) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", healthHandler)
	mux.HandleFunc("GET /api/v1/auth/verify", auth.VerifyHandler)
	if register != nil {
		register(mux)
	}
	tickets := &nativeDownloadTickets{grants: make(map[string]nativeDownloadGrant)}
	mux.HandleFunc("POST /api/v1/workload-backups/{id}/download-ticket", func(w http.ResponseWriter, r *http.Request) { tickets.issue(w, r, mux, false) })
	mux.HandleFunc("POST /api/v1/backup-objects/{id}/download-ticket", func(w http.ResponseWriter, r *http.Request) { tickets.issue(w, r, mux, true) })
	handler := wrapMuxWithJSONNotFound(mux)
	if db != nil {
		mux.HandleFunc("GET /api/v1/backup-requests/{key}", func(w http.ResponseWriter, r *http.Request) { readBackupRequest(w, r, db, r.PathValue("key")) })
		handler = backupGuard(db, handler)
	}
	if len(updates) > 0 {
		updates[0].register(mux)
		handler = updates[0].guard(handler)
	}
	return tickets.wrap(auth.Middleware(masterKey, logger)(handler), handler)
}

// RegisterSystemdRoutes mounts only the current project-template runtime.
func RegisterSystemdRoutes(mux *http.ServeMux, r *systemd.Runtime) {
	RegisterProjectRoutes(mux, r.Projects)
	registerProjectWorkloads(mux, r)
	RegisterTaskRoutes(mux, r.Tasks)
	h := &workloadHandlers{svc: r.Workloads}
	mux.HandleFunc("GET /api/v1/workloads", h.list)
	mux.HandleFunc("GET /api/v1/workloads/{id}", h.get)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	WriteData(w, http.StatusOK, healthPayload{Status: "ok"})
}

func wrapMuxWithJSONNotFound(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}

		interceptor := newNotFoundInterceptor(w)
		mux.ServeHTTP(interceptor, r)
		if interceptor.intercepted {
			WriteError(w, apperr.New(http.StatusNotFound, apperr.CodeNotFound, endpointNotFoundMessage, nil))
		}
	})
}

// notFoundInterceptor buffers headers for ServeMux fallback responses (when
// pattern == "") so default text/plain 404 responses are discarded before
// touching the underlying ResponseWriter, while 405 (with Allow header) and
// 3xx canonicalization redirects pass through untouched.
type notFoundInterceptor struct {
	w           http.ResponseWriter
	header      http.Header
	wroteHeader bool
	intercepted bool
}

func newNotFoundInterceptor(w http.ResponseWriter) *notFoundInterceptor {
	return &notFoundInterceptor{
		w:      w,
		header: make(http.Header),
	}
}

func (i *notFoundInterceptor) Header() http.Header {
	if i.wroteHeader && !i.intercepted {
		return i.w.Header()
	}
	return i.header
}

func (i *notFoundInterceptor) WriteHeader(statusCode int) {
	if i.wroteHeader {
		return
	}
	i.wroteHeader = true
	if statusCode == http.StatusNotFound {
		i.intercepted = true
		return
	}
	dst := i.w.Header()
	for k, vals := range i.header {
		dst[k] = append([]string(nil), vals...)
	}
	i.w.WriteHeader(statusCode)
}

func (i *notFoundInterceptor) Write(p []byte) (int, error) {
	if !i.wroteHeader {
		i.WriteHeader(http.StatusOK)
	}
	if i.intercepted {
		return len(p), nil
	}
	return i.w.Write(p)
}
