package api

// These endpoints are historical M3–M5 test fixtures, never compiled into the
// published manager. Keeping them here preserves migration/legacy evidence
// without allowing tests to confuse old and production routes.
import (
	"encoding/json"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/systemd"
	"github.com/kongshan4219/stackpier/internal/workload"
	"net/http"
)

func RegisterM5FixtureRoutes(mux *http.ServeMux, r *systemd.Runtime) {
	RegisterArtifactRoutes(mux, r.Artifacts)
	RegisterWorkloadRoutes(mux, r.Workloads)
	RegisterTaskRoutes(mux, r.Tasks)
	registerOperations(mux, r.Operations)
	registerMappingTargetRoutes(mux, r.Operations)
}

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
func registerOperations(mux *http.ServeMux, o *workload.Operations) {
	mux.HandleFunc("POST /api/v1/workloads/{id}/actions/{action}", func(w http.ResponseWriter, r *http.Request) {
		var purge *bool
		if r.ContentLength != 0 {
			var body map[string]json.RawMessage
			if err := DecodeJSON(w, r, &body); err != nil {
				WriteError(w, err)
				return
			}
			for k, v := range body {
				if k != "purge_volumes" || json.Unmarshal(v, &purge) != nil || purge == nil {
					WriteError(w, invalidParameter("purge_volumes"))
					return
				}
			}
		}
		t, err := o.Enqueue(r.Context(), r.PathValue("id"), r.PathValue("action"), purge)
		if err != nil {
			WriteError(w, err)
			return
		}
		t.TaskID = t.ID
		WriteData(w, http.StatusAccepted, t)
	})
	registerProjectReads(mux, o)
}
