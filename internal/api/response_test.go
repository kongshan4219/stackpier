package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

const wantContentTypeJSON = "application/json; charset=utf-8"

func assertJSONContentType(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != wantContentTypeJSON {
		t.Fatalf("Content-Type = %q, want %q", got, wantContentTypeJSON)
	}
}

func TestAppError_StandardCodesAndErrorString(t *testing.T) {
	t.Parallel()

	wantCodes := map[string]string{
		"CodeValidationError":        "VALIDATION_ERROR",
		"CodeUnauthorized":           "UNAUTHORIZED",
		"CodeNotFound":               "NOT_FOUND",
		"CodeConflict":               "CONFLICT",
		"CodeServerHasWorkloads":     "SERVER_HAS_WORKLOADS",
		"CodeArtifactInUse":          "ARTIFACT_IN_USE",
		"CodeWorkloadBusy":           "WORKLOAD_BUSY",
		"CodeWorkloadRemoteActive":   "WORKLOAD_REMOTE_ACTIVE",
		"CodeSSHHostKeyMismatch":     "SSH_HOSTKEY_MISMATCH",
		"CodePayloadTooLarge":        "PAYLOAD_TOO_LARGE",
		"CodeRemotePermissionDenied": "REMOTE_PERMISSION_DENIED",
		"CodeDockerUnavailable":      "DOCKER_UNAVAILABLE",
		"CodeSSHAuthFailed":          "SSH_AUTH_FAILED",
		"CodeSSHConnectFailed":       "SSH_CONNECT_FAILED",
		"CodeSSHTimeout":             "SSH_TIMEOUT",
		"CodeTaskInterrupted":        "TASK_INTERRUPTED",
		"CodeInternalError":          "INTERNAL_ERROR",
	}

	gotCodes := map[string]string{
		"CodeValidationError":        apperr.CodeValidationError,
		"CodeUnauthorized":           apperr.CodeUnauthorized,
		"CodeNotFound":               apperr.CodeNotFound,
		"CodeConflict":               apperr.CodeConflict,
		"CodeServerHasWorkloads":     apperr.CodeServerHasWorkloads,
		"CodeArtifactInUse":          apperr.CodeArtifactInUse,
		"CodeWorkloadBusy":           apperr.CodeWorkloadBusy,
		"CodeWorkloadRemoteActive":   apperr.CodeWorkloadRemoteActive,
		"CodeSSHHostKeyMismatch":     apperr.CodeSSHHostKeyMismatch,
		"CodePayloadTooLarge":        apperr.CodePayloadTooLarge,
		"CodeRemotePermissionDenied": apperr.CodeRemotePermissionDenied,
		"CodeDockerUnavailable":      apperr.CodeDockerUnavailable,
		"CodeSSHAuthFailed":          apperr.CodeSSHAuthFailed,
		"CodeSSHConnectFailed":       apperr.CodeSSHConnectFailed,
		"CodeSSHTimeout":             apperr.CodeSSHTimeout,
		"CodeTaskInterrupted":        apperr.CodeTaskInterrupted,
		"CodeInternalError":          apperr.CodeInternalError,
	}

	if len(gotCodes) != 17 {
		t.Fatalf("standard error code count = %d, want 17", len(gotCodes))
	}
	for name, want := range wantCodes {
		if got := gotCodes[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	err := apperr.New(http.StatusConflict, apperr.CodeConflict, "slug already exists", map[string]any{"field": "slug"})
	if err.Status != http.StatusConflict || err.Code != apperr.CodeConflict || err.Message != "slug already exists" {
		t.Fatalf("unexpected AppError fields: %+v", err)
	}
	if !strings.Contains(err.Error(), apperr.CodeConflict) || !strings.Contains(err.Error(), "slug already exists") {
		t.Fatalf("AppError.Error() = %q, want code and message", err.Error())
	}

	var nilErr *apperr.AppError
	if got := nilErr.Error(); got != "" {
		t.Fatalf("nil AppError.Error() = %q, want empty string", got)
	}
}

func TestWriteData(t *testing.T) {
	t.Parallel()

	t.Run("object payload", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		api.WriteData(rec, http.StatusCreated, map[string]any{
			"id":   "srv-1",
			"name": "prod-1",
		})

		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
		}
		assertJSONContentType(t, rec)

		var body struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v (body=%s)", err, rec.Body.String())
		}
		if body.Data["id"] != "srv-1" || body.Data["name"] != "prod-1" {
			t.Fatalf("unexpected data payload: %+v", body.Data)
		}
	})

	t.Run("nil payload encodes as JSON null", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		api.WriteData(rec, http.StatusOK, nil)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		assertJSONContentType(t, rec)

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if string(raw["data"]) != "null" {
			t.Fatalf("data raw JSON = %s, want null", string(raw["data"]))
		}
	})
}

