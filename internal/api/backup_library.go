package api

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/kongshan4219/stackpier/internal/backup"
)

func RegisterBackupLibraryRoutes(mux *http.ServeMux, l *backup.Library) {
	if mux == nil || l == nil {
		return
	}
	h := libraryHandlers{l}
	mux.HandleFunc("GET /api/v1/backup-storage", func(w http.ResponseWriter, r *http.Request) { WriteData(w, 200, l.Storage()) })
	mux.HandleFunc("GET /api/v1/backup-operations/{id}", func(w http.ResponseWriter, r *http.Request) {
		op, err := l.Operation(r.Context(), r.PathValue("id"))
		libraryResponse(w, 200, op, err)
	})
	mux.HandleFunc("POST /api/v1/backup-storage/reconcile-preview", func(w http.ResponseWriter, r *http.Request) {
		if !libraryBody(w, r, &struct{}{}) {
			return
		}
		WriteData(w, 200, l.PreviewReconcile(r.Context()))
	})
	mux.HandleFunc("POST /api/v1/backup-storage/reconcile", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string `json:"confirm_token"`
		}
		if !libraryBody(w, r, &in) {
			return
		}
		id, err := l.Reconcile(r.Context(), in.Token)
		libraryAccepted(w, id, err)
	})
	mux.HandleFunc("POST /api/v1/backup-storage/inspect-paths", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Primary     string `json:"workload_backup_dir"`
			Independent string `json:"backup_independent_dir"`
		}
		if !libraryBody(w, r, &in) {
			return
		}
		WriteData(w, 200, backup.InspectBackupPaths(in.Primary, in.Independent))
	})
	mux.HandleFunc("POST /api/v1/backup-storage/migrate-preview", func(w http.ResponseWriter, r *http.Request) {
		var in backup.StorageMigrationInput
		if !libraryBody(w, r, &in) {
			return
		}
		WriteData(w, 200, l.PreviewStorageMigration(r.Context(), in))
	})
	mux.HandleFunc("POST /api/v1/backup-storage/migrate", func(w http.ResponseWriter, r *http.Request) {
		var in backup.StorageMigrationInput
		if !libraryBody(w, r, &in) {
			return
		}
		id, err := l.StartStorageMigration(r.Context(), in)
		libraryAccepted(w, id, err)
	})
	mux.HandleFunc("POST /api/v1/backup-storage/legacy-convert-preview", func(w http.ResponseWriter, r *http.Request) {
		if !libraryBody(w, r, &struct{}{}) {
			return
		}
		prev, plan, err := l.PreviewLegacyConversion(r.Context())
		if err != nil {
			WriteError(w, err)
			return
		}
		prev["plan"] = plan
		WriteData(w, 200, prev)
	})
	mux.HandleFunc("POST /api/v1/backup-storage/legacy-convert", func(w http.ResponseWriter, r *http.Request) {
		var in backup.LegacyConversionInput
		if !libraryBody(w, r, &in) {
			return
		}
		res, err := l.ExecuteLegacyConversion(r.Context(), in)
		libraryResponse(w, 200, res, err)
	})
	mux.HandleFunc("POST /api/v1/backup-storage/migrate-rollback", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			OperationID string `json:"operation_id"`
		}
		if !libraryBody(w, r, &in) {
			return
		}
		if err := l.RollbackStorageMigration(r.Context(), in.OperationID); err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, map[string]any{"rolled_back": true})
	})
	mux.HandleFunc("POST /api/v1/backup-imports/preview", h.importPreview)
	mux.HandleFunc("POST /api/v1/backup-imports", h.importCreate)
	mux.HandleFunc("GET /api/v1/backup-imports/{id}", func(w http.ResponseWriter, r *http.Request) {
		s, err := l.Import(r.Context(), r.PathValue("id"))
		libraryResponse(w, 200, s, err)
	})
	mux.HandleFunc("PUT /api/v1/backup-imports/{id}/files/{index}", h.upload)
	mux.HandleFunc("POST /api/v1/backup-imports/{id}/commit", func(w http.ResponseWriter, r *http.Request) {
		if !libraryBody(w, r, &struct{}{}) {
			return
		}
		id := r.PathValue("id")
		libraryAccepted(w, id, l.CommitImport(r.Context(), id))
	})
	mux.HandleFunc("DELETE /api/v1/backup-imports/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := l.CancelImport(r.Context(), r.PathValue("id")); err != nil {
			WriteError(w, err)
			return
		}
		WriteDeleted(w)
	})
	mux.HandleFunc("GET /api/v1/workload-backups", h.list)
	mux.HandleFunc("GET /api/v1/workload-backups/{id}", func(w http.ResponseWriter, r *http.Request) {
		item, err := l.Record(r.Context(), r.PathValue("id"))
		libraryResponse(w, 200, item, err)
	})
	mux.HandleFunc("GET /api/v1/workload-backups/{id}/events", h.list)
	mux.HandleFunc("POST /api/v1/workload-backups/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		if !libraryBody(w, r, &struct{}{}) {
			return
		}
		op, err := l.Verify(r.Context(), r.PathValue("id"))
		libraryAccepted(w, op, err)
	})
	mux.HandleFunc("PUT /api/v1/workload-backups/{id}/protection", h.protection)
	mux.HandleFunc("POST /api/v1/workload-backups/{id}/download-preview", h.downloadPreview)
	mux.HandleFunc("POST /api/v1/workload-backups/{id}/download", h.download)
	mux.HandleFunc("GET /api/v1/backup-objects/{id}", func(w http.ResponseWriter, r *http.Request) {
		detail, err := l.ObjectDetail(r.Context(), r.PathValue("id"))
		libraryResponse(w, 200, detail, err)
	})
	mux.HandleFunc("POST /api/v1/backup-objects/{id}/download-preview", h.objectDownloadPreview)
	mux.HandleFunc("POST /api/v1/backup-objects/{id}/download", h.objectDownload)
	mux.HandleFunc("POST /api/v1/workload-backups/{id}/delete-preview", func(w http.ResponseWriter, r *http.Request) {
		if !libraryBody(w, r, &struct{}{}) {
			return
		}
		preview, err := l.PreviewDelete(r.Context(), r.PathValue("id"))
		libraryResponse(w, 200, preview, err)
	})
	mux.HandleFunc("POST /api/v1/workload-backups/{id}/delete", h.remove)
	mux.HandleFunc("POST /api/v1/backup-plans/{id}/cleanup-preview", func(w http.ResponseWriter, r *http.Request) {
		if !libraryBody(w, r, &struct{}{}) {
			return
		}
		scope, err := l.PreviewCleanup(r.Context(), r.PathValue("id"))
		libraryResponse(w, 200, scope, err)
	})
	mux.HandleFunc("POST /api/v1/backup-plans/{id}/cleanup", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token    string `json:"confirm_token"`
			Revision int    `json:"revision"`
		}
		if !libraryBody(w, r, &in) {
			return
		}
		id, err := l.CleanupPlan(r.Context(), r.PathValue("id"), in.Revision, in.Token)
		libraryAccepted(w, id, err)
	})
}

