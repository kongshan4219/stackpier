package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// Run the dial command through the same shell/CLI recorder as the probe;
// only the HTTP stream is synthetic, never a connection to a Docker socket.
type endpointInventoryFake struct{ *boundPipeFake }

func (f endpointInventoryFake) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	r, err := f.Exec(ctx, target, cmd)
	if err != nil || r.ExitCode != 0 {
		return fmt.Errorf("fixture dial failed: %v, exit %d", err, r.ExitCode)
	}
	return f.boundPipeFake.ExecDuplex(ctx, target, cmd, exchange)
}

// Run the driver's probe and Docker commands in separate shells, as SSH does.
// The CLI stand-in records every Engine invocation, including the privilege probe.
func TestManagedDockerEndpoint(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	modelPath := regexp.MustCompile(regexp.QuoteMeta(StageDirPrefix) + `[^/']+/resolved\.json`)
	const defaultHost = "unix:///var/run/docker.sock"
	const rootless = "unix:///run/user/1001/docker.sock"
	const custom = "unix:///opt/engine's socket/docker.sock"
	const sudoHost = "unix:///run/privileged/docker.sock"
	cases := []struct {
		name, host, context, contextHost, want      string
		sudo, denyDirect, escalate, denySudoInspect bool
	}{
		{name: "ordinary default", contextHost: defaultHost, want: defaultHost},
		{name: "explicit host", host: custom, want: custom},
		{name: "active rootless context", contextHost: rootless, want: rootless},
		{name: "context overrides host", host: "tcp://foreign:2375", context: "rootless", contextHost: rootless, want: rootless},
		{name: "sudo fallback uses its own context", host: rootless, want: sudoHost, sudo: true, denyDirect: true},
		{name: "path escalation retains direct engine", host: custom, want: custom, sudo: true, escalate: true},
		{name: "reject TCP host", host: "tcp://foreign:2375"},
		{name: "reject SSH context", context: "other", contextHost: "ssh://foreign", host: rootless, sudo: true},
		{name: "reject relative socket", host: "unix://relative/socket"},
		{name: "unresolved context", context: "missing"},
		{name: "sudo cannot inspect context", context: "missing", sudo: true, denySudoInspect: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"id": "#!/bin/sh\necho 0\n",
				"sudo": `#!/bin/sh
[ "$1" = -n ] || exit 1
shift
unset DOCKER_HOST
export DOCKER_CONTEXT=sudo-context CONTEXT_HOST=unix:///run/privileged/docker.sock DOCKER_CONFIG=sudo-config CLIENT=sudo
exec "$@"`,
				"envfile": "DOCKER_HOST='tcp://workload'\nDOCKER_CONTEXT='workload'\nDOCKER_CONFIG='workload-config'\nHOME='workload-home'\n",
				"docker": `#!/bin/sh
if [ "$1 $2" = 'context inspect' ]; then
 if [ "$CLIENT" = sudo ] && [ "$DENY_SUDO_INSPECT" = yes ]; then
  echo 'sudo: user is not allowed to execute docker context inspect' >&2
  exit 1
 fi
 host=$CONTEXT_HOST
 if [ -z "${DOCKER_CONTEXT-}" ] && [ -n "${DOCKER_HOST-}" ]; then host=$DOCKER_HOST; fi
 [ -n "$host" ] || exit 1
 printf '%s\n' "$host"
 exit 0
fi
host=${DOCKER_HOST-}
[ -z "${DOCKER_CONTEXT-}" ] || host=$CONTEXT_HOST
config=${DOCKER_CONFIG:-${HOME-}/.docker}
while [ $# -gt 0 ]; do
 case "$1" in --host) host=$2;; --config) config=$2;; *) break;; esac
 shift 2
done
case "$*" in
 'compose version') op=version;; 'info --format {{.ID}}') op=info;; *' config --format json') op=config;; *' down --remove-orphans') op=down;;
 'system dial-stdio') op=dial;; 'compose '*logs*) op=logs;; 'container ls '*) op=containers;; 'network ls '*) op=networks;; 'volume ls '*) op=volumes;; *) op="unexpected: $*";;
esac
printf '%s|%s|%s|%s\n' "$CLIENT" "$host" "$config" "$op" >> calls
case "$op" in
 unexpected:*) exit 2;;
 info) [ "$CLIENT" = sudo ] || [ "$DENY_DIRECT" != yes ] || exit 1; echo fixture;;
 config) printf '%s\n' '{"services":{"web":{"image":"example"}}}';;
esac`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			stub := &stubPreflightExec{}
			stub.fn = func(command string) (remote.CommandResult, error) {
				host, context, contextHost := "tcp://changed", "changed", "ssh://changed"
				switch {
				case strings.Contains(command, "DOCKER_BIN="):
					host, context, contextHost = tc.host, tc.context, tc.contextHost
				case strings.Contains(command, "COMPOSE_FILE_EXISTS="):
					out := "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
					if tc.escalate && !strings.Contains(command, "sudo -n") {
						out += "ENV_READABLE=false\n"
					}
					return remote.CommandResult{Stdout: out}, nil
				case strings.Contains(command, "config --format json"):
					command = strings.ReplaceAll(command, "/opt/stackpier/workloads/demo/.env", "envfile")
					command = modelPath.ReplaceAllString(command, "resolved.json")
				case strings.Contains(command, "mkdir -m"), strings.Contains(command, "rm -rf"), strings.Contains(command, "/proc/self/mountinfo"):
					return remote.CommandResult{}, nil
				}
				cmd := exec.Command(sh, "-c", `export PATH="$PWD:$PATH"; `+command)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "CLIENT=user", "DOCKER_HOST="+host, "DOCKER_CONTEXT="+context, "CONTEXT_HOST="+contextHost, "DOCKER_CONFIG=user-config")
				if tc.denyDirect {
					cmd.Env = append(cmd.Env, "DENY_DIRECT=yes")
				}
				if tc.denySudoInspect {
					cmd.Env = append(cmd.Env, "DENY_SUDO_INSPECT=yes")
				}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if exit, ok := err.(*exec.ExitError); ok {
					return remote.CommandResult{ExitCode: exit.ExitCode(), Stderr: stderr.String()}, nil
				}
				return remote.CommandResult{Stdout: string(out), Stderr: stderr.String()}, err
			}
			pipe := &boundPipeFake{Executor: stub, replies: []string{wireReply(200, `{"ApiVersion":"1.48"}`), wireReply(200, `{"ID":"fixture"}`), wireReply(200, `[]`), wireReply(200, `{"Volumes":[],"Warnings":null}`), wireReply(200, `[]`), wireReply(200, `[]`)}}
			d := NewDockerComposeDriver(endpointInventoryFake{pipe}, nil)
			expected := tc.want
			if expected == "" {
				expected = defaultHost
			}
			ref := WorkloadRef{ComposeEngine: &ComposeEngine{Endpoint: expected, ID: "fixture"}, Target: remote.Target{Username: "root", UseSudo: tc.sudo}, ManagedRoot: "/opt/stackpier", Slug: "demo"}
			_, err := d.ReadLogs(t.Context(), ReadLogsRequest{WorkloadRef: ref})
			if tc.sudo {
				var ae *apperr.AppError
				if !errors.As(err, &ae) || ae.Code != apperr.CodeRemotePermissionDenied {
					t.Fatalf("legacy sudo request not rejected: %v", err)
				}
				return
			}
			if tc.want == "" {
				wantCode := apperr.CodeDockerUnavailable
				if tc.denySudoInspect {
					wantCode = apperr.CodeRemotePermissionDenied
				}
				var appErr *apperr.AppError
				if !errors.As(err, &appErr) || appErr.Code != wantCode {
					t.Errorf("got %v, want %s", err, wantCode)
				}
				if data, err := os.ReadFile(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
					t.Fatalf("unexpected engine calls: %s, %v", data, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			err = d.Remove(t.Context(), RemoveComposeRequest{ControlRequest: ControlRequest{WorkloadRef: ref}})
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			var dialAfterDown bool
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				fields := strings.Split(line, "|")
				if len(fields) != 4 {
					t.Fatalf("malformed CLI call %q", line)
				}
				client, host, config, op := fields[0], fields[1], fields[2], fields[3]
				if strings.HasPrefix(op, "unexpected:") {
					t.Errorf("unexpected Engine operation: %s", op)
				}
				wantHost := tc.want
				if tc.denyDirect && client == "user" && (op == "version" || op == "info") {
					wantHost = tc.host
				}
				if host != wantHost || config != client+"-config" {
					t.Errorf("%s: %s used %q and %q, want %q and %q", op, client, host, config, wantHost, client+"-config")
				}
				if tc.escalate && op == "down" && client != "sudo" {
					t.Error("down did not escalate")
				}
				if op == "dial" && seen["down"] {
					dialAfterDown = true
				}
				seen[op] = true
			}
			filter := "filters=" + url.QueryEscape(`{"label":["com.docker.compose.project=stackpier-demo"]}`)
			want := []string{"GET /version", "GET /v1.48/info", "GET /v1.48/containers/json?all=1", "GET /v1.48/volumes?filters=" + url.QueryEscape(`{"driver":["local"]}`), "GET /v1.48/containers/json?all=1&" + filter, "GET /v1.48/networks?" + filter}
			if !dialAfterDown || !slices.Equal(pipe.requests, want) {
				t.Errorf("unexpected post-down Engine inventory: dial=%t requests=%q", dialAfterDown, pipe.requests)
			}
			for _, op := range []string{"version", "info", "logs", "config", "down", "containers", "dial"} {
				if !seen[op] {
					t.Errorf("missing %s", op)
				}
			}
		})
	}
}
