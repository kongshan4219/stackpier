package api

import (
	"net/http"

	"github.com/kongshan4219/stackpier/internal/workload"
)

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

func (h *workloadHandlers) get(w http.ResponseWriter, r *http.Request) {
	item, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, item)
}
