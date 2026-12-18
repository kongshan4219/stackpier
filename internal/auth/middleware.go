package auth

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

const (
	healthPath          = "/api/v1/health"
	bearerPrefix        = "Bearer "
	contentTypeJSON     = "application/json; charset=utf-8"
	unauthorizedMessage = "missing or invalid bearer token"
)

type errorEnvelope struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type verifyEnvelope struct {
	Data verifyPayload `json:"data"`
}

type verifyPayload struct {
	Valid bool `json:"valid"`
}

// Middleware enforces master-key Bearer Token authentication for all requests except
// exact GET /api/v1/health. Auth failures are logged without any token or header values.
func Middleware(masterKey string, logger *slog.Logger) func(http.Handler) http.Handler {
	keyBytes := []byte(masterKey)
	keyConfigured := strings.TrimSpace(masterKey) != ""

	return func(next http.Handler) http.Handler {
		if next == nil {
			next = http.NotFoundHandler()
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == healthPath {
				next.ServeHTTP(w, r)
				return
			}

			if !keyConfigured {
				rejectUnauthorized(w, r, logger, "master_key_not_configured")
				return
			}

			token, reason, ok := extractBearerToken(r)
			if !ok {
				rejectUnauthorized(w, r, logger, reason)
				return
			}

			if subtle.ConstantTimeCompare([]byte(token), keyBytes) != 1 {
				rejectUnauthorized(w, r, logger, "invalid_token")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// VerifyHandler responds to GET /api/v1/auth/verify after authentication succeeds.
func VerifyHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, verifyEnvelope{
		Data: verifyPayload{Valid: true},
	})
}

func extractBearerToken(r *http.Request) (string, string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) == 0 {
		return "", "missing_authorization_header", false
	}
	if len(values) > 1 {
		return "", "multiple_authorization_headers", false
	}

	raw := values[0]
	if raw == "" {
		return "", "missing_authorization_header", false
	}

	token, ok := strings.CutPrefix(raw, bearerPrefix)
	if !ok {
		return "", "invalid_authorization_scheme", false
	}
	if strings.TrimSpace(token) == "" {
		return "", "empty_token", false
	}
	return token, "", true
}

func rejectUnauthorized(w http.ResponseWriter, r *http.Request, logger *slog.Logger, reason string) {
	if logger != nil {
		logger.Warn(
			"unauthorized api request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("reason", reason),
		)
	}

	w.Header().Set("WWW-Authenticate", "Bearer")
	appErr := apperr.New(http.StatusUnauthorized, apperr.CodeUnauthorized, unauthorizedMessage, nil)
	writeJSON(w, appErr.Status, errorEnvelope{
		Error: errorPayload{
			Code:    appErr.Code,
			Message: appErr.Message,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", contentTypeJSON)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("{\"error\":{\"code\":\"INTERNAL_ERROR\",\"message\":\"internal server error\"}}\n"))
		return
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}
