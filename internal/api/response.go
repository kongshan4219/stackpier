package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

const (
	// MaxJSONBodyBytes is the maximum allowed size for standard JSON request bodies (1 MiB).
	MaxJSONBodyBytes int64 = 1 << 20

	contentTypeJSON             = "application/json; charset=utf-8"
	defaultInternalErrorMessage = "internal server error"
	fallbackInternalErrorJSON   = "{\"error\":{\"code\":\"INTERNAL_ERROR\",\"message\":\"internal server error\"}}\n"
)

type dataEnvelope struct {
	Data any `json:"data"`
}

type listEnvelope[T any] struct {
	Data []T      `json:"data"`
	Meta listMeta `json:"meta"`
}

type listMeta struct {
	Total int `json:"total"`
}

type deletedPayload struct {
	Deleted bool `json:"deleted"`
}

type errorEnvelope struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

// WriteData writes a standard single-object or action JSON response: {"data": ...}.
func WriteData(w http.ResponseWriter, status int, data any) {
	writeJSON(w, status, dataEnvelope{Data: data})
}

// WriteList writes a standard list JSON response: {"data": [...], "meta": {"total": N}}.
// A nil slice is normalized to an empty slice so JSON always encodes [] instead of null.
func WriteList[T any](w http.ResponseWriter, status int, items []T, total int) {
	if items == nil {
		items = make([]T, 0)
	}
	writeJSON(w, status, listEnvelope[T]{
		Data: items,
		Meta: listMeta{Total: total},
	})
}

// WriteDeleted writes the standard DELETE response: 200 OK with {"data": {"deleted": true}}.
func WriteDeleted(w http.ResponseWriter) {
	WriteData(w, http.StatusOK, deletedPayload{Deleted: true})
}

// WriteError maps err to the unified error envelope.
// Known *apperr.AppError errors (including wrapped ones) use their status, code, message, and
// optional details. Any other error is masked as 500 INTERNAL_ERROR without leaking details.
func WriteError(w http.ResponseWriter, err error) {
	var appErr *apperr.AppError
	if errors.As(err, &appErr) && appErr != nil {
		status := appErr.Status
		if status < 100 || status > 599 {
			status = http.StatusInternalServerError
		}
		code := appErr.Code
		if code == "" {
			code = apperr.CodeInternalError
		}
		message := appErr.Message
		if message == "" {
			message = http.StatusText(status)
			if message == "" {
				message = defaultInternalErrorMessage
			}
		}
		writeJSON(w, status, errorEnvelope{
			Error: errorPayload{
				Code:    code,
				Message: message,
				Details: appErr.Details,
			},
		})
		return
	}

	writeJSON(w, http.StatusInternalServerError, errorEnvelope{
		Error: errorPayload{
			Code:    apperr.CodeInternalError,
			Message: defaultInternalErrorMessage,
		},
	})
}

// DecodeJSON strictly decodes a single JSON value from r.Body into dst.
// It enforces the 1 MiB body limit via http.MaxBytesReader, disallows unknown fields,
// and rejects empty bodies, malformed JSON, and trailing tokens.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if dst == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, defaultInternalErrorMessage, nil)
	}
	if r == nil || r.Body == nil {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"request body must not be empty",
			map[string]any{"reason": "empty_body"},
		)
	}

	limitedBody := http.MaxBytesReader(w, r.Body, MaxJSONBodyBytes)
	dec := json.NewDecoder(limitedBody)

	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return mapDecodeError(err)
	}

	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return payloadTooLargeError(maxBytesErr.Limit)
		}
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"request body must contain a single JSON value",
			map[string]any{"reason": "trailing_data"},
		)
	}

	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"request body must not be null",
			map[string]any{"reason": "null_body"},
		)
	}

	objDec := json.NewDecoder(bytes.NewReader(raw))
	objDec.DisallowUnknownFields()
	if err := objDec.Decode(dst); err != nil {
		return mapDecodeError(err)
	}

	return nil
}

func mapDecodeError(err error) error {
	var appErr *apperr.AppError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return payloadTooLargeError(maxBytesErr.Limit)
	}

	var invalidUnmarshalErr *json.InvalidUnmarshalError
	if errors.As(err, &invalidUnmarshalErr) {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, defaultInternalErrorMessage, nil)
	}

	if errors.Is(err, io.EOF) {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"request body must not be empty",
			map[string]any{"reason": "empty_body"},
		)
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) || errors.Is(err, io.ErrUnexpectedEOF) {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"malformed JSON request body",
			map[string]any{"reason": "invalid_json"},
		)
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		details := map[string]any{"reason": "invalid_type"}
		if typeErr.Field != "" {
			details["field"] = typeErr.Field
		}
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"invalid field type in JSON request body",
			details,
		)
	}

	const unknownFieldPrefix = "json: unknown field "
	if strings.HasPrefix(err.Error(), unknownFieldPrefix) {
		fieldName := strings.Trim(strings.TrimPrefix(err.Error(), unknownFieldPrefix), "\"")
		details := map[string]any{"reason": "unknown_field"}
		if fieldName != "" {
			details["field"] = fieldName
		}
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"unknown field in JSON request body",
			details,
		)
	}

	return apperr.New(
		http.StatusBadRequest,
		apperr.CodeValidationError,
		"invalid JSON request body",
		map[string]any{"reason": "invalid_json"},
	)
}

func payloadTooLargeError(limit int64) *apperr.AppError {
	return apperr.New(
		http.StatusRequestEntityTooLarge,
		apperr.CodePayloadTooLarge,
		"request body exceeds maximum allowed size",
		map[string]any{"max_bytes": limit},
	)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", contentTypeJSON)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(fallbackInternalErrorJSON))
		return
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}
