package api

import (
	"net/http"

	certsync "github.com/kongshan4219/stackpier/internal/certificate/sync"
)

// RegisterCertificateSyncRoutes mounts the M9 HTTP §4.12 server certificate
// synchronization endpoints.
func RegisterCertificateSyncRoutes(mux *http.ServeMux, s *certsync.Service) {
	if mux == nil || s == nil {
		return
	}
	register := func(method, path string, f http.HandlerFunc) {
		mux.HandleFunc(method+" /api/v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			f(w, r)
		})
	}
	reply := func(w http.ResponseWriter, res certsync.Reply, err error) {
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, res.Status, res.Data)
	}

	register("GET", "certificates/{id}/sync-targets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			WriteError(w, invalidParameter("query"))
			return
		}
		items, err := s.ListByCertificate(r.Context(), r.PathValue("id"))
		certificateList(w, items, len(items), err)
	})
	register("GET", "servers/{id}/certificate-sync-targets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			WriteError(w, invalidParameter("query"))
			return
		}
		items, err := s.ListByServer(r.Context(), r.PathValue("id"))
		certificateList(w, items, len(items), err)
	})
	register("GET", "certificate-sync-requests/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			WriteError(w, invalidParameter("query"))
			return
		}
		rec, err := s.Request(r.Context(), r.PathValue("key"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, rec)
	})

	register("POST", "certificates/{id}/sync-targets/preview", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.AddInput
		if !decodeCertificate(w, r, &in, "revision server_ids auto_sync sync_now") {
			return
		}
		preview, err := s.PreviewAdd(r.Context(), r.PathValue("id"), in)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, preview)
	})
	register("POST", "certificates/{id}/sync-targets", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.AddInput
		if !decodeCertificate(w, r, &in, "revision server_ids auto_sync sync_now confirm_token") {
			return
		}
		res, err := s.Add(r.Context(), r.Header.Get("Idempotency-Key"), r.PathValue("id"), in)
		reply(w, res, err)
	})

	register("POST", "certificates/{id}/sync-targets/{target_id}/preview", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.PatchInput
		if !decodeCertificate(w, r, &in, "revision auto_sync") {
			return
		}
		preview, err := s.PreviewPatch(r.Context(), r.PathValue("id"), r.PathValue("target_id"), in)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, preview)
	})
	register("PATCH", "certificates/{id}/sync-targets/{target_id}", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.PatchInput
		if !decodeCertificate(w, r, &in, "revision auto_sync confirm_token") {
			return
		}
		res, err := s.Patch(r.Context(), r.Header.Get("Idempotency-Key"), r.PathValue("id"), r.PathValue("target_id"), in)
		reply(w, res, err)
	})

	register("DELETE", "certificates/{id}/sync-targets/{target_id}", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			WriteError(w, invalidParameter("body"))
			return
		}
		q := r.URL.Query()
		for k, vals := range q {
			if len(vals) != 1 || (k != "revision" && k != "acknowledge_unknown") {
				WriteError(w, invalidParameter("query"))
				return
			}
		}
		revision, err := parseMinIntQueryParam(q, "revision", 0, 1)
		if err != nil || revision == 0 {
			WriteError(w, invalidParameter("revision"))
			return
		}
		ack := false
		if q.Has("acknowledge_unknown") {
			raw := q.Get("acknowledge_unknown")
			if raw != "true" && raw != "false" {
				WriteError(w, invalidParameter("acknowledge_unknown"))
				return
			}
			ack = raw == "true"
		}
		res, err := s.Delete(r.Context(), r.Header.Get("Idempotency-Key"), r.PathValue("id"), r.PathValue("target_id"), revision, ack)
		reply(w, res, err)
	})

	register("POST", "certificates/{id}/sync-targets/{target_id}/sync", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.SyncInput
		if !decodeCertificate(w, r, &in, "revision version_id retry_of") {
			return
		}
		res, err := s.SyncTarget(r.Context(), r.Header.Get("Idempotency-Key"), r.PathValue("id"), r.PathValue("target_id"), in)
		reply(w, res, err)
	})

	register("POST", "certificates/{id}/sync-targets/sync/preview", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.SyncAllInput
		if !decodeCertificate(w, r, &in, "revision version_id") {
			return
		}
		preview, err := s.PreviewSyncAll(r.Context(), r.PathValue("id"), in)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, preview)
	})
	register("POST", "certificates/{id}/sync-targets/sync", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.SyncAllInput
		if !decodeCertificate(w, r, &in, "revision version_id confirm_token") {
			return
		}
		res, err := s.SyncAll(r.Context(), r.Header.Get("Idempotency-Key"), r.PathValue("id"), in)
		reply(w, res, err)
	})

	register("POST", "certificates/{id}/sync-targets/{target_id}/reconcile", func(w http.ResponseWriter, r *http.Request) {
		var in certsync.ReconcileInput
		if !decodeCertificate(w, r, &in, "revision") {
			return
		}
		res, err := s.Reconcile(r.Context(), r.Header.Get("Idempotency-Key"), r.PathValue("id"), r.PathValue("target_id"), in)
		reply(w, res, err)
	})
}
