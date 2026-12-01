package api

import (
	"net/http"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/workload"
)

// RegisterWorkloadRoutes mounts workload CRUD endpoints on mux.
func RegisterWorkloadRoutes(mux *http.ServeMux, svc *workload.Service) {
	if mux == nil || svc == nil {
		return
	}

	h := &workloadHandlers{svc: svc}
	mux.HandleFunc("GET /api/v1/workloads", h.list)
	mux.HandleFunc("POST /api/v1/workloads", h.create)
	mux.HandleFunc("GET /api/v1/workloads/{id}", h.get)
	mux.HandleFunc("PATCH /api/v1/workloads/{id}", h.patch)
	mux.HandleFunc("DELETE /api/v1/workloads/{id}", h.delete)
}

type workloadHandlers struct {
	svc *workload.Service
}

func (h *workloadHandlers) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	items, err := h.svc.List(r.Context(), workload.ListFilter{
		ServerID: q.Get("server_id"),
		Type:     q.Get("type"),
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteList(w, http.StatusOK, items, len(items))
}

func (h *workloadHandlers) create(w http.ResponseWriter, r *http.Request) {
	var in workload.CreateInput
	if err := DecodeJSON(w, r, &in); err != nil {
		WriteError(w, err)
		return
	}
	created, err := h.svc.Create(r.Context(), in)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusCreated, created)
}

func (h *workloadHandlers) get(w http.ResponseWriter, r *http.Request) {
	item, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, item)
}

func (h *workloadHandlers) patch(w http.ResponseWriter, r *http.Request) {
	var in workload.PatchInput
	if err := DecodeJSON(w, r, &in); err != nil {
		WriteError(w, err)
		return
	}
	updated, err := h.svc.Patch(r.Context(), r.PathValue("id"), in)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, updated)
}

func (h *workloadHandlers) delete(w http.ResponseWriter, r *http.Request) {
	forceLocal, err := parseStrictBoolQueryParam(r, "force_local")
	if err != nil {
		WriteError(w, err)
		return
	}
	if err := h.svc.Delete(r.Context(), r.PathValue("id"), forceLocal); err != nil {
		WriteError(w, err)
		return
	}
	WriteDeleted(w)
}

func parseStrictBoolQueryParam(r *http.Request, name string) (bool, error) {
	values, ok := r.URL.Query()[name]
	if !ok {
		return false, nil
	}
	if len(values) != 1 {
		return false, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			name+" must be specified at most once",
			map[string]any{"field": name, "reason": "invalid_value"},
		)
	}
	switch values[0] {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			name+" must be 'true' or 'false'",
			map[string]any{"field": name, "reason": "invalid_value"},
		)
	}
}