func TestWriteList(t *testing.T) {
	t.Parallel()

	type item struct {
		ID string `json:"id"`
	}

	t.Run("non-empty slice", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		items := []item{{ID: "1"}, {ID: "2"}}
		api.WriteList(rec, http.StatusOK, items, 5)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		assertJSONContentType(t, rec)

		var body struct {
			Data []item `json:"data"`
			Meta struct {
				Total int `json:"total"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v (body=%s)", err, rec.Body.String())
		}
		if len(body.Data) != 2 || body.Data[0].ID != "1" || body.Data[1].ID != "2" {
			t.Fatalf("unexpected data: %+v", body.Data)
		}
		if body.Meta.Total != 5 {
			t.Fatalf("meta.total = %d, want 5", body.Meta.Total)
		}
	})

	t.Run("empty slice encodes as empty array", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		api.WriteList(rec, http.StatusOK, []item{}, 0)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		assertJSONContentType(t, rec)

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if string(raw["data"]) != "[]" {
			t.Fatalf("data = %s, want []", string(raw["data"]))
		}
		if string(raw["meta"]) != `{"total":0}` {
			t.Fatalf("meta = %s, want {\"total\":0}", string(raw["meta"]))
		}
	})

	t.Run("nil slice encodes as empty array rather than null", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		var nilItems []item
		api.WriteList(rec, http.StatusOK, nilItems, 0)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		assertJSONContentType(t, rec)

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if string(raw["data"]) != "[]" {
			t.Fatalf("data = %s, want [] (must not be null)", string(raw["data"]))
		}
		if string(raw["meta"]) != `{"total":0}` {
			t.Fatalf("meta = %s, want {\"total\":0}", string(raw["meta"]))
		}
	})
}

func TestWriteDeleted(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	api.WriteDeleted(rec)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	assertJSONContentType(t, rec)

	var body struct {
		Data struct {
			Deleted bool `json:"deleted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v (body=%s)", err, rec.Body.String())
	}
	if !body.Data.Deleted {
		t.Fatalf("data.deleted = false, want true")
	}
}

func TestWriteError(t *testing.T) {
	t.Parallel()

	t.Run("AppError with details", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		err := apperr.New(
			http.StatusConflict,
			apperr.CodeServerHasWorkloads,
			"server still has managed workloads",
			map[string]any{
				"server_id":      "srv-42",
				"workload_count": 3,
			},
		)
		api.WriteError(rec, err)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
		}
		assertJSONContentType(t, rec)

		var body struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if body.Error.Code != apperr.CodeServerHasWorkloads {
			t.Fatalf("error.code = %q, want %q", body.Error.Code, apperr.CodeServerHasWorkloads)
		}
		if body.Error.Message != "server still has managed workloads" {
			t.Fatalf("error.message = %q", body.Error.Message)
		}
		if body.Error.Details["server_id"] != "srv-42" || body.Error.Details["workload_count"] != float64(3) {
			t.Fatalf("unexpected error.details: %+v", body.Error.Details)
		}
	})

	t.Run("AppError without details omits details key", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		api.WriteError(rec, apperr.New(http.StatusUnauthorized, apperr.CodeUnauthorized, "unauthorized", nil))

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
		}
		assertJSONContentType(t, rec)

		var raw struct {
			Error map[string]json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if _, exists := raw.Error["details"]; exists {
			t.Fatalf("details key must be omitted when nil, got %s", rec.Body.String())
		}
	})

	t.Run("wrapped AppError is recognized via errors.As", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		base := apperr.New(
			http.StatusNotFound,
			apperr.CodeNotFound,
			"server not found",
			map[string]any{"resource": "server", "id": "srv-9"},
		)
		wrapped := fmt.Errorf("load server record: %w", base)
		api.WriteError(rec, wrapped)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
		}
		assertJSONContentType(t, rec)

		var body struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if body.Error.Code != apperr.CodeNotFound {
			t.Fatalf("error.code = %q, want %q", body.Error.Code, apperr.CodeNotFound)
		}
		if body.Error.Message != "server not found" {
			t.Fatalf("error.message = %q, want %q", body.Error.Message, "server not found")
		}
		if body.Error.Details["id"] != "srv-9" {
			t.Fatalf("error.details = %+v, want id=srv-9", body.Error.Details)
		}
	})

	t.Run("unknown error maps to 500 INTERNAL_ERROR without leaking original text", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		secretText := "sqlite constraint failure: secret-credential-xyz-987"
		api.WriteError(rec, errors.New(secretText))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		assertJSONContentType(t, rec)

		rawBody := rec.Body.String()
		if strings.Contains(rawBody, secretText) || strings.Contains(rawBody, "secret-credential-xyz-987") || strings.Contains(rawBody, "sqlite") {
			t.Fatalf("response leaked underlying error text: %s", rawBody)
		}

		var raw struct {
			Error map[string]json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if string(raw.Error["code"]) != `"`+apperr.CodeInternalError+`"` {
			t.Fatalf("error.code = %s, want %q", string(raw.Error["code"]), apperr.CodeInternalError)
		}
		if _, exists := raw.Error["details"]; exists {
			t.Fatalf("unknown error must not expose details: %s", rawBody)
		}
	})

	t.Run("nil and typed-nil AppError fall back safely to 500 INTERNAL_ERROR", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "nil error", err: nil},
			{name: "typed nil AppError", err: (*apperr.AppError)(nil)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rec := httptest.NewRecorder()
				api.WriteError(rec, tc.err)

				if rec.Code != http.StatusInternalServerError {
					t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
				}
				assertJSONContentType(t, rec)

				var body struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				if body.Error.Code != apperr.CodeInternalError {
					t.Fatalf("error.code = %q, want %q", body.Error.Code, apperr.CodeInternalError)
				}
			})
		}
	})
}

