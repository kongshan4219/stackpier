package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
)

func RegisterProjectRoutes(mux *http.ServeMux, p *artifact.Projects) {
	const base = "/api/v1/project-templates"
	respond := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, v)
	}
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		items, err := p.List(r.Context())
		if err != nil {
			WriteError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"data": items, "meta": map[string]any{"total": len(items), "max_artifact_size_bytes": p.MaxBytes()}})
	})
	mux.HandleFunc("GET "+base+"/{name}/files", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		files, err := p.Files(r.Context(), r.PathValue("name"))
		if err != nil {
			WriteError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{
			"data": files.Paths,
			"meta": map[string]any{"total": len(files.Paths), "directories": files.Directories},
		})
	})
	mux.HandleFunc("POST "+base+"/{name}/entries", func(w http.ResponseWriter, r *http.Request) {
		var input artifact.EntryChange
		if err := DecodeJSON(w, r, &input); err != nil {
			WriteError(w, err)
			return
		}
		data, err := p.ChangeEntry(r.Context(), r.PathValue("name"), input)
		respond(w, data, err)
	})
	mux.HandleFunc("POST "+base+"/{name}/entries/upload", func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 1 || len(query["parent"]) != 1 {
			WriteError(w, invalidParameter("parent"))
			return
		}
		reader, err := r.MultipartReader()
		if err != nil {
			WriteError(w, invalidParameter("multipart"))
			return
		}
		err = p.UploadEntry(r.Context(), r.PathValue("name"), query.Get("parent"), reader)
		respond(w, map[string]bool{"uploaded": true}, err)
	})
	mux.HandleFunc("GET "+base+"/{name}/file", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 1 || len(query["path"]) != 1 {
			WriteError(w, invalidParameter("path"))
			return
		}
		file, err := p.ReadFile(r.Context(), r.PathValue("name"), query.Get("path"))
		respond(w, file, err)
	})
	mux.HandleFunc("PUT "+base+"/{name}/file", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var input struct {
			Path    string          `json:"path"`
			Content json.RawMessage `json:"content"`
			Token   string          `json:"edit_token"`
		}
		if err := DecodeJSON(w, r, &input); err != nil {
			WriteError(w, err)
			return
		}
		// Check the wire bytes before encoding/json replaces invalid UTF-8.
		var content *string
		if !utf8.Valid(input.Content) || json.Unmarshal(input.Content, &content) != nil || content == nil {
			WriteError(w, invalidParameter("content"))
			return
		}
		file, err := p.SaveFile(r.Context(), r.PathValue("name"), artifact.ProjectFile{
			Path: input.Path, Content: *content, Token: input.Token,
		})
		respond(w, file, err)
	})
	mux.HandleFunc("POST "+base+"/upload-preview", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Name string `json:"template_name"`
		}
		if err := DecodeJSON(w, r, &input); err != nil {
			WriteError(w, err)
			return
		}
		data, err := p.PreviewUpload(r.Context(), input.Name)
		respond(w, data, err)
	})
	mux.HandleFunc("POST "+base+"/upload", func(w http.ResponseWriter, r *http.Request) {
		reader, err := r.MultipartReader()
		if err != nil {
			WriteError(w, invalidParameter("multipart"))
			return
		}
		data, err := p.Upload(r.Context(), reader)
		respond(w, data, err)
	})
	mux.HandleFunc("PATCH "+base+"/{name}", func(w http.ResponseWriter, r *http.Request) {
		var input map[string]json.RawMessage
		if err := DecodeJSON(w, r, &input); err != nil {
			WriteError(w, err)
			return
		}
		if auto, ok := input["auto_scan"]; ok {
			var enabled *bool
			if len(input) != 1 || json.Unmarshal(auto, &enabled) != nil || enabled == nil {
				WriteError(w, invalidParameter("auto_scan"))
				return
			}
			data, err := p.SetAuto(r.Context(), r.PathValue("name"), *enabled)
			respond(w, data, err)
			return
		}
		var name, id string
		if raw, ok := input["template_id"]; ok {
			if json.Unmarshal(raw, &id) != nil || id == "" {
				WriteError(w, invalidParameter("template_id"))
				return
			}
			delete(input, "template_id")
		}
		if len(input) != 1 || json.Unmarshal(input["template_name"], &name) != nil || name == "" {
			WriteError(w, invalidParameter("template_name"))
			return
		}
		data, err := p.Rename(r.Context(), r.PathValue("name"), name, id)
		respond(w, data, err)
	})
	scan := func(w http.ResponseWriter, r *http.Request) {
		id, err := p.Scan(r.Context(), r.PathValue("name"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 202, map[string]string{"operation_id": id})
	}
	mux.HandleFunc("POST "+base+"/scan", scan)
	mux.HandleFunc("POST "+base+"/{name}/cleanup-preview", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 || r.URL.RawQuery != "" {
			WriteError(w, invalidParameter("cleanup"))
			return
		}
		view, err := p.PreviewCleanup(r.Context(), r.PathValue("name"))
		if err != nil {
			WriteError(w, err)
			return
		}
		data := backup.Preview("template_cleanup", view, nil, nil)
		data["backup_impact"] = view.Impact
		data["requires_confirmation"] = view.Confirm
		WriteData(w, 200, data)
	})
	mux.HandleFunc("POST "+base+"/{name}/cleanup", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			WriteError(w, invalidParameter("cleanup"))
			return
		}
		var confirm func(artifact.CleanupPreview) error
		if r.ContentLength != 0 {
			var in struct {
				Token string `json:"confirm_token"`
			}
			if err := DecodeJSON(w, r, &in); err != nil {
				WriteError(w, err)
				return
			}
			confirm = func(view artifact.CleanupPreview) error {
				return backup.Confirm("template_cleanup", view, in.Token)
			}
		}
		id, err := p.ConfirmCleanup(r.Context(), r.PathValue("name"), confirm)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 202, map[string]string{"operation_id": id})
	})
	mux.HandleFunc("POST "+base+"/{name}/scan", scan)
	mux.HandleFunc("GET /api/v1/template-operations/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, err := p.Operation(r.Context(), r.PathValue("id"))
		respond(w, data, err)
	})
	mux.HandleFunc("GET "+base+"/{name}/versions", func(w http.ResponseWriter, r *http.Request) {
		data, err := p.Versions(r.Context(), r.PathValue("name"), 0)
		if err != nil {
			WriteError(w, err)
			return
		}
		items := data.([]artifact.VersionInfo)
		WriteList(w, 200, items, len(items))
	})
	mux.HandleFunc("GET "+base+"/{name}/versions/{version}", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
		if err != nil || version <= 0 {
			WriteError(w, invalidParameter("version"))
			return
		}
		data, err := p.Versions(r.Context(), r.PathValue("name"), version)
		respond(w, data, err)
	})
	mux.HandleFunc("POST "+base+"/{name}/delete-preview", func(w http.ResponseWriter, r *http.Request) {
		data, err := p.PreviewDelete(r.Context(), r.PathValue("name"))
		respond(w, data, err)
	})
	mux.HandleFunc("DELETE "+base+"/{name}", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Confirm string `json:"confirm_template_name"`
			Token   string `json:"delete_token"`
		}
		if err := DecodeJSON(w, r, &input); err != nil {
			WriteError(w, err)
			return
		}
		if err := p.DeleteTemplate(r.Context(), r.PathValue("name"), input.Confirm, input.Token); err != nil {
			WriteError(w, err)
			return
		}
		WriteDeleted(w)
	})
}
