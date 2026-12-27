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
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const composeBlogModelPrefix = "--project-directory '/opt/stackpier/workloads/blog' -p 'stackpier-blog' -f '/tmp/stackpier-stage-"

func testComposeEngine() *driver.ComposeEngine {
	return &driver.ComposeEngine{Endpoint: "unix:///run/test-engine.sock", ID: "fixture"}
}

func userTargetNoSudo() remote.Target {
	return remote.Target{
		ServerID: "srv-3",
		Host:     "10.0.0.30",
		Port:     22,
		Username: "root",
		AuthType: remote.AuthTypePrivateKey,
		Secret:   "TOP_SECRET_PRIVATE_KEY",
		UseSudo:  false,
	}
}

type dockerProbeSpec struct {
	uid              int
	capSudo          bool
	dockerBin        bool
	directCompose    bool
	directComposeErr string
	directInfoOK     bool
	directInfoErr    string
	sudoChecked      bool
	sudoCompose      bool
	sudoComposeErr   string
	sudoInfoOK       bool
	sudoInfoErr      string
}

func formatDockerProbeOutput(spec dockerProbeSpec) remote.CommandResult {
	var b strings.Builder
	fmt.Fprintf(&b, "UID=%d\n", spec.uid)
	fmt.Fprintf(&b, "CAP_SUDO=%t\n", spec.capSudo)
	fmt.Fprintf(&b, "DOCKER_BIN=%t\n", spec.dockerBin)
	b.WriteString("DIRECT_ENDPOINT=unix:///run/test-engine.sock\n")
	fmt.Fprintf(&b, "DIRECT_COMPOSE=%t\n", spec.directCompose)
	if !spec.directCompose && spec.directComposeErr != "" {
		fmt.Fprintf(&b, "DIRECT_COMPOSE_ERR=%s\n", spec.directComposeErr)
	}
	if spec.directInfoOK {
		b.WriteString("DIRECT_INFO=ok\nDIRECT_ENGINE=fixture\n")
	} else {
		b.WriteString("DIRECT_INFO=fail\n")
		if spec.directInfoErr != "" {
			fmt.Fprintf(&b, "DIRECT_INFO_ERR=%s\n", spec.directInfoErr)
		}
	}
	if spec.sudoChecked {
		b.WriteString("SUDO_ENDPOINT=unix:///run/test-engine.sock\n")
		fmt.Fprintf(&b, "SUDO_COMPOSE=%t\n", spec.sudoCompose)
		if !spec.sudoCompose && spec.sudoComposeErr != "" {
			fmt.Fprintf(&b, "SUDO_COMPOSE_ERR=%s\n", spec.sudoComposeErr)
		}
		if spec.sudoInfoOK {
			b.WriteString("SUDO_INFO=ok\nSUDO_ENGINE=fixture\n")
		} else {
			b.WriteString("SUDO_INFO=fail\n")
			if spec.sudoInfoErr != "" {
				fmt.Fprintf(&b, "SUDO_INFO_ERR=%s\n", spec.sudoInfoErr)
			}
		}
	}
	return remote.CommandResult{Stdout: b.String(), ExitCode: 0}
}

func isDockerProbeCmd(cmd string) bool {
	return strings.Contains(cmd, "probe_client DIRECT")
}

func isComposePathCheckCmd(cmd string) bool {
	return strings.Contains(cmd, "check_dir") && strings.Contains(cmd, "COMPOSE_FILE_EXISTS=")
}

