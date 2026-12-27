package driver

import (
	"errors"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Remote executors may attach diagnostic text to a transport failure. Neither
// resolved config nor the managed environment belongs in a returned task error.
func TestComposePrivateReadErrors(t *testing.T) {
	const marker = "PRIVATE_READ_DIAGNOSTIC"
	for _, failAt := range []string{"config --format json", "cat --"} {
		t.Run(failAt, func(t *testing.T) {
			s := &stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, failAt) {
					return remote.CommandResult{}, errors.New(marker)
				}
				return remote.CommandResult{Stdout: `{"services":{"web":{}},"secrets":{"key":{"environment":"KEY"}}}`}, nil
			}}
			d := NewDockerComposeDriver(s, localUpload{})
			ns := ComposeNamespace{WorkloadDir: "/fixture", ComposePath: "/fixture/compose.yaml", EnvPath: "/fixture/.env"}
			_, err := d.effectiveConfig(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{}, ns, "/private/resolved.json")
			if err == nil || strings.Contains(err.Error(), marker) {
				t.Fatalf("private read error was not contained: %v", err)
			}
		})
	}
}
