package api

import (
	"errors"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"io"
	"net/http"
)

func requireEmptyQuery(r *http.Request) error {
	if r != nil && r.URL != nil && r.URL.RawQuery != "" {
		return invalidParameter("query")
	}
	return nil
}

func requireEmptyBody(w http.ResponseWriter, r *http.Request) error {
	if r == nil || r.Body == nil {
		return nil
	}
	limited := http.MaxBytesReader(w, r.Body, 1)
	var buf [1]byte
	n, err := limited.Read(buf[:])
	if n > 0 {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"request body must be empty",
			map[string]any{"field": "body", "reason": "unexpected_body"},
		)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return apperr.New(
				http.StatusBadRequest,
				apperr.CodeValidationError,
				"request body must be empty",
				map[string]any{"field": "body", "reason": "unexpected_body"},
			)
		}
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"failed to read request body",
			map[string]any{"field": "body", "reason": "invalid_body"},
		)
	}
	return nil
}
