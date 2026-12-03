package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const m41Restart = "[compose] docker compose restart: "
const m41Withheld = m41Restart + "unrecognized output withheld\n"
const m41Model = `{"services":{"web":{"image":"private-model-image"}},"secrets":{"token":{"environment":"REPLAY_KEY"}}}`
const m41Env = "REPLAY_KEY='private-external-env'\n"

// The modeled secret and replay environment are actually read by the driver;
// neither is registered with the task sink. An action can echo either one.
func m41RestartHost() *mockStreamRemote {
	return &mockStreamRemote{customComposeConfig: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
		var res remote.CommandResult
		switch {
		case isDockerProbeCmd(cmd):
			res = formatDockerProbeOutput(dockerProbeSpec{dockerBin: true, directCompose: true, directInfoOK: true})
			res.Stdout += "PRIVATE_PROBE=1\n"
		case isComposePathCheckCmd(cmd):
			res.Stdout = "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
		case strings.Contains(cmd, " config --format json"):
			res.Stdout = m41Model
		case strings.Contains(cmd, "docker info --format"):
			res.Stdout = testComposeEngine().ID
		case strings.Contains(cmd, "docker container ls -aq --no-trunc"):
			res.Stdout = strings.Repeat("a", 64)
		case strings.Contains(cmd, "docker container inspect"):
			res.Stdout = fmt.Sprintf(`{"ID":%q,"Project":"stackpier-web","Service":"web","OneOff":"False","Mounts":[],"VolumesFrom":null}`, strings.Repeat("a", 64))
		case strings.HasPrefix(cmd, "cat -- "):
			res.Stdout = m41Env
		case strings.Contains(cmd, "ps -a --format json"):
			res.Stdout = `[{"Service":"web","Name":"PRIVATE_PS","State":"running","Labels":"com.docker.compose.oneoff=False"}]`
		}
		return res, nil
	}}
}

func m41RestartWith(t *testing.T, exec remote.Executor, up remote.Uploader, out io.Writer) error {
	t.Helper()
	ref := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web", ComposeEngine: testComposeEngine()}
	_, err := driver.NewDockerComposeDriver(exec, up).Restart(t.Context(), driver.ControlRequest{WorkloadRef: ref, Output: out})
	return err
}

func m41IsRestart(cmd string) bool {
	return strings.HasSuffix(cmd, " restart") || strings.Contains(cmd, "docker container restart -- ")
}

// Keep asserting the entire output, apart from these two local stage messages.
func m41ActionRecords(text string) string {
	return strings.TrimSuffix(strings.TrimPrefix(text, "[compose] create staging directory\n"), "[compose] clean up staging directory\n")
}

type m41SplitHost struct {
	*mockStreamRemote
	split func(stdout, stderr io.Writer) (string, int, error)
}

func (h m41SplitHost) ExecStreamSplit(_ context.Context, _ remote.Target, cmd string, stdout, stderr io.Writer, _ int) (string, int, error) {
	return h.split(stdout, stderr)
}