func TestRenderComposeEnvFileDockerCompose(t *testing.T) {
	t.Run("nil and empty map", func(t *testing.T) {
		for _, env := range []map[string]string{nil, {}} {
			got, err := driver.RenderComposeEnvFile(env)
			if err != nil {
				t.Fatalf("RenderComposeEnvFile(%#v) unexpected error: %v", env, err)
			}
			if got != "# Managed by StackPier\n" {
				t.Fatalf("got %q, want header only", got)
			}
		}
	})

	t.Run("literal dollar in single quotes, apostrophe switched to double quotes, deterministic key order", func(t *testing.T) {
		got, err := driver.RenderComposeEnvFile(map[string]string{
			"Z_PLAIN":    "plain value",
			"A_SECRET":   "$SECRET",
			"B_BCRYPT":   "$2a$10$abc",
			"C_APOS":     `it's$1`,
			"D_COMPLEX":  `a'b"c\d$e`,
			"E_BACKSLSH": `C:\path\to\dir`,
			"F_PAIR":     `tail\\`, "G_SINGLE": `tail\`,
		})
		if err != nil {
			t.Fatalf("RenderComposeEnvFile unexpected error: %v", err)
		}
		want := strings.Join([]string{
			"# Managed by StackPier",
			`A_SECRET='$SECRET'`,
			`B_BCRYPT='$2a$10$abc'`,
			`C_APOS="it's\$1"`,
			`D_COMPLEX="a'b\"c\\d\$e"`,
			`E_BACKSLSH='C:\path\to\dir'`,
			`F_PAIR='tail\\'`, `G_SINGLE="tail\\"`,
			`Z_PLAIN='plain value'`,
		}, "\n") + "\n"
		if got != want {
			t.Fatalf("RenderComposeEnvFile mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("invalid keys and control chars return 400 VALIDATION_ERROR", func(t *testing.T) {
		badEnvs := []map[string]string{
			{"": "v"},
			{"9BAD": "v"},
			{"BAD-KEY": "v"},
			{"BAD.KEY": "v"},
			{"BAD KEY": "v"},
			{"OK": "line1\nline2"},
			{"OK": "line1\rline2"},
			{"OK": "line1\r\nline2"},
			{"OK": "has\x00nul"},
		}
		for _, env := range badEnvs {
			_, err := driver.RenderComposeEnvFile(env)
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}
	})
}

func TestParseComposePSJSON(t *testing.T) {
	t.Run("empty and empty array", func(t *testing.T) {
		for _, in := range []string{"", "   \n\t  ", "[]", "  [  ]  \n"} {
			got, err := driver.ParseComposePSJSON(in)
			if err != nil {
				t.Fatalf("ParseComposePSJSON(%q) unexpected error: %v", in, err)
			}
			if got != driver.ObservedStateStopped {
				t.Fatalf("ParseComposePSJSON(%q) = %q, want %q", in, got, driver.ObservedStateStopped)
			}
		}
	})

	t.Run("JSON array format", func(t *testing.T) {
		cases := []struct {
			name string
			in   string
			want string
		}{
			{
				name: "all running",
				in: `[
					{"ID":"1","Service":"web","State":"running","ExitCode":0},
					{"ID":"2","Service":"db","State":"Running","ExitCode":0}
				]`,
				want: driver.ObservedStateRunning,
			},
			{
				name: "all exited zero",
				in: `[
					{"ID":"1","Service":"web","State":"exited","ExitCode":0},
					{"ID":"2","Service":"db","State":"exited","ExitCode":0}
				]`,
				want: driver.ObservedStateStopped,
			},
			{
				name: "all stopped and created",
				in: `[
					{"ID":"1","Service":"web","State":"stopped","ExitCode":0},
					{"ID":"2","Service":"db","State":"created","ExitCode":0}
				]`,
				want: driver.ObservedStateStopped,
			},
			{
				name: "mix of exited zero and created",
				in: `[
					{"ID":"1","Service":"web","State":"exited","ExitCode":0},
					{"ID":"2","Service":"db","State":"created","ExitCode":0}
				]`,
				want: driver.ObservedStateStopped,
			},
			{
				name: "exited non-zero",
				in: `[
					{"ID":"1","Service":"web","State":"running","ExitCode":0},
					{"ID":"2","Service":"worker","State":"exited","ExitCode":1}
				]`,
				want: driver.ObservedStateFailed,
			},
			{
				name: "exited 137 single container",
				in:   `[{"ID":"1","Service":"web","State":"exited","ExitCode":137}]`,
				want: driver.ObservedStateFailed,
			},
			{
				name: "dead container",
				in:   `[{"ID":"1","Service":"web","State":"dead","ExitCode":0}]`,
				want: driver.ObservedStateFailed,
			},
			{
				name: "restarting container",
				in: `[
					{"ID":"1","Service":"web","State":"running","ExitCode":0},
					{"ID":"2","Service":"db","State":"restarting","ExitCode":0}
				]`,
				want: driver.ObservedStateFailed,
			},
			{
				name: "partial running and partial exited zero",
				in: `[
					{"ID":"1","Service":"web","State":"running","ExitCode":0},
					{"ID":"2","Service":"db","State":"exited","ExitCode":0}
				]`,
				want: driver.ObservedStateFailed,
			},
			{
				name: "partial running and partial created",
				in: `[
					{"ID":"1","Service":"web","State":"running","ExitCode":0},
					{"ID":"2","Service":"db","State":"created","ExitCode":0}
				]`,
				want: driver.ObservedStateFailed,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := driver.ParseComposePSJSON(tc.in)
				if err != nil {
					t.Fatalf("ParseComposePSJSON(%s) unexpected error: %v", tc.name, err)
				}
				if got != tc.want {
					t.Fatalf("ParseComposePSJSON(%s) = %q, want %q", tc.name, got, tc.want)
				}
			})
		}
	})

	t.Run("NDJSON format (Compose v2.21+)", func(t *testing.T) {
		cases := []struct {
			name string
			in   string
			want string
		}{
			{
				name: "all running",
				in: "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"running\",\"ExitCode\":0}\n" +
					"{\"ID\":\"2\",\"Service\":\"db\",\"State\":\"running\",\"ExitCode\":0}\n",
				want: driver.ObservedStateRunning,
			},
			{
				name: "single running",
				in:   "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"running\",\"ExitCode\":0}\n",
				want: driver.ObservedStateRunning,
			},
			{
				name: "all exited zero and stopped",
				in: "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"exited\",\"ExitCode\":0}\n" +
					"{\"ID\":\"2\",\"Service\":\"db\",\"State\":\"stopped\",\"ExitCode\":0}\n",
				want: driver.ObservedStateStopped,
			},
			{
				name: "contains exited non-zero",
				in: "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"running\",\"ExitCode\":0}\n" +
					"{\"ID\":\"2\",\"Service\":\"worker\",\"State\":\"exited\",\"ExitCode\":2}\n",
				want: driver.ObservedStateFailed,
			},
			{
				name: "contains restarting",
				in: "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"restarting\",\"ExitCode\":0}\n" +
					"{\"ID\":\"2\",\"Service\":\"db\",\"State\":\"running\",\"ExitCode\":0}\n",
				want: driver.ObservedStateFailed,
			},
			{
				name: "contains dead",
				in:   "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"dead\",\"ExitCode\":0}\n",
				want: driver.ObservedStateFailed,
			},
			{
				name: "partial running and exited zero",
				in: "{\"ID\":\"1\",\"Service\":\"web\",\"State\":\"running\",\"ExitCode\":0}\n" +
					"{\"ID\":\"2\",\"Service\":\"db\",\"State\":\"exited\",\"ExitCode\":0}\n",
				want: driver.ObservedStateFailed,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := driver.ParseComposePSJSON(tc.in)
				if err != nil {
					t.Fatalf("ParseComposePSJSON(%s) unexpected error: %v", tc.name, err)
				}
				if got != tc.want {
					t.Fatalf("ParseComposePSJSON(%s) = %q, want %q", tc.name, got, tc.want)
				}
			})
		}
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		badInputs := []string{
			"not json at all",
			"{broken",
			`[{"State":"running"}`,
			`null`,
			`123`,
			`"running"`,
			`[null]`,
			`[1, 2]`,
			`[{"State":"running"}] trailing`,
			"{\"State\":\"running\"}\nnot-json",
			"{\"State\":\"running\"}\nnull",
			`{"State":123}`, `{}`, `[{"State":null}]`,
		}
		for _, in := range badInputs {
			got, err := driver.ParseComposePSJSON(in)
			if err == nil {
				t.Fatalf("ParseComposePSJSON(%q) = %q, nil; want error", in, got)
			}
		}
	})
}

func TestDockerComposeNamespaceIsolation(t *testing.T) {
	ctx := context.Background()
	badRefs := []struct {
		name string
		ref  driver.WorkloadRef
	}{
		{
			name: "non-stackpier project name",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog", ProjectName: "blog"},
		},
		{
			name: "1panel project name",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog", ProjectName: "1panel-blog"},
		},
		{
			name: "mismatched stackpier project name",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog", ProjectName: "stackpier-other"},
		},
		{
			name: "escaped workload dir",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog", WorkloadDir: "/opt/stackpier/workloads/../etc"},
		},
		{
			name: "foreign workload dir",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog", WorkloadDir: "/var/lib/docker"},
		},
		{
			name: "forbidden managed_root",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/etc", Slug: "blog"},
		},
		{
			name: "invalid slug",
			ref:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "Bad_Slug"},
		},
	}

	for _, tc := range badRefs {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{customCheck: true}
			drv := driver.NewDockerComposeDriver(rm, nil)

			_, err := drv.Deploy(ctx, driver.DeployComposeRequest{
				WorkloadRef: tc.ref,
				ComposeYAML: "services:\n  web:\n    image: nginx:alpine\n",
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.Start(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.Stop(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.Restart(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.SyncStatus(ctx, driver.SyncStatusRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.ReadLogs(ctx, driver.ReadLogsRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			err = drv.Remove(ctx, driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: tc.ref}})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			if rm.totalRemoteCalls() != 0 {
				t.Fatalf("expected 0 remote calls on invalid namespace, got %d", rm.totalRemoteCalls())
			}
		})
	}
}

func TestDockerComposeProbeAndPrivileges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target remote.Target
		probe  dockerProbeSpec
		code   string
	}{
		{"missing compose", rootTarget(), dockerProbeSpec{uid: 0, dockerBin: true, directCompose: false}, apperr.CodeDockerUnavailable},
		{"missing docker", rootTarget(), dockerProbeSpec{uid: 0, dockerBin: false}, apperr.CodeDockerUnavailable},
		{"daemon unavailable", rootTarget(), dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true}, apperr.CodeDockerUnavailable},
		{"daemon permission denied", rootTarget(), dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoErr: "permission denied while trying to connect to the docker daemon socket"}, apperr.CodeRemotePermissionDenied},
		{"UID not zero", rootTarget(), dockerProbeSpec{uid: 1000, dockerBin: true, directCompose: true, directInfoOK: true}, apperr.CodeRemotePermissionDenied},
		{"ordinary SSH user with docker access", remote.Target{Username: "deploy"}, dockerProbeSpec{}, apperr.CodeRemotePermissionDenied},
		{"ordinary SSH user even with sudo", remote.Target{Username: "deploy", UseSudo: true}, dockerProbeSpec{}, apperr.CodeRemotePermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mockStreamRemote{execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if !isDockerProbeCmd(cmd) || strings.Contains(cmd, "sudo -n") {
					t.Fatalf("unexpected command: %s", cmd)
				}
				return formatDockerProbeOutput(tc.probe), nil
			}}
			d := driver.NewDockerComposeDriver(f, nil)
			_, err := d.ReadLogs(t.Context(), driver.ReadLogsRequest{WorkloadRef: driver.WorkloadRef{Target: tc.target, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}})
			var ae *apperr.AppError
			if !errors.As(err, &ae) || ae.Code != tc.code {
				t.Fatalf("got %v, want %s", err, tc.code)
			}
			if tc.target.Username != "root" && f.totalRemoteCalls() != 0 {
				t.Fatal("non-root reached remote")
			}
		})
	}
}

func TestDockerComposeDeploy(t *testing.T) {
	ctx := context.Background()
	sampleYAML := "services:\n  web:\n    image: nginx:alpine\n"

	rootProbeOK := func() remote.CommandResult {
		return formatDockerProbeOutput(dockerProbeSpec{
			uid:           0,
			capSudo:       true,
			dockerBin:     true,
			directCompose: true,
			directInfoOK:  true,
		})
	}

	t.Run("deploy running without pull writes 0644 compose.yaml and 0600 .env and checks ps -a", func(t *testing.T) {
		var out bytes.Buffer
		beforeMutationCalled := false
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return rootProbeOK(), nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "ps -a --format json") {
					return remote.CommandResult{
						Stdout: "{\"Labels\":\"com.docker.compose.oneoff=False\",\"Service\":\"web\",\"State\":\"running\",\"ExitCode\":0}\n",
					}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		res, err := drv.Deploy(ctx, driver.DeployComposeRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(),
				Target:      rootTarget(),
				ManagedRoot: "/opt/stackpier/",
				Slug:        "blog",
			},
			PrepareVolumes: testEmptyVolumeJournal(t, true),
			BeforeMutation: func() error {
				beforeMutationCalled = true
				if rm.uploadCalls != 0 || rm.streamCalls != 0 {
					return errors.New("mutation occurred before BeforeMutation hook")
				}
				return nil
			},
			TaskID:       "tsk-deploy-1",
			DesiredState: driver.DesiredStateRunning,
			ComposeYAML:  sampleYAML,
			PullBeforeUp: false,
			Env: map[string]string{
				"APP_SECRET": "$2a$10$supersecret",
				"QUOTE_VAL":  `it's$1`,
			},
			Output: &out,
		})
		if err != nil {
			t.Fatalf("Deploy failed: %v", err)
		}
		if !beforeMutationCalled {
			t.Fatal("BeforeMutation was not called")
		}
		if res.ObservedState != driver.ObservedStateRunning {
			t.Fatalf("ObservedState = %q, want running", res.ObservedState)
		}
		if res.Namespace.ManagedRoot != "/opt/stackpier" ||
			res.Namespace.Slug != "blog" ||
			res.Namespace.WorkloadDir != "/opt/stackpier/workloads/blog" {
			t.Fatalf("unexpected DeployResult.Namespace: %+v", res.Namespace)
		}

		// Verify uploaded files.
		upYAML, ok := rm.uploadedBySuffix("/compose.yaml")
		if !ok || string(upYAML.Content) != sampleYAML {
			t.Fatalf("uploaded compose.yaml = %q (ok=%v), want %q", string(upYAML.Content), ok, sampleYAML)
		}
		upEnv, ok := rm.uploadedBySuffix("/env")
		if !ok {
			t.Fatal("expected .env upload")
		}
		wantEnv := "# Managed by StackPier\nAPP_SECRET='$2a$10$supersecret'\nQUOTE_VAL=\"it's\\$1\"\n"
		if string(upEnv.Content) != wantEnv {
			t.Fatalf("uploaded .env =\n%s\nwant:\n%s", string(upEnv.Content), wantEnv)
		}

		wantPrefix := composeBlogModelPrefix
		var sawInstallCompose, sawInstallEnv, sawUp, sawPS, sawStageCleanup bool
		for _, c := range rm.snapshotCmds() {
			// SEC-04: env values must never appear on any shell command line.
			if strings.Contains(c.Cmd, "supersecret") || strings.Contains(c.Cmd, "it's") {
				t.Fatalf("SEC-04 violation: env secret leaked into command line: %s", c.Cmd)
			}
			if strings.Contains(c.Cmd, "install -m 0644") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/blog/compose.yaml") {
				sawInstallCompose = true
			}
			if strings.Contains(c.Cmd, "install -m 0600") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/blog/.env") {
				sawInstallEnv = true
			}
			if strings.Contains(c.Cmd, "docker compose") && strings.Contains(c.Cmd, " pull") {
				t.Fatalf("unexpected pull when PullBeforeUp=false: %s", c.Cmd)
			}
			if strings.Contains(c.Cmd, "docker compose") && strings.Contains(c.Cmd, "up -d --remove-orphans --no-build") {
				if !strings.Contains(c.Cmd, wantPrefix) {
					t.Fatalf("up command missing canonical compose flags %q: %s", wantPrefix, c.Cmd)
				}
				sawUp = true
			}
			if strings.Contains(c.Cmd, "docker compose -p 'stackpier-blog' ps -a --format json") {
				sawPS = true
			}
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-tsk-deploy-1-") {
				sawStageCleanup = true
			}
		}
		if !sawInstallCompose || !sawInstallEnv || !sawUp || !sawPS || !sawStageCleanup {
			t.Fatalf("missing deploy steps: installCompose=%v installEnv=%v up=%v ps=%v cleanup=%v",
				sawInstallCompose, sawInstallEnv, sawUp, sawPS, sawStageCleanup)
		}
	})

	t.Run("deploy with pull_before_up=true executes pull before up", func(t *testing.T) {
		var order []string
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return rootProbeOK(), nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "docker compose") {
					switch {
					case strings.Contains(cmd, " pull"):
						order = append(order, "pull")
					case strings.Contains(cmd, " up -d --remove-orphans --no-build"):
						order = append(order, "up")
					case strings.Contains(cmd, " ps -a --format json"):
						order = append(order, "ps")
						return remote.CommandResult{Stdout: `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","ExitCode":0}]`}, nil
					}
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		_, err := drv.Deploy(ctx, driver.DeployComposeRequest{
			WorkloadRef:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			DesiredState: driver.DesiredStateRunning,
			ComposeYAML:  sampleYAML,
			PullBeforeUp: true,

			PrepareVolumes: testEmptyVolumeJournal(t, true),
		})
		if err != nil {
			t.Fatalf("Deploy failed: %v", err)
		}
		if strings.Join(order, ",") != "pull,up,ps" {
			t.Fatalf("compose command order = %v, want [pull up ps]", order)
		}
		wantPrefix := composeBlogModelPrefix
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, " pull") && !strings.Contains(c.Cmd, wantPrefix) {
				t.Fatalf("pull command missing canonical compose flags: %s", c.Cmd)
			}
		}
	})

	t.Run("deploy with desired_state=stopped executes up --no-start --remove-orphans --no-build then stop then ps -a", func(t *testing.T) {
		var order []string
		wantPrefix := composeBlogModelPrefix
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return rootProbeOK(), nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "docker compose") {
					switch {
					case strings.Contains(cmd, " up --no-start --remove-orphans --no-build"):
						if !strings.Contains(cmd, wantPrefix) {
							t.Errorf("up --no-start missing canonical flags: %s", cmd)
						}
						order = append(order, "up-no-start")
					case strings.Contains(cmd, " stop"):
						if !strings.Contains(cmd, wantPrefix) {
							t.Errorf("stop missing canonical flags: %s", cmd)
						}
						order = append(order, "stop")
					case strings.Contains(cmd, " ps -a --format json"):
						order = append(order, "ps")
						return remote.CommandResult{Stdout: `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"created","ExitCode":0}]`}, nil
					}
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		res, err := drv.Deploy(ctx, driver.DeployComposeRequest{
			WorkloadRef:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			DesiredState: driver.DesiredStateStopped,
			ComposeYAML:  sampleYAML,

			PrepareVolumes: testEmptyVolumeJournal(t, true),
		})
		if err != nil {
			t.Fatalf("Deploy stopped failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateStopped {
			t.Fatalf("ObservedState = %q, want stopped", res.ObservedState)
		}
		if strings.Join(order, ",") != "up-no-start,stop,ps" {
			t.Fatalf("compose command order = %v, want [up-no-start stop ps]", order)
		}
	})

	t.Run("deploy fails when observed state mismatches desired state and cleans stage dir", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return rootProbeOK(), nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "ps -a --format json") {
					return remote.CommandResult{Stdout: `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"exited","ExitCode":1}]`}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		_, err := drv.Deploy(ctx, driver.DeployComposeRequest{
			WorkloadRef:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			TaskID:       "tsk-mismatch",
			DesiredState: driver.DesiredStateRunning,
			ComposeYAML:  sampleYAML,

			PrepareVolumes: testEmptyVolumeJournal(t, false),
		})
		assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
		cleaned := false
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-tsk-mismatch-") {
				cleaned = true
			}
		}
		if !cleaned {
			t.Fatal("expected staging directory cleanup on observed state mismatch")
		}
	})

	t.Run("deploy validation errors perform zero remote calls", func(t *testing.T) {
		rm := &mockStreamRemote{customCheck: true}
		drv := driver.NewDockerComposeDriver(rm, nil)
		baseRef := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"}

		badReqs := []driver.DeployComposeRequest{
			{WorkloadRef: baseRef, ComposeYAML: "   \n  "},
			{WorkloadRef: baseRef, ComposeYAML: "services:\n  web:\x00\n"},
			{WorkloadRef: baseRef, ComposeYAML: sampleYAML, DesiredState: "enabled"},
			{WorkloadRef: baseRef, ComposeYAML: sampleYAML, TaskID: "../bad"},
			{WorkloadRef: baseRef, ComposeYAML: sampleYAML, Env: map[string]string{"BAD-KEY": "1"}},
		}
		for i, req := range badReqs {
			_, err := drv.Deploy(ctx, req)
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			if rm.totalRemoteCalls() != 0 {
				t.Fatalf("case %d performed %d remote calls, want 0", i, rm.totalRemoteCalls())
			}
		}
	})
}

