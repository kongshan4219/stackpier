package api_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

func TestM41CronFieldSeparator(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)
	srv := env.createServer(t, "Cron node", "127.0.0.1")
	postBody := func(spec string) string {
		return fmt.Sprintf(`{"server_id":%q,"slug":"cron-timer","name":"Cron Timer","type":"systemd_timer","spec":%s}`, srv.ID, spec)
	}
	const spaceSpec = `{"exec_start":"/bin/true","schedule_type":"cron","schedule":"30 3 * * *"}`
	const tabSpec = `{"exec_start":"/bin/true","schedule_type":"cron","schedule":"30\t3 * * *"}`

	assertTabRejected := func(t *testing.T, method, path, body string) {
		t.Helper()
		rec := doJSONRequest(t, env.handler, method, path, workloadAPIKey, body)
		details := decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		if details["field"] != "spec.schedule" {
			t.Fatalf("%s details.field = %v, want spec.schedule", method, details["field"])
		}
	}
	t.Run("POST_tab", func(t *testing.T) {
		assertTabRejected(t, http.MethodPost, workloadsURL, postBody(tabSpec))
	})
	t.Run("PATCH_tab", func(t *testing.T) {
		rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, postBody(spaceSpec))
		timer := decodeWorkloadData(t, rec, http.StatusCreated)
		assertTabRejected(t, http.MethodPatch, workloadsURL+"/"+timer.ID, `{"spec":`+tabSpec+`}`)
	})
}