type libraryHandlers struct{ l *backup.Library }

const maxImportBodyBytes int64 = 64 << 20

func libraryBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := requireEmptyQuery(r); err != nil {
		WriteError(w, err)
		return false
	}
	if r.ContentLength == 0 {
		if _, ok := dst.(*struct{}); ok {
			return true
		}
		if _, ok := dst.(*backup.DownloadInput); ok {
			return true
		}
		if _, ok := dst.(*backup.ObjectDownloadInput); ok {
			return true
		}
	}
	if _, ok := dst.(*backup.ImportInput); ok {
		// Metadata for a 100,000-entry tree can exceed the usual 1 MiB.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxImportBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			WriteError(w, mapDecodeError(err))
			return false
		}
		if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
			if _, ok := err.(*http.MaxBytesError); ok {
				WriteError(w, mapDecodeError(err))
				return false
			}
			WriteError(w, invalidParameter("body"))
			return false
		}
		return true
	}
	if err := DecodeJSON(w, r, dst); err != nil {
		WriteError(w, err)
		return false
	}
	return true
}

func libraryResponse(w http.ResponseWriter, status int, data any, err error) {
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, status, data)
}

func libraryAccepted(w http.ResponseWriter, id string, err error) {
	libraryResponse(w, 202, map[string]string{"operation_id": id}, err)
}

func (h libraryHandlers) importPreview(w http.ResponseWriter, r *http.Request) {
	var in backup.ImportInput
	if !libraryBody(w, r, &in) {
		return
	}
	p, err := h.l.PreviewImport(r.Context(), in)
	libraryResponse(w, 200, p, err)
}

func (h libraryHandlers) importCreate(w http.ResponseWriter, r *http.Request) {
	var in backup.ImportInput
	if !libraryBody(w, r, &in) {
		return
	}
	s, err := h.l.CreateImport(r.Context(), in)
	libraryResponse(w, 201, s, err)
}