func TestDockerComposeControl(t *testing.T) {
	ctx := context.Background()
	wantPrefix := composeBlogModelPrefix

	actions := []struct {
		name      string
		subcmd    string
		psOutput  string
		wantState string
		invoke    func(*driver.DockerComposeDriver, driver.ControlRequest) (string, error)
	}{
		{
			name:      "Start",
			subcmd:    " start",
			psOutput:  `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","ExitCode":0}]`,
			wantState: driver.ObservedStateRunning,
			invoke:    func(d *driver.DockerComposeDriver, r driver.ControlRequest) (string, error) { return d.Start(ctx, r) },
		},
		{
			name:      "Stop",
			subcmd:    " stop",
			psOutput:  `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"exited","ExitCode":0}]`,
			wantState: driver.ObservedStateStopped,
			invoke:    func(d *driver.DockerComposeDriver, r driver.ControlRequest) (string, error) { return d.Stop(ctx, r) },
		},
		{
			name:      "Restart",
			subcmd:    " restart",
			psOutput:  `{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","ExitCode":0}` + "\n",
			wantState: driver.ObservedStateRunning,
			invoke:    func(d *driver.DockerComposeDriver, r driver.ControlRequest) (string, error) { return d.Restart(ctx, r) },
		},
	}

	for _, tc := range actions {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{
				customCheck: true,
				execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					if isDockerProbeCmd(cmd) {
						return formatDockerProbeOutput(dockerProbeSpec{
							uid:           0,
							capSudo:       true,
							dockerBin:     true,
							directCompose: true,
							directInfoOK:  true,
						}), nil
					}
					if isComposePathCheckCmd(cmd) {
						return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"}, nil
					}
					if strings.Contains(cmd, "ps -a --format json") {
						return remote.CommandResult{Stdout: tc.psOutput}, nil
					}
					return remote.CommandResult{ExitCode: 0}, nil
				},
			}
			drv := driver.NewDockerComposeDriver(rm, nil)
			state, err := tc.invoke(drv, driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			})
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if state != tc.wantState {
				t.Fatalf("%s state = %q, want %q", tc.name, state, tc.wantState)
			}
			var sawAction, sawPS bool
			for _, c := range rm.snapshotCmds() {
				if strings.Contains(c.Cmd, "docker compose") && strings.HasSuffix(c.Cmd, tc.subcmd) {
					if !strings.Contains(c.Cmd, wantPrefix) {
						t.Fatalf("%s command missing canonical flags: %s", tc.name, c.Cmd)
					}
					sawAction = true
				}
				if strings.Contains(c.Cmd, "docker compose -p 'stackpier-blog' ps -a --format json") {
					sawPS = true
				}
			}
			if !sawAction || !sawPS {
				t.Fatalf("%s missing cmds: sawAction=%v sawPS=%v", tc.name, sawAction, sawPS)
			}
		})
	}
}

