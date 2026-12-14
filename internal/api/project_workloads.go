package api

import (
	"encoding/json"
	"net/http"

	"github.com/kongshan4219/stackpier/internal/systemd"
)

func registerProjectWorkloads(m *http.ServeMux, r *systemd.Runtime) {
	const base = "/api/v1/workloads"
	registerProjectReads(m, r.Operations)
	save := func(w http.ResponseWriter, req *http.Request) {
		var fields map[string]json.RawMessage
		if err := DecodeJSON(w, req, &fields); err != nil {
			WriteError(w, err)
			return
		}
		item, err := r.Workloads.SaveProject(req.Context(), req.PathValue("id"), fields)
		if err != nil {
			WriteError(w, err)
			return
		}
		code := 200
		if req.Method == "POST" {
			code = 201
		}
		WriteData(w, code, item)
	}
	m.HandleFunc("POST "+base+"/{id}/deploy-preview", func(w http.ResponseWriter, req *http.Request) {
		if req.ContentLength != 0 {
			WriteError(w, invalidParameter("body"))
			return
		}
		plan, err := r.Operations.PreviewProject(req.Context(), req.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, plan)
	})
	m.HandleFunc("POST "+base+"/{id}/actions/{action}", func(w http.ResponseWriter, req *http.Request) {
		if req.URL.RawQuery != "" {
			WriteError(w, invalidParameter("query"))
			return
		}
		var fields map[string]string
		if req.ContentLength != 0 {
			if err := DecodeJSON(w, req, &fields); err != nil {
				WriteError(w, err)
				return
			}
			if fields == nil {
				WriteError(w, invalidParameter("body"))
				return
			}
		}
		t, err := r.Operations.AdmitProject(req.Context(), req.PathValue("id"), req.PathValue("action"), fields)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 202, map[string]string{"task_id": t.ID})
	})
	m.HandleFunc("POST "+base, save)
	m.HandleFunc("PATCH "+base+"/{id}", save)
	m.HandleFunc("DELETE "+base+"/{id}", func(w http.ResponseWriter, req *http.Request) {
		if req.URL.RawQuery != "" || req.ContentLength != 0 {
			WriteError(w, invalidParameter("force_local"))
			return
		}
		if err := r.Workloads.DeleteDraft(req.Context(), req.PathValue("id")); err != nil {
			WriteError(w, err)
			return
		}
		WriteDeleted(w)
	})
}