func TestM41ComposeActionOutput(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("private filesystem steps/stream=%t", stream), func(t *testing.T) {
			host := m41RestartHost()
			base := host.execFn
			seen := map[string]int{}
			host.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				step := ""
				switch {
				case strings.Contains(cmd, "install -m 0644"):
					step = "publish compose configuration"
				case strings.Contains(cmd, "mkdir -m 0700 -- '/tmp/stackpier-stage-"):
					step = "create staging directory"
				case strings.Contains(cmd, "mkdir -p --"):
					step = "create workload directory"
				case strings.Contains(cmd, "rm -rf -- '/tmp/stackpier-stage-"):
					step = "clean up staging directory"
				case strings.Contains(cmd, "rmdir --") || strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/web'"):
					step = "remove workload directory"
				default:
					return base(ctx, target, cmd)
				}
				seen[step]++
				return remote.CommandResult{Stdout: "PRIVATE_STEP_OUT: " + step + "\n", Stderr: "PRIVATE_STEP_ERR: " + step + "\n"}, nil
			}
			var exec remote.Executor = host
			if !stream {
				exec = struct {
					remote.Executor
					remote.DuplexExecutor
				}{host, host}
			}
			drv := driver.NewDockerComposeDriver(exec, host)
			ref := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web", ComposeEngine: testComposeEngine()}
			var out bytes.Buffer
			if _, err := drv.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: "services: {}", Output: &out, PrepareVolumes: testEmptyVolumeJournal(t, true)}); err != nil {
				t.Fatal(err)
			}
			if err := drv.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref, Output: &out}}); err != nil {
				t.Fatal(err)
			}
			for _, step := range []string{"create staging directory", "create workload directory", "publish compose configuration", "clean up staging directory", "remove workload directory"} {
				if seen[step] == 0 {
					t.Fatalf("fixture missed %s", step)
				}
				if !strings.Contains(out.String(), "[compose] "+step+"\n") {
					t.Errorf("missing local step %s", step)
				}
			}
			if strings.Contains(out.String(), "PRIVATE_STEP_") {
				t.Error("unregistered filesystem command stdout/stderr reached task output")
			}
		})
	}
	t.Run("live fixed records only", func(t *testing.T) {
		host := m41RestartHost()
		out := task.NewOutputBuffer(0, "two-secret-halves")
		const first = m41Restart + "state=restarting count=1\n"
		const want = m41Withheld + first + m41Restart + "state=restarting count=2\n" + m41Restart + "state=started count=1\n"
		split := m41SplitHost{mockStreamRemote: host}
		split.split = func(dst, stderr io.Writer) (string, int, error) {
			if dst == nil || stderr == nil {
				t.Fatal("action has no progress observer")
			}
			io.WriteString(dst, " Container private-id Restar")
			if m41ActionRecords(out.Snapshot()) != "" {
				t.Error("published bytes before first complete record")
			}
			// This must NOT complete stdout's unfinished record, nor prevent its real completion.
			io.WriteString(stderr, "ted\n")
			io.WriteString(dst, "ting\r\n")
			if m41ActionRecords(out.Snapshot()) != m41Withheld+first {
				t.Error("complete progress record not visible before next write")
			}
			// Serialized stdout/stderr writes may interleave within a line. Neither
			// the ID, raw bytes, nor either half of a known secret may escape.
			for _, piece := range []string{
				"two-secret-", "other-pipe private-path\n", "halves\n",
				m41Model + "\n", m41Env,
				strings.Repeat("z", 70000), "Container overflow Started\n",
				strings.Repeat("bad line\n", 400),
				"Container private-id Restarting\nContainer private-id Started\n",
				"Container private-id Started", // no final delimiter
			} {
				io.WriteString(dst, piece)
			}
			return "private classification tail", 0, nil
		}
		// The old driver uses this merged path; reproduce precisely the same pipe ordering.
		host.streamFn = func(_ context.Context, _ remote.Target, cmd string, dst io.Writer, _ int) (string, int, error) {
			if m41IsRestart(cmd) {
				return split.split(dst, dst)
			}
			return "", 0, nil
		}
		if err := m41RestartWith(t, split, host, out); err != nil {
			t.Fatal(err)
		}
		if err := out.Flush(); err != nil {
			t.Fatal(err)
		}
		if m41ActionRecords(out.Snapshot()) != want {
			t.Errorf("want only fixed records including one withheld diagnostic; got %d bytes", len(out.Snapshot()))
		}
	})
	t.Run("merged-only stream cannot attest records", func(t *testing.T) {
		host := m41RestartHost()
		host.streamFn = func(_ context.Context, _ remote.Target, cmd string, dst io.Writer, _ int) (string, int, error) {
			if m41IsRestart(cmd) && dst != nil {
				for _, s := range []string{"Container x Restar", "ted\n", "Container y Started\n"} {
					io.WriteString(dst, s)
				}
			}
			return "", 0, nil
		}
		var out bytes.Buffer
		if err := m41RestartWith(t, host, host, &out); err != nil {
			t.Fatal(err)
		}
		if m41ActionRecords(out.String()) != m41Withheld {
			t.Fatal("claimed a state on unidentified merged bytes")
		}
	})
	t.Run("classification tail is private", func(t *testing.T) {
		host := m41RestartHost()
		host.streamFn = func(_ context.Context, _ remote.Target, cmd string, dst io.Writer, limit int) (string, int, error) {
			if !m41IsRestart(cmd) {
				return "", 0, nil
			}
			if limit <= 0 || limit > 512*1024 {
				t.Fatal("expected a bounded private tail")
			}
			// No records written to dst. Never replay or publish a fragment from the tail.
			return "private-fragment\npermission denied while trying to connect to the docker daemon socket", 1, nil
		}
		var out bytes.Buffer
		err := m41RestartWith(t, host, host, &out)
		assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
		if m41ActionRecords(out.String()) != "" {
			t.Error("published progress without a record on the public stream")
		}
	})
	t.Run("fallback keeps pipes separate", func(t *testing.T) {
		host := m41RestartHost()
		base := host.execFn
		host.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			if m41IsRestart(cmd) {
				return remote.CommandResult{Stdout: "Container private-id Restar", Stderr: "ting\nContainer hidden Restarted\n"}, nil
			}
			return base(ctx, target, cmd)
		}
		var out bytes.Buffer
		if err := m41RestartWith(t, struct{ remote.Executor }{host}, host, &out); err != nil {
			t.Fatal(err)
		}
		if m41ActionRecords(out.String()) != m41Withheld+m41Restart+"state=restarted count=1\n" {
			t.Error("joined unrelated pipes, lost stderr progress, or disclosed free text")
		}
	})
	for _, tc := range []struct {
		name   string
		cause  error
		status int
		code   string
	}{
		{"generic", errors.New("RAW_EXEC"), 500, apperr.CodeInternalError},
		{"app error", apperr.New(500, "RAW_EXEC", "RAW_EXEC", map[string]string{"raw": "RAW_EXEC"}), 500, apperr.CodeInternalError},
		{"auth", &remote.AuthError{Message: "RAW_EXEC"}, 502, apperr.CodeSSHAuthFailed},
		{"connect", &remote.ConnectError{Err: errors.New("RAW_EXEC")}, 502, apperr.CodeSSHConnectFailed},
		{"timeout", &remote.TimeoutError{Message: "RAW_EXEC"}, 504, apperr.CodeSSHTimeout},
		{"fingerprint", &remote.HostKeyMismatchError{ExpectedFingerprint: "RAW_EXEC", ObservedFingerprint: "RAW_EXEC"}, http.StatusConflict, apperr.CodeSSHHostKeyMismatch},
		{"deadline", fmt.Errorf("RAW_EXEC: %w", context.DeadlineExceeded), 504, apperr.CodeSSHTimeout},
		{"cancel", fmt.Errorf("RAW_EXEC: %w", context.Canceled), 0, ""},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("interrupt/%s/stream=%t", tc.name, stream), func(t *testing.T) {
				host := m41RestartHost()
				var exec remote.Executor = host
				const incomplete = "Container RAW_EXEC Restarted"
				const stderr = "Cannot connect to the Docker daemon: RAW_EXEC"
				if stream {
					host.streamFn = func(_ context.Context, _ remote.Target, cmd string, dst io.Writer, _ int) (string, int, error) {
						if !m41IsRestart(cmd) {
							return "", 0, nil
						}
						if dst != nil {
							io.WriteString(dst, incomplete)
						}
						return stderr, 1, tc.cause
					}
				} else {
					base := host.execFn
					host.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
						if m41IsRestart(cmd) {
							return remote.CommandResult{Stdout: incomplete, Stderr: stderr, ExitCode: 1}, tc.cause
						}
						return base(ctx, target, cmd)
					}
					exec = struct{ remote.Executor }{host}
				}
				var out bytes.Buffer
				err := m41RestartWith(t, exec, host, &out)
				if m41ActionRecords(out.String()) != m41Withheld {
					t.Error("interrupted/incomplete output must yield exactly one fixed diagnostic")
				}
				if tc.code == "" {
					if err != context.Canceled {
						t.Error("cancellation should be preserved without its unsafe wrapper")
					}
					return
				}
				app := assertAppErr(t, err, tc.status, tc.code)
				if strings.Contains(app.Error()+fmt.Sprint(app.Details), "RAW_EXEC") {
					t.Error("executor error exposed raw text/metadata")
				}
			})
		}
	}
}
