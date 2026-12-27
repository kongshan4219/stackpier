package driver

import (
	"errors"
	"net/http"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestComposePSParseErrorContract(t *testing.T) {
	for _, stdout := range []string{"[", `{"ExitCode":true}`} {
		s := &stubPreflightExec{fn: func(string) (remote.CommandResult, error) { return remote.CommandResult{Stdout: stdout}, nil }}
		_, err := NewDockerComposeDriver(s, nil).queryComposeState(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{}, "demo", nil)
		var app *apperr.AppError
		if !errors.As(err, &app) || app.Status != http.StatusInternalServerError || app.Code != apperr.CodeInternalError || app.Message != "failed to parse docker compose ps output" || app.Details != nil {
			t.Errorf("unexpected API error: %+v", err)
		}
	}
}
