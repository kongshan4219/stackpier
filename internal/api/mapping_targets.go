package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func registerMappingTargetRoutes(mux *http.ServeMux, o *workload.Operations) {
	if mux == nil || o == nil {
		return
	}
	const base = "/api/v1/servers/{id}/mapping-targets"

	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		if err := requireEmptyQuery(r); err != nil {
			WriteError(w, err)
			return
		}
		if err := requireEmptyBody(w, r); err != nil {
			WriteError(w, err)
			return
		}
		items, err := o.ListMappingTargets(r.Context(), r.PathValue("id"))
		if err != nil {
			writeMappingTargetError(w, r, err)
			return
		}
		WriteList(w, http.StatusOK, items, len(items))
	})

	mux.HandleFunc("DELETE "+base+"/{target_id}", func(w http.ResponseWriter, r *http.Request) {
		if err := requireEmptyQuery(r); err != nil {
			WriteError(w, err)
			return
		}
		if err := requireJSONContentType(r); err != nil {
			WriteError(w, err)
			return
		}
		confirmTargetPath, err := decodeDeleteMappingTargetBody(w, r)
		if err != nil {
			WriteError(w, err)
			return
		}
		item, err := o.DeleteMappingTargetRemote(r.Context(), r.PathValue("id"), r.PathValue("target_id"), confirmTargetPath)
		if err != nil {
			writeMappingTargetError(w, r, err)
			return
		}
		WriteData(w, http.StatusOK, item)
	})

	mux.HandleFunc("DELETE "+base+"/{target_id}/record", func(w http.ResponseWriter, r *http.Request) {
		if err := requireEmptyQuery(r); err != nil {
			WriteError(w, err)
			return
		}
		if err := requireEmptyBody(w, r); err != nil {
			WriteError(w, err)
			return
		}
		if err := o.DeleteMappingTargetRecord(r.Context(), r.PathValue("id"), r.PathValue("target_id")); err != nil {
			writeMappingTargetError(w, r, err)
			return
		}
		WriteDeleted(w)
	})
}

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

func requireJSONContentType(r *http.Request) error {
	if r == nil {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"Content-Type must be application/json",
			map[string]any{"field": "Content-Type", "reason": "invalid_content_type"},
		)
	}
	raw := strings.TrimSpace(r.Header.Get("Content-Type"))
	if raw == "" {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"Content-Type must be application/json",
			map[string]any{"field": "Content-Type", "reason": "invalid_content_type"},
		)
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"Content-Type must be application/json",
			map[string]any{"field": "Content-Type", "reason": "invalid_content_type"},
		)
	}
	return nil
}

func decodeDeleteMappingTargetBody(w http.ResponseWriter, r *http.Request) (string, error) {
	var rawFields map[string]json.RawMessage
	if err := DecodeJSON(w, r, &rawFields); err != nil {
		return "", err
	}
	for k := range rawFields {
		if k != "confirm_target_path" {
			return "", apperr.New(
				http.StatusBadRequest,
				apperr.CodeValidationError,
				"unknown field in JSON request body",
				map[string]any{"field": k, "reason": "unknown_field"},
			)
		}
	}
	rawConfirm, ok := rawFields["confirm_target_path"]
	if !ok {
		return "", apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"confirm_target_path is required",
			map[string]any{"field": "confirm_target_path", "reason": "required"},
		)
	}
	if bytes.Equal(bytes.TrimSpace(rawConfirm), []byte("null")) {
		return "", apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"confirm_target_path must not be null",
			map[string]any{"field": "confirm_target_path", "reason": "null_value"},
		)
	}
	var confirm string
	if err := json.Unmarshal(rawConfirm, &confirm); err != nil {
		return "", apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"confirm_target_path must be a string",
			map[string]any{"field": "confirm_target_path", "reason": "invalid_type"},
		)
	}
	if confirm == "" {
		return "", apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"confirm_target_path is required",
			map[string]any{"field": "confirm_target_path", "reason": "required"},
		)
	}
	return confirm, nil
}

func writeMappingTargetError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, server.ErrNotFound) {
		err = apperr.New(
			http.StatusNotFound,
			apperr.CodeNotFound,
			"server not found",
			map[string]any{"resource": "server", "id": r.PathValue("id")},
		)
	}
	WriteError(w, err)
}
