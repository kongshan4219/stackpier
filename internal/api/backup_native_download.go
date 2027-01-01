package api

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
)

const nativeDownloadPath = "/api/v1/backup-native-download"
const nativeDownloadTTL = time.Minute
const nativeDownloadLimit = 256

type nativeDownloadGrant struct {
	path    string
	body    []byte
	expires time.Time
}

type nativeDownloadTickets struct {
	mu     sync.Mutex
	grants map[string]nativeDownloadGrant
}

func (t *nativeDownloadTickets) add(path string, body []byte) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for k, v := range t.grants {
		if !now.Before(v.expires) {
			delete(t.grants, k)
		}
	}
	if len(t.grants) >= nativeDownloadLimit {
		return "", apperr.New(http.StatusTooManyRequests, apperr.CodeConflict, "Too many pending downloads; retry shortly.", nil)
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	ticket := hex.EncodeToString(secret[:])
	t.grants[ticket] = nativeDownloadGrant{path: path, body: body, expires: now.Add(nativeDownloadTTL)}
	return ticket, nil
}

func (t *nativeDownloadTickets) consume(ticket string) (nativeDownloadGrant, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	grant, ok := t.grants[ticket]
	delete(t.grants, ticket)
	return grant, ok && time.Now().Before(grant.expires)
}

// The protected exchange accepts only the two existing download request shapes.
// The stream still performs the original confirmation and integrity checks.
func (t *nativeDownloadTickets) issue(w http.ResponseWriter, r *http.Request, mux *http.ServeMux, group bool) {
	var body []byte
	var token string
	path := "/api/v1/workload-backups/" + url.PathEscape(r.PathValue("id")) + "/download"
	if group {
		path = "/api/v1/backup-objects/" + url.PathEscape(r.PathValue("id")) + "/download"
		var in backup.ObjectDownloadInput
		if !libraryBody(w, r, &in) {
			return
		}
		token = in.Token
		body, _ = json.Marshal(in)
	} else {
		var in backup.DownloadInput
		if !libraryBody(w, r, &in) {
			return
		}
		token = in.Token
		body, _ = json.Marshal(in)
	}
	if token == "" {
		WriteError(w, invalidParameter("confirm_token"))
		return
	}
	destination, err := http.NewRequest(http.MethodPost, path, nil)
	if err != nil {
		WriteError(w, invalidParameter("id"))
		return
	}
	if _, pattern := mux.Handler(destination); pattern == "" {
		WriteError(w, apperr.New(http.StatusNotFound, apperr.CodeNotFound, endpointNotFoundMessage, nil))
		return
	}
	ticket, err := t.add(path, body)
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	WriteData(w, http.StatusOK, map[string]any{"ticket": ticket, "expires_in": int(nativeDownloadTTL.Seconds())})
}

// Native HTML form transport carries only a one-shot secret, never the master
// key, in its POST body. The original request is dispatched with a fresh
// server-generated idempotency key and normal update/backup guard processing.
func (t *nativeDownloadTickets) redeem(w http.ResponseWriter, r *http.Request, next http.Handler) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Only this native download response may be embedded by the same console,
	// so pre-stream JSON errors can be surfaced securely in the hidden frame.
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'self'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	reject := func() {
		WriteError(w, apperr.New(http.StatusUnauthorized, apperr.CodeUnauthorized, "Download ticket expired or invalid; preview again.", nil))
	}
	if r.URL.RawQuery != "" || (r.Header.Get("Sec-Fetch-Site") != "" && r.Header.Get("Sec-Fetch-Site") != "same-origin") {
		reject()
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" {
		reject()
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		reject()
		return
	}
	form, err := url.ParseQuery(string(raw))
	if err != nil || len(form) != 1 || len(form["ticket"]) != 1 || len(form.Get("ticket")) != 64 {
		reject()
		return
	}
	grant, ok := t.consume(form.Get("ticket"))
	if !ok {
		reject()
		return
	}
	request := r.Clone(r.Context())
	destination, err := url.Parse(grant.path)
	if err != nil {
		reject()
		return
	}
	request.URL = destination
	request.RequestURI = grant.path
	request.Body = io.NopCloser(bytes.NewReader(grant.body))
	request.ContentLength = int64(len(grant.body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", uuid.NewString())
	request.Header.Del("Authorization")
	request.Header.Del("Cookie")
	next.ServeHTTP(w, request)
}

// Keep the only unauthenticated exception exact, and don't expose it via
// GET, HEAD, query-bearing, or alternate paths.
func (t *nativeDownloadTickets) wrap(authenticated, guarded http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == nativeDownloadPath && !strings.Contains(r.URL.EscapedPath(), "%") {
			t.redeem(w, r, guarded)
			return
		}
		authenticated.ServeHTTP(w, r)
	})
}
