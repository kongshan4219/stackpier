package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"unicode"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
)

func RegisterArtifactRoutes(mux *http.ServeMux, svc *artifact.Service) {
	if mux == nil || svc == nil {
		return
	}
	mux.HandleFunc("GET /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		items, err := svc.List(r.Context())
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteList(w, http.StatusOK, items, len(items))
	})
	mux.HandleFunc("POST /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		a, err := uploadArtifact(r, svc)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusCreated, a)
	})
	mux.HandleFunc("GET /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		a, err := svc.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, a)
	})
	mux.HandleFunc("DELETE /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := svc.Delete(r.Context(), r.PathValue("id")); err != nil {
			WriteError(w, err)
			return
		}
		WriteDeleted(w)
	})
}

func invalidUpload(field, reason string) error {
	return apperr.New(
		http.StatusBadRequest,
		apperr.CodeValidationError,
		"invalid multipart upload",
		map[string]string{"field": field, "reason": reason},
	)
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func rawPartFilename(part interface {
	FileName() string
}, contentDisposition string) string {
	if contentDisposition != "" {
		if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
			if raw, ok := params["filename"]; ok {
				return raw
			}
		}
	}
	return part.FileName()
}

func sanitizeUploadFilename(raw string) (string, bool) {
	if containsControlChar(raw) {
		return "", false
	}
	normalized := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasSuffix(normalized, "/") {
		return "", false
	}
	base := strings.TrimSpace(path.Base(normalized))
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "", false
	}
	return base, true
}

func uploadArtifact(r *http.Request, svc *artifact.Service) (artifact.Artifact, error) {
	var zero artifact.Artifact
	reader, err := r.MultipartReader()
	if err != nil {
		return zero, invalidUpload("multipart", "invalid_multipart")
	}
	fields := make(map[string]string)
	var pending *artifact.Pending
	var filename string
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return zero, invalidUpload("multipart", "malformed_multipart")
		}
		field := part.FormName()
		switch field {
		case "file":
			if pending != nil {
				return zero, invalidUpload(field, "duplicate_field")
			}
			cleaned, ok := sanitizeUploadFilename(rawPartFilename(part, part.Header.Get("Content-Disposition")))
			if !ok {
				return zero, invalidUpload(field, "invalid_filename")
			}
			filename = cleaned
			pending, err = svc.Stage(part)
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return zero, invalidUpload(field, "unexpected_eof")
			}
			if err != nil {
				return zero, err
			}
			defer pending.Discard()
		case "name", "version":
			if _, seen := fields[field]; seen {
				return zero, invalidUpload(field, "duplicate_field")
			}
			if part.FileName() != "" {
				return zero, invalidUpload(field, "unexpected_file")
			}
			value, err := io.ReadAll(io.LimitReader(part, MaxJSONBodyBytes+1))
			if err != nil {
				return zero, invalidUpload(field, "read_failed")
			}
			if int64(len(value)) > MaxJSONBodyBytes {
				return zero, payloadTooLargeError(MaxJSONBodyBytes)
			}
			rawVal := string(value)
			if containsControlChar(rawVal) {
				return zero, invalidUpload(field, "invalid_characters")
			}
			fields[field] = strings.TrimSpace(rawVal)
			if fields[field] == "" {
				return zero, invalidUpload(field, "required")
			}
		default:
			if field == "" {
				return zero, invalidUpload("multipart", "invalid_disposition")
			}
			return zero, invalidUpload(field, "unknown_field")
		}
	}
	if pending == nil {
		return zero, invalidUpload("file", "required")
	}
	for _, field := range []string{"name", "version"} {
		if fields[field] == "" {
			return zero, invalidUpload(field, "required")
		}
	}
	return pending.Save(r.Context(), fields["name"], fields["version"], filename)
}
