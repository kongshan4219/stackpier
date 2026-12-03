package api

import (
	"errors"
	"net/http"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func registerDockerVolumeRoutes(mux *http.ServeMux, o *workload.Operations) {
	const base = "/api/v1/servers/{id}/docker-volumes"
	mux.HandleFunc("GET "+base, volumeEndpoint(func(w http.ResponseWriter, r *http.Request) error {
		items, err := o.ListDockerVolumes(r.Context(), r.PathValue("id"))
		if err == nil {
			WriteList(w, http.StatusOK, items, len(items))
		}
		return err
	}))
	mux.HandleFunc("POST "+base+"/refresh", volumeEndpoint(func(w http.ResponseWriter, r *http.Request) error {
		items, err := o.RefreshDockerVolumes(r.Context(), r.PathValue("id"))
		if err == nil {
			WriteList(w, http.StatusOK, items, len(items))
		}
		return err
	}))
	mux.HandleFunc("DELETE "+base+"/{volume_id}", volumeEndpoint(func(w http.ResponseWriter, r *http.Request) error {
		item, err := o.DeleteDockerVolume(r.Context(), r.PathValue("id"), r.PathValue("volume_id"))
		if err == nil {
			// Keep the inventory resource (including the Engine's latest receipt).
			WriteData(w, http.StatusOK, item)
		}
		return err
	}))
}

func volumeEndpoint(handle func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Only the path selects a volume. In particular, do not silently
		// execute a deletion when the caller supplied other targets or flags.
		if r.URL.RawQuery != "" {
			WriteError(w, invalidParameter("query"))
			return
		}
		if r.ContentLength != 0 {
			if err := DecodeJSON(w, r, &struct{}{}); err != nil {
				WriteError(w, err)
				return
			}
		}
		if err := handle(w, r); err != nil {
			if errors.Is(err, server.ErrNotFound) {
				err = apperr.New(http.StatusNotFound, apperr.CodeNotFound, "server not found", map[string]any{"resource": "server", "id": r.PathValue("id")})
			}
			WriteError(w, err)
		}
	}
}