func (h libraryHandlers) upload(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("index")
	index, err := strconv.Atoi(raw)
	if err != nil || index < 0 || raw != strconv.Itoa(index) {
		WriteError(w, invalidParameter("index"))
		return
	}
	e, err := h.l.Upload(r.Context(), r.PathValue("id"), index, r.Body)
	libraryResponse(w, 200, e, err)
}

func (h libraryHandlers) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseBoundedIntQueryParam(q, "limit", 50, 1, 200)
	if err != nil {
		WriteError(w, err)
		return
	}
	offset, err := parseMinIntQueryParam(q, "offset", 0, 0)
	if err != nil {
		WriteError(w, err)
		return
	}
	delete(q, "offset")
	delete(q, "limit")
	if id := r.PathValue("id"); id != "" {
		if len(q) > 0 {
			WriteError(w, invalidParameter("query"))
			return
		}
		events, total, err := h.l.Events(r.Context(), id, limit, offset)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteList(w, 200, events, total)
		return
	}
	filters := map[string]string{}
	for name := range q {
		value, err := parseSingleOptionalStringParam(q, name)
		if err != nil {
			WriteError(w, err)
			return
		}
		filters[name] = value
	}
	records, total, err := h.l.Records(r.Context(), filters, limit, offset)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteList(w, 200, records, total)
}

func (h libraryHandlers) protection(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Protected *bool `json:"protected"`
		Revision  int   `json:"revision"`
		Confirm   bool  `json:"confirm"`
	}
	if !libraryBody(w, r, &in) {
		return
	}
	if in.Protected == nil {
		WriteError(w, invalidParameter("protected"))
		return
	}
	if in.Revision < 1 {
		WriteError(w, invalidParameter("revision"))
		return
	}
	record, err := h.l.Protect(r.Context(), r.PathValue("id"), in.Revision, *in.Protected, in.Confirm)
	libraryResponse(w, 200, record, err)
}

func (h libraryHandlers) downloadPreview(w http.ResponseWriter, r *http.Request) {
	var in backup.DownloadInput
	if !libraryBody(w, r, &in) {
		return
	}
	preview, err := h.l.PreviewDownload(r.Context(), r.PathValue("id"), in)
	libraryResponse(w, 200, preview, err)
}

func writeDownloadResponse(w http.ResponseWriter, run func(begin func(backup.DownloadTarget) io.Writer) error) {
	started := false
	err := run(func(target backup.DownloadTarget) io.Writer {
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": target.Filename})
		if disposition == "" {
			return nil
		}
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Type", target.ContentType)
		w.Header().Del("Content-Encoding")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if target.SizeBytes >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(target.SizeBytes, 10))
		} else {
			w.Header().Del("Content-Length")
		}
		w.WriteHeader(http.StatusOK)
		if target.SizeBytes < 0 {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		started = true
		return w
	})
	if err != nil {
		if !started {
			WriteError(w, err)
			return
		}
		panic(http.ErrAbortHandler)
	}
}

func (h libraryHandlers) download(w http.ResponseWriter, r *http.Request) {
	var in backup.DownloadInput
	if !libraryBody(w, r, &in) {
		return
	}
	writeDownloadResponse(w, func(begin func(backup.DownloadTarget) io.Writer) error {
		return h.l.Download(r.Context(), r.PathValue("id"), in, begin)
	})
}

func (h libraryHandlers) objectDownloadPreview(w http.ResponseWriter, r *http.Request) {
	if !libraryBody(w, r, &struct{}{}) {
		return
	}
	preview, err := h.l.PreviewObjectDownload(r.Context(), r.PathValue("id"))
	libraryResponse(w, 200, preview, err)
}

func (h libraryHandlers) objectDownload(w http.ResponseWriter, r *http.Request) {
	var in backup.ObjectDownloadInput
	if !libraryBody(w, r, &in) {
		return
	}
	writeDownloadResponse(w, func(begin func(backup.DownloadTarget) io.Writer) error {
		return h.l.DownloadObject(r.Context(), r.PathValue("id"), in, begin)
	})
}

func (h libraryHandlers) remove(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision  int    `json:"revision"`
		ConfirmID string `json:"confirm_id"`
		Token     string `json:"confirm_token"`
	}
	if !libraryBody(w, r, &in) {
		return
	}
	op, err := h.l.Delete(r.Context(), r.PathValue("id"), in.Revision, in.ConfirmID, in.Token)
	libraryAccepted(w, op, err)
}
