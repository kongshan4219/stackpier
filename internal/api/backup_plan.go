package api

import (
	"net/http"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
)

func RegisterBackupPlanRoutes(mux *http.ServeMux, c *backup.Controller) {
	const plans = "/api/v1/backup-plans"
	const batches = "/api/v1/backup-batches"
	send := func(w http.ResponseWriter, status int, data any, err error) {
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, status, data)
	}
	mux.HandleFunc("GET "+plans, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		enabled := q.Get("enabled")
		if enabled != "" && enabled != "true" && enabled != "false" {
			WriteError(w, invalidParameter("enabled"))
			return
		}
		list, err := c.Plans(r.Context(), enabled, q.Get("server_id"), q.Get("workload_id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteList(w, 200, list, len(list))
	})
	for pattern, status := range map[string]int{"POST " + plans: 201, "PUT " + plans + "/{id}": 200} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var p backup.Plan
			if err := DecodeJSON(w, r, &p); err != nil {
				WriteError(w, err)
				return
			}
			result, err := c.SavePlan(r.Context(), r.PathValue("id"), p)
			send(w, status, result, err)
		})
	}
	mux.HandleFunc("GET "+plans+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, err := c.Plan(r.Context(), r.PathValue("id"))
		send(w, 200, p, err)
	})
	mux.HandleFunc("GET "+batches, func(w http.ResponseWriter, r *http.Request) {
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
		filters := map[string]string{}
		for _, k := range []string{"plan_id", "workload_id", "server_id", "status"} {
			filters[k] = q.Get(k)
		}
		for _, k := range []string{"from", "to"} {
			if q.Get(k) != "" {
				v, e := time.Parse(time.RFC3339, q.Get(k))
				if e != nil {
					WriteError(w, invalidParameter(k))
					return
				}
				filters[k] = v.UTC().Format(time.RFC3339)
			}
		}
		list, n, err := c.Batches(r.Context(), filters, limit, offset)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteList(w, 200, list, n)
	})
	mux.HandleFunc("GET "+batches+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		b, err := c.Batch(r.Context(), r.PathValue("id"))
		send(w, 200, b, err)
	})
	for path, actions := range map[string][]string{
		plans:                     {"preview", "enable", "disable", "run", "delete"},
		batches:                   {"cancel", "retry-preview", "retry"},
		"/api/v1/workloads":       {"backup-preview", "backups"},
		"/api/v1/backup-attempts": {"reconcile", "resolve-preview", "resolve"},
	} {
		for _, action := range actions {
			mux.HandleFunc("POST "+path+"/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
				var a backup.Action
				if r.ContentLength != 0 {
					if err := DecodeJSON(w, r, &a); err != nil {
						WriteError(w, err)
						return
					}
				}
				ctx, id := r.Context(), r.PathValue("id")
				var data any
				var err error
				switch action {
				case "backup-preview", "backups":
					data, err = c.Single(ctx, id, action == "backup-preview", a)
				case "cancel":
					err = c.Cancel(ctx, id)
					data = map[string]string{"batch_id": id}
				case "retry-preview", "retry":
					data, err = c.RetryBatch(ctx, id, action == "retry-preview", a)
				case "reconcile", "resolve-preview", "resolve":
					data, err = c.AttemptAction(ctx, id, action, a)
				default:
					data, err = c.PlanAction(ctx, id, action, a)
				}
				status := 200
				switch action {
				case "run", "backups", "cancel", "retry", "reconcile":
					status = 202
				}
				send(w, status, data, err)
			})
		}
	}
}
