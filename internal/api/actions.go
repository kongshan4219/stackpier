package api

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func registerProjectReads(mux *http.ServeMux, o *workload.Operations) {
	mux.HandleFunc("POST /api/v1/workloads/{id}/sync", func(w http.ResponseWriter, r *http.Request) {
		item, err := o.Sync(r.Context(), r.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, item)
	})
	mux.HandleFunc("GET /api/v1/workloads/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			WriteError(w, invalidParameter("query"))
			return
		}
		service := query.Get("service")
		if values, ok := query["service"]; ok && (len(values) != 1 || !driver.ProjectServiceName.MatchString(service)) {
			WriteError(w, invalidParameter("service"))
			return
		}
		lines := driver.DefaultLogLines
		if values, ok := query["lines"]; ok {
			var err error
			lines, err = strconv.Atoi(values[0])
			if err != nil || len(values) != 1 || lines < driver.MinLogLines || lines > driver.MaxLogLines {
				WriteError(w, invalidParameter("lines"))
				return
			}
		}
		id := r.PathValue("id")
		content, err := o.ProjectLogs(r.Context(), id, lines, service)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, map[string]any{"workload_id": id, "content": content, "lines": lines})
	})
}
func invalidParameter(field string) error {
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, "invalid "+field, map[string]any{"field": field, "reason": "invalid_value"})
}
