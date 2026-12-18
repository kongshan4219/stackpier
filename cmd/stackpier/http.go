package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const bodyReadTimeout = 2 * time.Minute

func secureHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = &progressBody{ReadCloser: r.Body, controller: http.NewResponseController(w)}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Renew the server read deadline only after substantial progress. Small JSON
// bodies retain the original limit, while large uploads can keep streaming.
type progressBody struct {
	io.ReadCloser
	controller *http.ResponseController
	received   int
}

func (b *progressBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.received += n
	if b.received >= 1<<20 && err == nil {
		b.received = 0
		if e := b.controller.SetReadDeadline(time.Now().Add(bodyReadTimeout)); e != nil && !errors.Is(e, http.ErrNotSupported) {
			return n, e
		}
	}
	return n, err
}
