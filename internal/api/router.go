package api

import (
	"log/slog"
	"net/http"

	"github.com/kongshan4219/stackpier/internal/auth"
)

type healthPayload struct {
	Status string `json:"status"`
}

// NewRouter builds the M0 HTTP router with health, auth verification, optional
// extension routes registered via register, and global Bearer Token middleware.
func NewRouter(masterKey string, logger *slog.Logger, register func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", healthHandler)
	mux.HandleFunc("GET /api/v1/auth/verify", auth.VerifyHandler)
	if register != nil {
		register(mux)
	}
	return auth.Middleware(masterKey, logger)(mux)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	WriteData(w, http.StatusOK, healthPayload{Status: "ok"})
}
