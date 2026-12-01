package api

import (
	"errors"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
)

func RegisterArtifactRoutes(mux *http.ServeMux, svc *artifact.Service) {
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
func invalidUpload(field string) error {
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, "invalid multipart upload", map[string]string{"field": field})
}
func uploadArtifact(r *http.Request, svc *artifact.Service) (artifact.Artifact, error) {
	var zero artifact.Artifact
	reader, err := r.MultipartReader()
	if err != nil {
		return zero, invalidUpload("multipart")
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
			return zero, invalidUpload("multipart")
		}
		field := part.FormName()
		switch field {
		case "file":
			filename = path.Base(strings.ReplaceAll(part.FileName(), `\`, "/"))
			if pending != nil || filename == "." || filename == ".." || filename == "/" {
				return zero, invalidUpload(field)
			}
			pending, err = svc.Stage(part)
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return zero, invalidUpload(field)
			}
			if err != nil {
				return zero, err
			}
			defer pending.Discard()
		case "name", "version":
			if _, seen := fields[field]; seen || part.FileName() != "" {
				return zero, invalidUpload(field)
			}
			value, err := io.ReadAll(io.LimitReader(part, MaxJSONBodyBytes+1))
			if err != nil {
				return zero, invalidUpload(field)
			}
			if int64(len(value)) > MaxJSONBodyBytes {
				return zero, payloadTooLargeError()
			}
			fields[field] = strings.TrimSpace(string(value))
			if fields[field] == "" {
				return zero, invalidUpload(field)
			}
		default:
			return zero, invalidUpload(field)
		}
	}
	if pending == nil {
		return zero, invalidUpload("file")
	}
	for _, field := range []string{"name", "version"} {
		if fields[field] == "" {
			return zero, invalidUpload(field)
		}
	}
	return pending.Save(r.Context(), fields["name"], fields["version"], filename)
}