func TestDockerComposeReadLogs(t *testing.T) {
	ctx := context.Background()
	probeOK := formatDockerProbeOutput(dockerProbeSpec{
		uid:           0,
		capSudo:       true,
		dockerBin:     true,
		directCompose: true,
		directInfoOK:  true,
		directInfoErr: "permission denied while trying to connect to the Docker daemon socket",
		sudoChecked:   true,
		sudoCompose:   true,
		sudoInfoOK:    true,
	})

	t.Run("stream executor uses --tail --no-color and truncates tail to maxBytes", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeOK, nil
				}
				return remote.CommandResult{}, nil
			},
			streamFn: func(_ context.Context, _ remote.Target, cmd string, _ io.Writer, maxBytes int) (string, int, error) {
				wantCmd := "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' docker compose -p 'stackpier-blog' logs --tail 50 --no-color"
				if cmd != wantCmd {
					t.Errorf("logs cmd = %q, want %q", cmd, wantCmd)
				}
				if maxBytes != 10 {
					t.Errorf("maxBytes = %d, want 10", maxBytes)
				}
				return "0123456789ABCDEF", 0, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		got, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			Lines:       50,
			MaxBytes:    10,
		})
		if err != nil {
			t.Fatalf("ReadLogs failed: %v", err)
		}
		if got != "6789ABCDEF" {
			t.Fatalf("ReadLogs = %q, want %q", got, "6789ABCDEF")
		}
	})

	t.Run("plain executor fallback uses default 200 lines and truncates tail", func(t *testing.T) {
		rm := &execOnlyRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return formatDockerProbeOutput(dockerProbeSpec{
						uid:           0,
						capSudo:       false,
						dockerBin:     true,
						directCompose: true,
						directInfoOK:  true,
					}), nil
				}
				wantCmd := "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' docker compose -p 'stackpier-blog' logs --tail 200 --no-color"
				if cmd != wantCmd {
					t.Errorf("logs cmd = %q, want %q", cmd, wantCmd)
				}
				return remote.CommandResult{Stdout: "HEAD-log-TAIL"}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		got, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: userTargetNoSudo(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			MaxBytes:    8,
		})
		if err != nil {
			t.Fatalf("ReadLogs failed: %v", err)
		}
		if got != "log-TAIL" {
			t.Fatalf("ReadLogs = %q, want %q", got, "log-TAIL")
		}
	})

	t.Run("invalid lines or maxBytes rejected with zero remote calls", func(t *testing.T) {
		rm := &mockStreamRemote{customCheck: true}
		drv := driver.NewDockerComposeDriver(rm, nil)
		ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"}

		for _, req := range []driver.ReadLogsRequest{
			{WorkloadRef: ref, Lines: -1},
			{WorkloadRef: ref, Lines: driver.MaxLogLines + 1},
			{WorkloadRef: ref, MaxBytes: -5},
		} {
			_, err := drv.ReadLogs(ctx, req)
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}
		if rm.totalRemoteCalls() != 0 {
			t.Fatalf("expected 0 remote calls, got %d", rm.totalRemoteCalls())
		}
	})
}

func TestDockerComposeSyncStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("queries directly by -p stackpier-<slug> ps -a --format json without depending on compose.yaml", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return formatDockerProbeOutput(dockerProbeSpec{
						uid:           0,
						capSudo:       false,
						dockerBin:     true,
						directCompose: true,
						directInfoOK:  true,
					}), nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				wantCmd := "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' docker compose -p 'stackpier-blog' ps -a --format json"
				if cmd != wantCmd {
					t.Fatalf("SyncStatus cmd = %q, want %q", cmd, wantCmd)
				}
				return remote.CommandResult{
					Stdout: "{\"Labels\":\"com.docker.compose.oneoff=False\",\"Service\":\"web\",\"State\":\"running\",\"ExitCode\":0}\n{\"Labels\":\"com.docker.compose.oneoff=False\",\"Service\":\"db\",\"State\":\"exited\",\"ExitCode\":0}\n",
				}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		state, err := drv.SyncStatus(ctx, driver.SyncStatusRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: userTargetNoSudo(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
		})
		if err != nil {
			t.Fatalf("SyncStatus failed: %v", err)
		}
		if state != driver.ObservedStateFailed {
			t.Fatalf("SyncStatus = %q, want failed (partial running + exited(0))", state)
		}
	})

	t.Run("invalid JSON from remote returns error", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return formatDockerProbeOutput(dockerProbeSpec{
						uid:           0,
						capSudo:       true,
						dockerBin:     true,
						directCompose: true,
						directInfoOK:  true,
					}), nil
				}
				return remote.CommandResult{Stdout: "not-json"}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		_, err := drv.SyncStatus(ctx, driver.SyncStatusRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
		})
		if err == nil {
			t.Fatal("expected error for invalid JSON from ps -a --format json")
		}
	})
}

