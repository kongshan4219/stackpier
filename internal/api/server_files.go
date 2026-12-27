package api

import (
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"

	"github.com/kongshan4219/stackpier/internal/server"
)

func (h *serverHandlers) files(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.RawQuery != "" {
		WriteError(w, invalidParameter("query"))
		return
	}
	action := r.PathValue("action")
	var in server.FileRequest
	if action == "upload" {
		in.OperationID = r.Header.Get("X-Operation-ID")
	} else if err := DecodeJSON(w, r, &in); err != nil {
		WriteError(w, err)
		return
	}
	started := false
	result, err := h.svc.Files(r.Context(), r.PathValue("id"), action, in, r.Body, func(file io.Reader, size int64) error {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(in.Path)}))
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		started = true
		w.WriteHeader(200)
		_, err := io.CopyN(w, file, size)
		return err
	})
	if started {
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, 200, result)
}
