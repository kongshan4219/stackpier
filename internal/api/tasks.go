package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
)

// RegisterTaskRoutes mounts asynchronous task query endpoints on mux.
func RegisterTaskRoutes(mux *http.ServeMux, svc *task.Service) {
	if mux == nil || svc == nil {
		return
	}

	h := &taskHandlers{svc: svc}
	mux.HandleFunc("GET /api/v1/tasks", h.list)
	mux.HandleFunc("GET /api/v1/tasks/{id}", h.get)
}

type taskHandlers struct {
	svc *task.Service
}

func (h *taskHandlers) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	limit, err := parseBoundedIntQueryParam(q, "limit", task.DefaultListLimit, task.MinListLimit, task.MaxListLimit)
	if err != nil {
		WriteError(w, err)
		return
	}

	offset, err := parseMinIntQueryParam(q, "offset", 0, 0)
	if err != nil {
		WriteError(w, err)
		return
	}

	status, err := parseSingleOptionalStringParam(q, "status")
	if err != nil {
		WriteError(w, err)
		return
	}

	serverID, err := parseSingleOptionalStringParam(q, "server_id")
	if err != nil {
		WriteError(w, err)
		return
	}

	workloadID, err := parseSingleOptionalStringParam(q, "workload_id")
	if err != nil {
		WriteError(w, err)
		return
	}

	items, total, err := h.svc.List(r.Context(), task.ListFilter{
		ServerID:   serverID,
		WorkloadID: workloadID,
		Status:     status,
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteList(w, http.StatusOK, items, total)
}

func (h *taskHandlers) get(w http.ResponseWriter, r *http.Request) {
	item, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, http.StatusOK, item)
}

func parseSingleOptionalStringParam(q map[string][]string, name string) (string, error) {
	values, ok := q[name]
	if !ok {
		return "", nil
	}
	if len(values) != 1 {
		return "", apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			name+" must be specified at most once",
			map[string]any{"field": name, "reason": "invalid_value"},
		)
	}
	return values[0], nil
}

func parseBoundedIntQueryParam(q map[string][]string, name string, defaultVal, minVal, maxVal int) (int, error) {
	val, present, err := parseStrictIntQueryParam(q, name)
	if err != nil {
		return 0, err
	}
	if !present {
		return defaultVal, nil
	}
	if val < minVal || val > maxVal {
		return 0, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			fmt.Sprintf("%s must be between %d and %d", name, minVal, maxVal),
			map[string]any{"field": name, "reason": "out_of_range"},
		)
	}
	return val, nil
}

func parseMinIntQueryParam(q map[string][]string, name string, defaultVal, minVal int) (int, error) {
	val, present, err := parseStrictIntQueryParam(q, name)
	if err != nil {
		return 0, err
	}
	if !present {
		return defaultVal, nil
	}
	if val < minVal {
		return 0, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			fmt.Sprintf("%s must be >= %d", name, minVal),
			map[string]any{"field": name, "reason": "out_of_range"},
		)
	}
	return val, nil
}

func parseStrictIntQueryParam(q map[string][]string, name string) (int, bool, error) {
	values, ok := q[name]
	if !ok {
		return 0, false, nil
	}
	if len(values) != 1 {
		return 0, false, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			name+" must be specified at most once",
			map[string]any{"field": name, "reason": "invalid_value"},
		)
	}
	raw := values[0]
	if raw == "" {
		return 0, false, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			name+" must be a valid integer",
			map[string]any{"field": name, "reason": "invalid_value"},
		)
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false, apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			name+" must be a valid integer",
			map[string]any{"field": name, "reason": "invalid_value"},
		)
	}
	return n, true, nil
}