func TestDockerComposeRemove(t *testing.T) {
	ctx := context.Background()
	probeRoot := formatDockerProbeOutput(dockerProbeSpec{
		uid:           0,
		capSudo:       true,
		dockerBin:     true,
		directCompose: true,
		directInfoOK:  true,
	})

	t.Run("PurgeVolumes=false removes a legacy build-only project without -v", func(t *testing.T) {
		rm := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, " config --format json") {
					return remote.CommandResult{Stdout: `{"services":{"web":{"build":{"context":"/legacy"}}}}`}, nil
				}
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		err := drv.Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			},
			PurgeVolumes: false,
		})
		if err != nil {
			t.Fatalf("Remove failed: %v", err)
		}

		var sawDown, sawRmDir bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "docker compose") && strings.Contains(c.Cmd, " down") {
				if strings.Contains(c.Cmd, " down -v") || strings.Contains(c.Cmd, "--volumes") {
					t.Fatalf("PurgeVolumes=false MUST NOT pass -v/--volumes: %s", c.Cmd)
				}
				if !strings.Contains(c.Cmd, "-p 'stackpier-blog'") {
					t.Fatalf("down missing managed project flag: %s", c.Cmd)
				}
				sawDown = true
			}
			if c.Cmd == "LC_ALL=C rm -rf -- '/opt/stackpier/workloads/blog'" {
				sawRmDir = true
			}
		}
		if !sawDown || !sawRmDir {
			t.Fatalf("missing remove steps: sawDown=%v sawRmDir=%v", sawDown, sawRmDir)
		}
	})

	t.Run("PurgeVolumes=true is rejected without remote access", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		err := drv.Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			},
			PurgeVolumes: true,
		})
		if calls := rm.totalRemoteCalls(); calls != 0 {
			t.Errorf("unsupported purge made %d remote calls", calls)
		}
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["field"] != "purge_volumes" || details["reason"] != "unsupported" {
			t.Fatalf("expected rejection of unverified purge, got %v", details)
		}
	})

	t.Run("missing compose.yaml falls back to project down without deleting unverified volumes", func(t *testing.T) {
		for _, purge := range []bool{false, true} {
			name := "keep_volumes"
			wantDown := "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' COMPOSE_REMOVE_ORPHANS=false docker compose -p 'stackpier-blog' down"
			if purge {
				name = "purge_volumes"
			}
			t.Run(name, func(t *testing.T) {
				rm := &mockStreamRemote{
					customCheck: true,
					execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
						if isDockerProbeCmd(cmd) {
							return probeRoot, nil
						}
						if isComposePathCheckCmd(cmd) {
							return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
						}
						if cmd == wantDown {
							// Tolerate Compose reporting no config/no resources when compose.yaml is absent.
							return remote.CommandResult{ExitCode: 14, Stderr: "no configuration file provided: not found"}, nil
						}
						return remote.CommandResult{ExitCode: 0}, nil
					},
				}
				drv := driver.NewDockerComposeDriver(rm, nil)
				err := drv.Remove(ctx, driver.RemoveComposeRequest{
					ControlRequest: driver.ControlRequest{
						WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
					},
					PurgeVolumes: purge,
				})
				if purge {
					if err == nil {
						t.Fatal("missing volume evidence: explicit purge must not report success")
					}
				} else if err != nil {
					t.Fatalf("Remove with missing compose.yaml failed: %v", err)
				}
				var sawDown, sawRmDir bool
				for _, c := range rm.snapshotCmds() {
					if strings.Contains(c.Cmd, " down -v") || strings.Contains(c.Cmd, "--volumes") || strings.Contains(c.Cmd, " volume rm ") {
						t.Fatalf("unverified volume removal: %s", c.Cmd)
					}
					if c.Cmd == wantDown {
						sawDown = true
					}
					if c.Cmd == "LC_ALL=C rm -rf -- '/opt/stackpier/workloads/blog'" {
						sawRmDir = true
					}
				}
				if sawDown == purge || sawRmDir == purge {
					t.Fatalf("down=%v directory removed=%v, want both %v", sawDown, sawRmDir, !purge)
				}
			})
		}
	})

	t.Run("remove aborts and preserves workload_dir when down fails critically", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"}, nil
				}
				if strings.Contains(cmd, "docker compose") && strings.Contains(cmd, " down") {
					return remote.CommandResult{ExitCode: 1, Stderr: "network is still in use by external container"}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		err := drv.Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			},
		})
		if err == nil {
			t.Fatal("expected error when docker compose down fails critically")
		}
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -rf -- '/opt/stackpier/workloads/blog'") {
				t.Fatalf("must not delete workload_dir after failed down: %s", c.Cmd)
			}
		}
	})

	t.Run("remove with missing compose.yaml does not swallow permission denied", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "docker compose") && strings.Contains(cmd, " down") {
					return remote.CommandResult{ExitCode: 1, Stderr: "permission denied while trying to connect to the Docker daemon socket"}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		err := drv.Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			},
		})
		assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -rf") {
				t.Fatalf("must not delete workload_dir after permission denied: %s", c.Cmd)
			}
		}
	})

	t.Run("remove with compose.yaml present and .env absent omits --env-file", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=false\n"}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		err := drv.Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			},
		})
		if err != nil {
			t.Fatalf("Remove failed: %v", err)
		}
		wantDown := "--env-file /dev/null --profile '*' down --remove-orphans"
		var sawDown bool
		for _, c := range rm.snapshotCmds() {
			if strings.HasSuffix(c.Cmd, wantDown) {
				sawDown = true
			}
		}
		if !sawDown {
			t.Fatalf("expected down cmd %q", wantDown)
		}
	})

	t.Run("remove with non-root sudo fallback prefixes sudo -n on down and rm -rf", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return formatDockerProbeOutput(dockerProbeSpec{
						uid:           0,
						capSudo:       true,
						dockerBin:     true,
						directCompose: true,
						directInfoOK:  true,
						directInfoErr: "permission denied while trying to connect to the Docker daemon socket",
						sudoChecked:   true,
						sudoCompose:   true,
						sudoInfoOK:    true,
					}), nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		err := drv.Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			},
		})
		if err != nil {
			t.Fatalf("Remove with sudo failed: %v", err)
		}
		var sawSudoDown, sawSudoRm bool
		for _, c := range rm.snapshotCmds() {
			if strings.HasPrefix(c.Cmd, "env ") && strings.HasSuffix(c.Cmd, " down --remove-orphans") {
				sawSudoDown = true
			}
			if c.Cmd == "LC_ALL=C rm -rf -- '/opt/stackpier/workloads/blog'" {
				sawSudoRm = true
			}
		}
		if !sawSudoDown || !sawSudoRm {
			t.Fatalf("expected sudo down (%v) and sudo rm -rf (%v)", sawSudoDown, sawSudoRm)
		}
	})

}

