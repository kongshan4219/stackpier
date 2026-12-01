package api

import (
	"net/http"

	"github.com/kongshan4219/stackpier/internal/monitor"
)

// RegisterMetricsRoutes mounts host monitoring query endpoints on mux.
func RegisterMetricsRoutes(mux *http.ServeMux, svc *monitor.Service) {
	if mux == nil || svc == nil {
		return
	}

	h := &metricsHandlers{svc: svc}
	mux.HandleFunc("GET /api/v1/servers/{id}/metrics/latest", h.latest)
	mux.HandleFunc("GET /api/v1/servers/{id}/metrics", h.history)
}

type metricsHandlers struct {
	svc *monitor.Service
}

func (h *metricsHandlers) latest(w http.ResponseWriter, r *http.Request) {
	sample, err := h.svc.GetLatest(r.Context(), r.PathValue("id"))
	if err != nil {
		WriteError(w, err)
		return
	}
	if sample == nil {
		WriteData(w, http.StatusOK, nil)
		return
	}
	WriteData(w, http.StatusOK, sample)
}

func (h *metricsHandlers) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	samples, err := h.svc.QueryHistory(
		r.Context(),
		r.PathValue("id"),
		q.Get("from"),
		q.Get("to"),
		q.Get("step"),
	)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteList(w, http.StatusOK, samples, len(samples))
}