func TestDecodeJSON(t *testing.T) {
	t.Parallel()

	type samplePayload struct {
		Name string `json:"name"`
		Port int    `json:"port"`
	}

	t.Run("valid JSON with trailing whitespace succeeds", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader("{\"name\":\"node-a\",\"port\":22}  \n\t"))

		var dst samplePayload
		if err := api.DecodeJSON(rec, req, &dst); err != nil {
			t.Fatalf("DecodeJSON unexpected error: %v", err)
		}
		if dst.Name != "node-a" || dst.Port != 22 {
			t.Fatalf("decoded = %+v, want {Name:node-a Port:22}", dst)
		}
	})

	t.Run("exact 1 MiB body succeeds", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 1 << 20
		prefix := `{"name":"`
		suffix := `"}`
		valueLen := maxBytes - len(prefix) - len(suffix)
		payload := prefix + strings.Repeat("a", valueLen) + suffix
		if len(payload) != maxBytes {
			t.Fatalf("payload len = %d, want %d", len(payload), maxBytes)
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(payload))

		var dst samplePayload
		if err := api.DecodeJSON(rec, req, &dst); err != nil {
			t.Fatalf("DecodeJSON exact 1 MiB error = %v, want nil", err)
		}
		if len(dst.Name) != valueLen {
			t.Fatalf("decoded name len = %d, want %d", len(dst.Name), valueLen)
		}
	})

	t.Run("body exceeding 1 MiB returns 413 PAYLOAD_TOO_LARGE", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 1 << 20
		prefix := `{"name":"`
		suffix := `"}`
		valueLen := maxBytes - len(prefix) - len(suffix) + 1
		payload := prefix + strings.Repeat("a", valueLen) + suffix
		if len(payload) != maxBytes+1 {
			t.Fatalf("payload len = %d, want %d", len(payload), maxBytes+1)
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(payload))

		var dst samplePayload
		err := api.DecodeJSON(rec, req, &dst)
		if err == nil {
			t.Fatal("DecodeJSON expected error for >1 MiB body, got nil")
		}

		var appErr *apperr.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("error type = %T, want *apperr.AppError", err)
		}
		if appErr.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want %d", appErr.Status, http.StatusRequestEntityTooLarge)
		}
		if appErr.Code != apperr.CodePayloadTooLarge {
			t.Fatalf("code = %q, want %q", appErr.Code, apperr.CodePayloadTooLarge)
		}

		// Verify wire JSON format via WriteError as well.
		api.WriteError(rec, err)
		var wire struct {
			Error struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if uerr := json.Unmarshal(rec.Body.Bytes(), &wire); uerr != nil {
			t.Fatalf("unmarshal WriteError body: %v", uerr)
		}
		if wire.Error.Code != apperr.CodePayloadTooLarge {
			t.Fatalf("wire code = %q, want %q", wire.Error.Code, apperr.CodePayloadTooLarge)
		}
		if wire.Error.Details["max_bytes"] != float64(maxBytes) {
			t.Fatalf("wire details.max_bytes = %v, want %d", wire.Error.Details["max_bytes"], maxBytes)
		}
	})

	t.Run("valid JSON followed by >1 MiB trailing spaces returns 413 PAYLOAD_TOO_LARGE", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 1 << 20
		var buf bytes.Buffer
		buf.WriteString(`{"name":"ok","port":22}`)
		buf.Write(bytes.Repeat([]byte(" "), maxBytes))

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/test", &buf)

		var dst samplePayload
		err := api.DecodeJSON(rec, req, &dst)
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("error = %v (%T), want *apperr.AppError", err, err)
		}
		if appErr.Status != http.StatusRequestEntityTooLarge || appErr.Code != apperr.CodePayloadTooLarge {
			t.Fatalf("got status=%d code=%q, want 413 PAYLOAD_TOO_LARGE", appErr.Status, appErr.Code)
		}
	})

	validationCases := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "whitespace only body", body: "   \r\n\t "},
		{name: "top-level null body", body: "null"},
		{name: "top-level null body with whitespace", body: "  null \n"},
		{name: "malformed json truncated", body: `{"name":"node-a"`},
		{name: "malformed json syntax", body: `{invalid}`},
		{name: "wrong field type", body: `{"name":"node-a","port":"not-an-int"}`},
		{name: "unknown field", body: `{"name":"node-a","port":22,"unknown_field":true}`},
		{name: "trailing second JSON object", body: `{"name":"node-a","port":22}{"name":"node-b"}`},
		{name: "trailing JSON scalar", body: `{"name":"node-a","port":22} 123`},
		{name: "trailing non-JSON garbage", body: `{"name":"node-a","port":22} trailing`},
	}

	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(tc.body))

			var dst samplePayload
			err := api.DecodeJSON(rec, req, &dst)
			if err == nil {
				t.Fatalf("DecodeJSON(%q) returned nil, want VALIDATION_ERROR", tc.body)
			}

			var appErr *apperr.AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("error type = %T (%v), want *apperr.AppError", err, err)
			}
			if appErr.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", appErr.Status, http.StatusBadRequest)
			}
			if appErr.Code != apperr.CodeValidationError {
				t.Fatalf("code = %q, want %q", appErr.Code, apperr.CodeValidationError)
			}
		})
	}

	t.Run("nil request body returns 400 VALIDATION_ERROR", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
		req.Body = nil

		var dst samplePayload
		err := api.DecodeJSON(rec, req, &dst)
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("error = %v (%T), want *apperr.AppError", err, err)
		}
		if appErr.Status != http.StatusBadRequest || appErr.Code != apperr.CodeValidationError {
			t.Fatalf("got status=%d code=%q, want 400 VALIDATION_ERROR", appErr.Status, appErr.Code)
		}
	})
}