func TestDockerComposeEdgeCases(t *testing.T) {
	sampleYAML := "services:\n  web:\n    image: nginx:alpine\n"
	probeRoot := formatDockerProbeOutput(dockerProbeSpec{
		uid:           0,
		capSudo:       true,
		dockerBin:     true,
		directCompose: true,
		directInfoOK:  true,
	})

	t.Run("BeforeMutation error aborts before creating staging dir or mutating remote", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				return remote.CommandResult{}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		sentinel := errors.New("db commit failed")
		_, err := drv.Deploy(context.Background(), driver.DeployComposeRequest{
			WorkloadRef:    driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			BeforeMutation: func() error { return sentinel },
			ComposeYAML:    sampleYAML,
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if rm.uploadCalls != 0 || rm.streamCalls != 0 {
			t.Fatalf("expected 0 uploads and 0 stream actions, got uploads=%d stream=%d", rm.uploadCalls, rm.streamCalls)
		}
	})

	t.Run("path preflight failure aborts before BeforeMutation and any remote mutations", func(t *testing.T) {
		beforeCalled := false
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{ExitCode: 1}, nil
				}
				return remote.CommandResult{}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		_, err := drv.Deploy(context.Background(), driver.DeployComposeRequest{
			WorkloadRef:    driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			BeforeMutation: func() error { beforeCalled = true; return nil },
			ComposeYAML:    sampleYAML,
		})
		if err == nil {
			t.Fatal("expected error on path preflight failure")
		}
		if beforeCalled || rm.uploadCalls != 0 || rm.streamCalls != 0 {
			t.Fatalf("beforeCalled=%v uploads=%d stream=%d", beforeCalled, rm.uploadCalls, rm.streamCalls)
		}
	})

	t.Run("stage cleanup uses uncancelled context when ctx is canceled during compose up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "up -d --remove-orphans --no-build") {
					cancel()
					return remote.CommandResult{}, context.Canceled
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		drv := driver.NewDockerComposeDriver(rm, nil)
		_, err := drv.Deploy(ctx, driver.DeployComposeRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			TaskID:      "tsk-cancel",
			ComposeYAML: sampleYAML,

			PrepareVolumes: testEmptyVolumeJournal(t, false),
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		var sawCleanup bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-tsk-cancel-") {
				if c.CtxErr != nil {
					t.Fatalf("cleanup command ran with canceled context: %v", c.CtxErr)
				}
				sawCleanup = true
			}
		}
		if !sawCleanup {
			t.Fatal("expected staging cleanup command after canceled compose up")
		}
	})

	t.Run("separate execOnlyRemote and mockUploaderOnly work for Deploy", func(t *testing.T) {
		execOnly := &execOnlyRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if isDockerProbeCmd(cmd) {
					return probeRoot, nil
				}
				if isComposePathCheckCmd(cmd) {
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				}
				if strings.Contains(cmd, "ps -a --format json") {
					return remote.CommandResult{Stdout: `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","ExitCode":0}]`}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		uploaderOnly := &mockUploaderOnly{}
		drv := driver.NewDockerComposeDriver(execOnly, uploaderOnly)
		res, err := drv.Deploy(context.Background(), driver.DeployComposeRequest{
			WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
			ComposeYAML: sampleYAML,

			PrepareVolumes: testEmptyVolumeJournal(t, true),
		})
		if err != nil {
			t.Fatalf("Deploy with separate exec+uploader failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateRunning {
			t.Fatalf("ObservedState = %q, want running", res.ObservedState)
		}
		if len(uploaderOnly.uploads) != 2 {
			t.Fatalf("uploads = %d, want 2 (compose.yaml and .env)", len(uploaderOnly.uploads))
		}
	})

	t.Run("nil dependencies return 500 INTERNAL_ERROR", func(t *testing.T) {
		ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
		var nilDrv *driver.DockerComposeDriver
		_, err := nilDrv.SyncStatus(context.Background(), driver.SyncStatusRequest{WorkloadRef: ref})
		assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)

		noUploader := driver.NewDockerComposeDriver(&execOnlyRemote{}, nil)
		_, err = noUploader.Deploy(context.Background(), driver.DeployComposeRequest{
			WorkloadRef: ref,
			ComposeYAML: sampleYAML,
		})
		assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
	})
}

