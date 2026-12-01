package api

import (
	"net/http"

	"github.com/kongshan4219/stackpier/internal/server"
)

type trustHostKeyRequest struct {
	ConfirmChange bool `json:"confirm_change"`
}

// RegisterServerRoutes mounts all 7 /api/v1/servers* endpoints on mux.
func RegisterServerRoutes(mux *http.ServeMux, svc *server.Service) {
	if mux == nil || svc == nil {
		return
	}

	h := &serverHandlers{svc: svc}
	mux.HandleFunc("GET /api/v1/servers", h.list)
	mux.HandleFunc("POST /api/v1/servers", h.create)
	mux.HandleFunc("GET /api/v1/servers/{id}", h.get)
	mux.HandleFunc("PATCH /api/v1/servers/{id}", h.patch)
	mux.HandleFunc("DELETE /api/v1/servers/{id}", h.delete)
	mux.HandleFunc("POST /api/v1/servers/{id}/probe", h.probe)
	mux.HandleFunc("POST /api/v1/servers/{id}/trust-host-key", h.trustHostKey)
}

type serverHandlers struct {
	svc *server.Service
}

func (h *serverHandlers) list(w http.ResponseWriter, r *http.Request) {
	servers, err := h.svc.List(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteList(w, http.StatusOK, servers, len(servers))
}

func (h *serverHandlers) create(w http.ResponseWriter, r *http.Request) {
	var in server.CreateInput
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

func (h *serverHandlers) get(w http.ResponseWriter, r *http.Request) {
	srv, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, srv)
}

func (h *serverHandlers) patch(w http.ResponseWriter, r *http.Request) {
	var in server.PatchInput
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

func (h *serverHandlers) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Delete(r.Context(), r.PathValue("id")); err != nil {
		WriteError(w, err)
		return
	}
	WriteDeleted(w)
}

func (h *serverHandlers) probe(w http.ResponseWriter, r *http.Request) {
	probed, err := h.svc.Probe(r.Context(), r.PathValue("id"))
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, probed)
}

func (h *serverHandlers) trustHostKey(w http.ResponseWriter, r *http.Request) {
	var req trustHostKeyRequest
	if err := DecodeJSON(w, r, &req); err != nil {
		WriteError(w, err)
		return
	}
	updated, err := h.svc.TrustHostKey(r.Context(), r.PathValue("id"), req.ConfirmChange)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, updated)
}