func TestDockerComposeDriver_UnboundDeployEmptyDirAndResiduals(t *testing.T) {
	t.Parallel()
	const sampleYAML = "services:\n  web:\n    image: nginx:alpine\n"
	probeRoot := formatDockerProbeOutput(dockerProbeSpec{
		uid:           0,
		dockerBin:     true,
		directCompose: true,
		directInfoOK:  true,
		capSudo:       true,
	})

	t.Run("allows existing empty workload_dir and binds Engine", func(t *testing.T) {
		t.Parallel()
		var bound driver.ComposeEngine
		rm := &mockStreamRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return probeRoot, nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "test ! -e"):
					return remote.CommandResult{ExitCode: 1, Stderr: "directory exists"}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY"):
					return remote.CommandResult{Stdout: "STACKPIER_DIR_EMPTY\n"}, nil
				case strings.Contains(cmd, "ps -a --format json"):
					return remote.CommandResult{Stdout: `[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","ExitCode":0}]`}, nil
				}
				return remote.CommandResult{}, nil
			},
		}
		ref := driver.WorkloadRef{
			ComposeEngine: &driver.ComposeEngine{},
			Target:        rootTarget(),
			ManagedRoot:   "/opt/stackpier",
			Slug:          "web",
		}
		res, err := driver.NewDockerComposeDriver(rm, rm).Deploy(context.Background(), driver.DeployComposeRequest{
			WorkloadRef: ref,
			ComposeYAML: sampleYAML,
			BindEngine: func(e driver.ComposeEngine) error {
				bound = e
				return nil
			},
			PrepareVolumes: testEmptyVolumeJournal(t, true),
		})
		if err != nil {
			t.Fatalf("Deploy on existing empty workload_dir failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateRunning {
			t.Fatalf("ObservedState = %q, want running", res.ObservedState)
		}
		if bound.ID != "fixture" {
			t.Fatalf("BindEngine got %+v, want ID=fixture", bound)
		}
	})

	t.Run("rejects non-empty workload_dir with 409 CONFLICT and does not bind Engine", func(t *testing.T) {
		t.Parallel()
		var boundCalls int
		rm := &mockStreamRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return probeRoot, nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY"):
					return remote.CommandResult{Stdout: "STACKPIER_DIR_RESIDUAL|/opt/stackpier/workloads/web/stale.txt\n"}, nil
				}
				return remote.CommandResult{}, nil
			},
		}
		ref := driver.WorkloadRef{
			ComposeEngine: &driver.ComposeEngine{},
			Target:        rootTarget(),
			ManagedRoot:   "/opt/stackpier",
			Slug:          "web",
		}
		_, err := driver.NewDockerComposeDriver(rm, rm).Deploy(context.Background(), driver.DeployComposeRequest{
			WorkloadRef: ref,
			ComposeYAML: sampleYAML,
			BindEngine: func(driver.ComposeEngine) error {
				boundCalls++
				return nil
			},
			PrepareVolumes: func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
				t.Fatal("PrepareVolumes must not be called on residual dir")
				return nil, nil
			},
		})
		appErr := assertAppErr(t, err, http.StatusConflict, apperr.CodeConflict)
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "namespace_residuals_exist" {
			t.Fatalf("details.reason = %v, want namespace_residuals_exist", details["reason"])
		}
		paths, _ := details["paths"].([]string)
		if len(paths) != 1 || paths[0] != "/opt/stackpier/workloads/web/stale.txt" {
			t.Fatalf("details.paths = %v, want [/opt/stackpier/workloads/web/stale.txt]", details["paths"])
		}
		if boundCalls != 0 {
			t.Fatalf("BindEngine called %d times on residual dir, want 0", boundCalls)
		}
	})
}
