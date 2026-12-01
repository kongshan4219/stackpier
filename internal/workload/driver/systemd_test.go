package driver_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type recordedUpload struct {
	Target  remote.Target
	Path    string
	Content []byte
}

type recordedCmd struct {
	Target   remote.Target
	Cmd      string
	Streamed bool
	CtxErr   error
}

// mockStreamRemote implements remote.Executor, remote.StreamExecutor, and remote.Uploader.
type mockStreamRemote struct {
	mu          sync.Mutex
	execFn      func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
	streamFn    func(ctx context.Context, target remote.Target, cmd string, dst io.Writer, maxBytes int) (string, int, error)
	uploadFn    func(ctx context.Context, target remote.Target, path string, src io.Reader) error
	cmds        []recordedCmd
	uploads     []recordedUpload
	execCalls   int
	streamCalls int
	uploadCalls int
}

func (m *mockStreamRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	m.mu.Lock()
	m.execCalls++
	m.cmds = append(m.cmds, recordedCmd{Target: target, Cmd: cmd, Streamed: false, CtxErr: ctx.Err()})
	fn := m.execFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, target, cmd)
	}
	return remote.CommandResult{ExitCode: 0}, nil
}

func (m *mockStreamRemote) FetchHostKey(ctx context.Context, target remote.Target) (string, error) {
	return "SHA256:test", nil
}

func (m *mockStreamRemote) ExecStream(ctx context.Context, target remote.Target, cmd string, dst io.Writer, maxBytes int) (string, int, error) {
	m.mu.Lock()
	m.streamCalls++
	m.cmds = append(m.cmds, recordedCmd{Target: target, Cmd: cmd, Streamed: true, CtxErr: ctx.Err()})
	fn := m.streamFn
	efn := m.execFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, target, cmd, dst, maxBytes)
	}
	if efn != nil {
		res, err := efn(ctx, target, cmd)
		combined := res.Stdout + res.Stderr
		if dst != nil && combined != "" {
			_, _ = io.WriteString(dst, combined)
		}
		return combined, res.ExitCode, err
	}
	return "", 0, nil
}

func (m *mockStreamRemote) Upload(ctx context.Context, target remote.Target, path string, src io.Reader) error {
	data, readErr := io.ReadAll(src)
	m.mu.Lock()
	m.uploadCalls++
	m.uploads = append(m.uploads, recordedUpload{Target: target, Path: path, Content: data})
	fn := m.uploadFn
	m.mu.Unlock()
	if readErr != nil {
		return readErr
	}
	if fn != nil {
		return fn(ctx, target, path, bytes.NewReader(data))
	}
	return nil
}

func (m *mockStreamRemote) totalRemoteCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.execCalls + m.streamCalls + m.uploadCalls
}

func (m *mockStreamRemote) uploadedBySuffix(suffix string) (recordedUpload, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.uploads {
		if strings.HasSuffix(u.Path, suffix) {
			return u, true
		}
	}
	return recordedUpload{}, false
}

func (m *mockStreamRemote) snapshotCmds() []recordedCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedCmd, len(m.cmds))
	copy(out, m.cmds)
	return out
}

// execOnlyRemote implements ONLY remote.Executor (not remote.StreamExecutor).
type execOnlyRemote struct {
	mu      sync.Mutex
	execFn  func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
	cmds    []string
	uploads []recordedUpload
}

func (e *execOnlyRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	e.mu.Lock()
	e.cmds = append(e.cmds, cmd)
	fn := e.execFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, target, cmd)
	}
	return remote.CommandResult{}, nil
}

func (e *execOnlyRemote) FetchHostKey(ctx context.Context, target remote.Target) (string, error) {
	return "SHA256:test", nil
}

type mockUploaderOnly struct {
	mu      sync.Mutex
	uploads []recordedUpload
}

func (u *mockUploaderOnly) Upload(ctx context.Context, target remote.Target, path string, src io.Reader) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.uploads = append(u.uploads, recordedUpload{Target: target, Path: path, Content: data})
	u.mu.Unlock()
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func assertAppErr(t *testing.T, err error, wantStatus int, wantCode string) *apperr.AppError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error (%d %s), got nil", wantStatus, wantCode)
	}
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *apperr.AppError (%d %s), got %T: %v", wantStatus, wantCode, err, err)
	}
	if appErr.Status != wantStatus || appErr.Code != wantCode {
		t.Fatalf("got AppError (%d %s, msg=%q, details=%v), want (%d %s)",
			appErr.Status, appErr.Code, appErr.Message, appErr.Details, wantStatus, wantCode)
	}
	return appErr
}

func rootTarget() remote.Target {
	return remote.Target{
		ServerID:   "srv-1",
		Host:       "10.0.0.10",
		Port:       22,
		Username:   "root",
		AuthType:   remote.AuthTypePassword,
		Secret:     "TOP_SECRET_SSH_PASSWORD",
		Passphrase: "TOP_SECRET_PASSPHRASE",
		UseSudo:    false,
	}
}

func sudoTarget() remote.Target {
	return remote.Target{
		ServerID:   "srv-2",
		Host:       "10.0.0.20",
		Port:       22,
		Username:   "deploy",
		AuthType:   remote.AuthTypePrivateKey,
		Secret:     "TOP_SECRET_PRIVATE_KEY",
		Passphrase: "TOP_SECRET_PASSPHRASE",
		UseSudo:    true,
	}
}

func preflightResponse(systemd bool, uid int, sudo bool) remote.CommandResult {
	return remote.CommandResult{
		Stdout:   fmt.Sprintf("CAP_SYSTEMD=%t\nUID=%d\nCAP_SUDO=%t\n", systemd, uid, sudo),
		ExitCode: 0,
	}
}

func TestNamespaceValidationHelpers(t *testing.T) {
	t.Run("ValidateManagedRoot", func(t *testing.T) {
		valid := map[string]string{
			"/opt/stackpier":        "/opt/stackpier",
			"/opt/stackpier/":       "/opt/stackpier",
			"/srv/stack_pier-1.dir": "/srv/stack_pier-1.dir",
		}
		for in, want := range valid {
			got, err := driver.ValidateManagedRoot(in)
			if err != nil {
				t.Fatalf("ValidateManagedRoot(%q) unexpected err: %v", in, err)
			}
			if got != want {
				t.Fatalf("ValidateManagedRoot(%q) = %q, want %q", in, got, want)
			}
		}

		invalid := []string{
			"",
			"opt/stackpier",
			"/",
			"///",
			"/etc",
			"/etc/stackpier",
			"/bin",
			"/usr",
			"/var",
			"/proc",
			"/proc/1",
			"/sys",
			"/sys/fs",
			"/dev",
			"/dev/shm",
			"/root",
			"/opt/../etc",
			"/opt/./stackpier",
			"/opt/stack pier",
			"/opt/stackpier;id",
			"/opt/stackpier|cat",
			"/opt/stackpier$(id)",
			"/opt/stackpier'x",
			"/opt/stackpier\\x",
		}
		for _, in := range invalid {
			if got, err := driver.ValidateManagedRoot(in); err == nil {
				t.Fatalf("ValidateManagedRoot(%q) = %q, nil; want VALIDATION_ERROR", in, got)
			} else {
				assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			}
		}
	})

	t.Run("ValidateSlug", func(t *testing.T) {
		for _, okSlug := range []string{"a", "demo", "api-v2", strings.Repeat("a", 48)} {
			if err := driver.ValidateSlug(okSlug); err != nil {
				t.Fatalf("ValidateSlug(%q) unexpected err: %v", okSlug, err)
			}
		}
		for _, badSlug := range []string{"", "-demo", "Demo", "demo_1", "demo/1", "demo..1", "demo;id", strings.Repeat("a", 49)} {
			err := driver.ValidateSlug(badSlug)
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}
	})

	t.Run("ValidateNamespace", func(t *testing.T) {
		ns, err := driver.ValidateNamespace("/opt/stackpier/", "demo-app", "", "")
		if err != nil {
			t.Fatalf("ValidateNamespace default failed: %v", err)
		}
		if ns.ManagedRoot != "/opt/stackpier" ||
			ns.UnitName != "stackpier-demo-app.service" ||
			ns.UnitPath != "/etc/systemd/system/stackpier-demo-app.service" ||
			ns.WorkloadDir != "/opt/stackpier/workloads/demo-app" {
			t.Fatalf("unexpected namespace: %+v", ns)
		}

		// Matching explicit overrides are accepted.
		ns2, err := driver.ValidateNamespace("/opt/stackpier", "demo-app", "stackpier-demo-app.service", "/opt/stackpier/workloads/demo-app")
		if err != nil || ns2 != ns {
			t.Fatalf("ValidateNamespace matching overrides = %+v, %v; want %+v, nil", ns2, err, ns)
		}

		badCases := []struct {
			name        string
			managedRoot string
			slug        string
			unitName    string
			workloadDir string
		}{
			{"non-stackpier unit", "/opt/stackpier", "demo", "nginx.service", ""},
			{"mismatched slug unit", "/opt/stackpier", "demo", "stackpier-other.service", ""},
			{"timer unit for service", "/opt/stackpier", "demo", "stackpier-demo.timer", ""},
			{"unit path injection", "/opt/stackpier", "demo", "/etc/systemd/system/stackpier-demo.service", ""},
			{"non-managed dir", "/opt/stackpier", "demo", "", "/etc/nginx"},
			{"other workload dir", "/opt/stackpier", "demo", "", "/opt/stackpier/workloads/other"},
			{"traversal workload dir", "/opt/stackpier", "demo", "", "/opt/stackpier/workloads/demo/../other"},
			{"subdir workload dir", "/opt/stackpier", "demo", "", "/opt/stackpier/workloads/demo/sub"},
			{"managed root itself", "/opt/stackpier", "demo", "", "/opt/stackpier"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := driver.ValidateNamespace(tc.managedRoot, tc.slug, tc.unitName, tc.workloadDir)
				assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			})
		}
	})

	t.Run("ValidateConfigRelPath", func(t *testing.T) {
		for _, okPath := range []string{"app.yaml", "conf/server.toml", "a/b/c.json"} {
			got, err := driver.ValidateConfigRelPath(okPath)
			if err != nil || got != okPath {
				t.Fatalf("ValidateConfigRelPath(%q) = %q, %v; want %q, nil", okPath, got, err, okPath)
			}
		}

		badPaths := []string{
			"",
			"/etc/passwd",
			"../escape.conf",
			"a/../../escape.conf",
			"a/./b.conf",
			".",
			"..",
			`conf\app.yaml`,
			"conf//app.yaml",
			"conf/",
			" app.yaml",
			"app.yaml ",
			"app\n.yaml",
			"app\x00.yaml",
			".env",
			".env/override",
			"current",
			"current/bin",
			"releases",
			"releases/art-1/bin",
		}
		for _, bad := range badPaths {
			_, err := driver.ValidateConfigRelPath(bad)
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}
	})
}

func TestSEC03_ZeroRemoteCallsOnNamespaceAndConfigViolations(t *testing.T) {
	ctx := context.Background()
	binBytes := []byte("ELF-binary")
	binSHA := sha256Hex(binBytes)

	invalidRefs := []struct {
		name string
		ref  driver.WorkloadRef
	}{
		{"non-stackpier unit", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo", UnitName: "nginx.service"}},
		{"1panel unit", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo", UnitName: "1panel.service"}},
		{"other stackpier unit", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo", UnitName: "stackpier-other.service"}},
		{"unmanaged dir", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo", WorkloadDir: "/etc/systemd/system"}},
		{"traversal dir", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo", WorkloadDir: "/opt/stackpier/workloads/demo/../other"}},
		{"invalid managed_root", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/etc", Slug: "demo"}},
		{"shell meta managed_root", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier;rm -rf /", Slug: "demo"}},
		{"invalid slug", driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "../evil"}},
	}

	for _, tc := range invalidRefs {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{}
			drv := driver.NewSystemdDriver(rm, rm)

			_, err := drv.DeployBinary(ctx, driver.DeployBinaryRequest{
				WorkloadRef:      tc.ref,
				TaskID:           "task-1",
				DesiredState:     driver.DesiredStateRunning,
				ArtifactID:       "art-1",
				ArtifactFilename: "app",
				ArtifactSHA256:   binSHA,
				ArtifactContent:  bytes.NewReader(binBytes),
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
				WorkloadRef:  tc.ref,
				TaskID:       "task-2",
				DesiredState: driver.DesiredStateRunning,
				ExecStart:    "/usr/bin/app",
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

			_, err = drv.ReadLogs(ctx, driver.ReadLogsRequest{WorkloadRef: tc.ref, Lines: 100})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			err = drv.Remove(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			if got := rm.totalRemoteCalls(); got != 0 {
				t.Fatalf("SEC-03 violated: expected 0 remote calls for %s, got %d", tc.name, got)
			}
		})
	}

	t.Run("escaping and reserved config_files make zero remote calls", func(t *testing.T) {
		for _, badPath := range []string{"../escape.yml", "/etc/hosts", `a\b.yml`, ".env", "current", "releases/a/b"} {
			rm := &mockStreamRemote{}
			drv := driver.NewSystemdDriver(rm, rm)
			_, err := drv.DeployBinary(ctx, driver.DeployBinaryRequest{
				WorkloadRef:      driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
				TaskID:           "task-cfg",
				DesiredState:     driver.DesiredStateRunning,
				ArtifactID:       "art-1",
				ArtifactFilename: "app",
				ArtifactSHA256:   binSHA,
				ArtifactContent:  bytes.NewReader(binBytes),
				ConfigFiles:      []driver.ConfigFile{{Path: badPath, Content: "x=1"}},
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			if got := rm.totalRemoteCalls(); got != 0 {
				t.Fatalf("SEC-03 violated for config_files path %q: got %d remote calls", badPath, got)
			}
		}
	})

	t.Run("forbidden extra_unit_options and bad env make zero remote calls", func(t *testing.T) {
		forbiddenOpts := []string{"ExecStart", "EnvironmentFile", "WorkingDirectory", "User", "Restart", "ExecStartPre", "WantedBy"}
		for _, key := range forbiddenOpts {
			rm := &mockStreamRemote{}
			drv := driver.NewSystemdDriver(rm, rm)
			_, err := drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
				WorkloadRef:      driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
				TaskID:           "task-opt",
				DesiredState:     driver.DesiredStateRunning,
				ExecStart:        "/usr/bin/demo",
				ExtraUnitOptions: map[string]string{key: "evil"},
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			if got := rm.totalRemoteCalls(); got != 0 {
				t.Fatalf("expected 0 remote calls for forbidden extra option %q, got %d", key, got)
			}
		}

		// Bad env key & newline in env value
		rm := &mockStreamRemote{}
		drv := driver.NewSystemdDriver(rm, rm)
		_, err := drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
			WorkloadRef:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			TaskID:       "task-env",
			DesiredState: driver.DesiredStateRunning,
			ExecStart:    "/usr/bin/demo",
			Env:          map[string]string{"1INVALID": "v"},
		})
		assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

		_, err = drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
			WorkloadRef:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			TaskID:       "task-env2",
			DesiredState: driver.DesiredStateRunning,
			ExecStart:    "/usr/bin/demo",
			Env:          map[string]string{"GOOD_KEY": "line1\nline2"},
		})
		assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		if got := rm.totalRemoteCalls(); got != 0 {
			t.Fatalf("expected 0 remote calls for bad env, got %d", got)
		}
	})

	t.Run("trailing backslash continuation and privilege-escalation ExecStart prefixes rejected with zero remote calls", func(t *testing.T) {
		rm := &mockStreamRemote{}
		drv := driver.NewSystemdDriver(rm, rm)
		ref := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"}

		// Trailing backslash in Description / Name, ExecStart, and ExtraUnitOptions
		for _, badDesc := range []string{`my service\`, "my service\\   ", "line1\nUser=root"} {
			_, err := drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
				WorkloadRef:  ref,
				TaskID:       "task-desc",
				Description:  badDesc,
				DesiredState: driver.DesiredStateRunning,
				ExecStart:    "/usr/bin/demo",
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.DeployBinary(ctx, driver.DeployBinaryRequest{
				WorkloadRef:      ref,
				TaskID:           "task-desc-bin",
				Description:      badDesc,
				DesiredState:     driver.DesiredStateRunning,
				ArtifactID:       "art-1",
				ArtifactFilename: "demo",
				ArtifactSHA256:   binSHA,
				ArtifactContent:  bytes.NewReader(binBytes),
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}

		for _, badExec := range []string{
			`/usr/bin/demo \`,
			"/usr/bin/demo --flag \\  ",
			"+/usr/bin/demo",
			"!/usr/bin/demo",
			"!!/usr/bin/demo",
			"-+/usr/bin/demo",
			"@!/usr/bin/demo",
			":-!!/usr/bin/demo",
			"+ /usr/bin/demo",
		} {
			_, err := drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
				WorkloadRef:  ref,
				TaskID:       "task-exec",
				DesiredState: driver.DesiredStateRunning,
				ExecStart:    badExec,
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}

		for _, badOptVal := range []string{`network.target \`, "5s\\   "} {
			_, err := drv.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
				WorkloadRef:      ref,
				TaskID:           "task-opt-bs",
				DesiredState:     driver.DesiredStateRunning,
				ExecStart:        "/usr/bin/demo",
				ExtraUnitOptions: map[string]string{"After": badOptVal},
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}

		if got := rm.totalRemoteCalls(); got != 0 {
			t.Fatalf("expected 0 remote calls for systemd syntax/privilege injection attempts, got %d", got)
		}
	})
}

func TestPreflightPermissionAndSystemdChecks(t *testing.T) {
	ctx := context.Background()
	binBytes := []byte("binary-payload")

	cases := []struct {
		name         string
		target       remote.Target
		preflight    remote.CommandResult
		wantRequired string
	}{
		{
			name:         "missing systemd",
			target:       rootTarget(),
			preflight:    preflightResponse(false, 0, true),
			wantRequired: "systemd",
		},
		{
			name: "non-root with use_sudo false",
			target: remote.Target{
				ServerID: "srv-noroot",
				Host:     "10.0.0.30",
				Port:     22,
				Username: "ubuntu",
				UseSudo:  false,
			},
			preflight:    preflightResponse(true, 1000, true),
			wantRequired: "root_or_passwordless_sudo",
		},
		{
			name:         "non-root with use_sudo true but sudo -n fails",
			target:       sudoTarget(),
			preflight:    preflightResponse(true, 1000, false),
			wantRequired: "root_or_passwordless_sudo",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{
				execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
					if strings.Contains(cmd, "CAP_SYSTEMD=") {
						return tc.preflight, nil
					}
					t.Fatalf("unexpected remote command after failed preflight: %s", cmd)
					return remote.CommandResult{}, nil
				},
			}
			drv := driver.NewSystemdDriver(rm, rm)
			ref := driver.WorkloadRef{Target: tc.target, ManagedRoot: "/opt/stackpier", Slug: "demo"}

			_, err := drv.DeployBinary(ctx, driver.DeployBinaryRequest{
				WorkloadRef:      ref,
				TaskID:           "task-pre",
				DesiredState:     driver.DesiredStateRunning,
				ArtifactID:       "art-1",
				ArtifactFilename: "demo",
				ArtifactSHA256:   sha256Hex(binBytes),
				ArtifactContent:  bytes.NewReader(binBytes),
			})
			appErr := assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
			details, ok := appErr.Details.(map[string]any)
			if !ok || details["required"] != tc.wantRequired {
				t.Fatalf("details = %#v, want required=%q", appErr.Details, tc.wantRequired)
			}

			_, err = drv.Start(ctx, driver.ControlRequest{WorkloadRef: ref})
			appErr = assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
			if d, _ := appErr.Details.(map[string]any); d["required"] != tc.wantRequired {
				t.Fatalf("Start details = %#v, want required=%q", appErr.Details, tc.wantRequired)
			}

			err = drv.Remove(ctx, driver.ControlRequest{WorkloadRef: ref})
			appErr = assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
			if d, _ := appErr.Details.(map[string]any); d["required"] != tc.wantRequired {
				t.Fatalf("Remove details = %#v, want required=%q", appErr.Details, tc.wantRequired)
			}
		})
	}
}

func TestDeployBinary_RootSuccess(t *testing.T) {
	ctx := context.Background()
	binBytes := []byte("ELF-real-binary-content")
	binSHA := sha256Hex(binBytes)
	secretVal := `s3cr3t "quoted" \path $DOLLAR #hash`

	rm := &mockStreamRemote{}
	rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		switch {
		case strings.Contains(cmd, "CAP_SYSTEMD="):
			return preflightResponse(true, 0, true), nil
		case strings.HasPrefix(cmd, "sha256sum "):
			return remote.CommandResult{Stdout: binSHA + "  /tmp/stage/artifact\n", ExitCode: 0}, nil
		case strings.Contains(cmd, "systemctl show"):
			return remote.CommandResult{Stdout: "loaded\nactive\nrunning\n", ExitCode: 0}, nil
		default:
			return remote.CommandResult{Stdout: "ok\n", ExitCode: 0}, nil
		}
	}

	var outBuf bytes.Buffer
	drv := driver.NewSystemdDriver(rm, rm)
	res, err := drv.DeployBinary(ctx, driver.DeployBinaryRequest{
		WorkloadRef: driver.WorkloadRef{
			Target:      rootTarget(),
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo-api",
		},
		TaskID:           "task-100",
		DesiredState:     driver.DesiredStateRunning,
		ArtifactID:       "art-01",
		ArtifactFilename: "demo-api",
		ArtifactSHA256:   binSHA,
		ArtifactContent:  bytes.NewReader(binBytes),
		Args:             []string{"--port=8080", "--msg", "hello world", "--fmt", "%Y-%m-%d", "--expr", "$HOME", `trail\`},
		RunUser:          "appuser",
		RestartPolicy:    "always",
		ConfigFiles: []driver.ConfigFile{
			{Path: "config/app.toml", Content: "port = 8080\n", Mode: "0640"},
			{Path: "plain.txt", Content: "hello\n"},
		},
		Env: map[string]string{
			"API_SECRET": secretVal,
			"EMPTY_VAR":  "",
		},
		Output: &outBuf,
	})
	if err != nil {
		t.Fatalf("DeployBinary failed: %v", err)
	}
	if res.ObservedState != driver.ObservedStateRunning {
		t.Fatalf("ObservedState = %q, want %q", res.ObservedState, driver.ObservedStateRunning)
	}

	cmds := rm.snapshotCmds()
	var (
		hasStageCreate   bool
		hasStageCleanup  bool
		hasBinaryInstall bool
		hasEnv0600       bool
		hasCfg0640       bool
		hasCfg0644       bool
		hasSymlinkSwitch bool
		hasUnit0644      bool
		hasDaemonReload  bool
		hasEnableNow     bool
	)
	for _, c := range cmds {
		// Root mode must not invoke sudo -n.
		if strings.Contains(c.Cmd, "sudo -n") && !strings.Contains(c.Cmd, "CAP_SUDO=") {
			t.Fatalf("unexpected sudo -n in root mode command: %s", c.Cmd)
		}
		// SEC-01 / SEC-04: secret env value must never appear in any remote command!
		if strings.Contains(c.Cmd, "s3cr3t") || strings.Contains(c.Cmd, "TOP_SECRET") {
			t.Fatalf("secret leaked into remote command: %s", c.Cmd)
		}
		if strings.Contains(c.Cmd, "chmod 0700") && strings.Contains(c.Cmd, "/tmp/stackpier-stage-task-100-") {
			hasStageCreate = true
		}
		if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-task-100-") {
			hasStageCleanup = true
		}
		if strings.Contains(c.Cmd, "install -m 0755") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/demo-api/releases/art-01/demo-api") {
			hasBinaryInstall = true
		}
		if strings.Contains(c.Cmd, "install -m 0600") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/demo-api/.env") {
			hasEnv0600 = true
		}
		if strings.Contains(c.Cmd, "install -m 0640") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/demo-api/config/app.toml") {
			hasCfg0640 = true
		}
		if strings.Contains(c.Cmd, "install -m 0644") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/demo-api/plain.txt") {
			hasCfg0644 = true
		}
		if strings.Contains(c.Cmd, "ln -sfn -- 'releases/art-01/demo-api'") && strings.Contains(c.Cmd, "mv -Tf") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/demo-api/current") {
			hasSymlinkSwitch = true
		}
		if strings.Contains(c.Cmd, "install -m 0644") && strings.Contains(c.Cmd, "/etc/systemd/system/stackpier-demo-api.service") {
			hasUnit0644 = true
		}
		if strings.Contains(c.Cmd, "systemctl daemon-reload") {
			hasDaemonReload = true
		}
		if strings.Contains(c.Cmd, "enable --now") && strings.Contains(c.Cmd, "stackpier-demo-api.service") {
			hasEnableNow = true
		}
	}

	if !hasStageCreate || !hasStageCleanup || !hasBinaryInstall || !hasEnv0600 || !hasCfg0640 || !hasCfg0644 || !hasSymlinkSwitch || !hasUnit0644 || !hasDaemonReload || !hasEnableNow {
		t.Fatalf("missing expected deployment steps: stageCreate=%v stageCleanup=%v bin0755=%v env0600=%v cfg0640=%v cfg0644=%v symlink=%v unit0644=%v reload=%v enableNow=%v",
			hasStageCreate, hasStageCleanup, hasBinaryInstall, hasEnv0600, hasCfg0640, hasCfg0644, hasSymlinkSwitch, hasUnit0644, hasDaemonReload, hasEnableNow)
	}

	// Verify uploaded .env contents.
	envUpload, ok := rm.uploadedBySuffix("/env")
	if !ok {
		t.Fatalf("expected .env upload to stage dir")
	}
	envText := string(envUpload.Content)
	if !strings.Contains(envText, `API_SECRET="s3cr3t \"quoted\" \\path $DOLLAR #hash"`) {
		t.Fatalf("unexpected .env content:\n%s", envText)
	}
	if !strings.Contains(envText, `EMPTY_VAR=""`) {
		t.Fatalf("expected EMPTY_VAR in .env:\n%s", envText)
	}

	// Verify uploaded systemd unit contents.
	unitUpload, ok := rm.uploadedBySuffix("/unit.service")
	if !ok {
		t.Fatalf("expected unit.service upload to stage dir")
	}
	unitText := string(unitUpload.Content)
	for _, want := range []string{
		"[Unit]",
		"[Service]",
		"WorkingDirectory=/opt/stackpier/workloads/demo-api",
		"User=appuser",
		"EnvironmentFile=/opt/stackpier/workloads/demo-api/.env",
		`ExecStart=/opt/stackpier/workloads/demo-api/current --port=8080 --msg "hello world" --fmt "%%Y-%%m-%%d" --expr "$$HOME" "trail\\"`,
		"Restart=always",
		"[Install]",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(unitText, want) {
			t.Fatalf("unit missing %q:\n%s", want, unitText)
		}
	}
	// SEC-04: ExecStart and unit must never contain env plaintext.
	if strings.Contains(unitText, "s3cr3t") || strings.Contains(unitText, "API_SECRET") {
		t.Fatalf("SEC-04 violated: unit contains env plaintext:\n%s", unitText)
	}
	// SEC-01: task output must never contain env plaintext or SSH secrets.
	if strings.Contains(outBuf.String(), "s3cr3t") || strings.Contains(outBuf.String(), "TOP_SECRET") {
		t.Fatalf("SEC-01 violated: output leaked secret:\n%s", outBuf.String())
	}
	// StreamExecutor should have been preferred over Exec for action commands.
	if rm.streamCalls == 0 {
		t.Fatalf("expected StreamExecutor.ExecStream to be used")
	}
}

func TestDeployBinary_SHA256MismatchDoesNotSwitchCurrentAndCleansStage(t *testing.T) {
	ctx := context.Background()
	binBytes := []byte("real-binary")
	expectedSHA := sha256Hex(binBytes)
	wrongSHA := strings.Repeat("0", 64)

	rm := &mockStreamRemote{}
	rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		switch {
		case strings.Contains(cmd, "CAP_SYSTEMD="):
			return preflightResponse(true, 1000, true), nil
		case strings.HasPrefix(cmd, "sha256sum "):
			return remote.CommandResult{Stdout: wrongSHA + "  /tmp/stage/artifact\n", ExitCode: 0}, nil
		default:
			return remote.CommandResult{ExitCode: 0}, nil
		}
	}

	drv := driver.NewSystemdDriver(rm, rm)
	_, err := drv.DeployBinary(ctx, driver.DeployBinaryRequest{
		WorkloadRef: driver.WorkloadRef{
			Target:      sudoTarget(),
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
		},
		TaskID:           "task-sha",
		DesiredState:     driver.DesiredStateRunning,
		ArtifactID:       "art-bad",
		ArtifactFilename: "demo",
		ArtifactSHA256:   expectedSHA,
		ArtifactContent:  bytes.NewReader(binBytes),
		Env:              map[string]string{"KEY": "VAL"},
	})
	if err == nil {
		t.Fatalf("expected error on sha256 mismatch, got nil")
	}

	var cleanedStage bool
	for _, c := range rm.snapshotCmds() {
		if strings.Contains(c.Cmd, "ln -sfn") || strings.Contains(c.Cmd, "mv -Tf") || strings.Contains(c.Cmd, "/current") {
			t.Fatalf("must NOT switch current symlink on sha256 mismatch: %s", c.Cmd)
		}
		if strings.Contains(c.Cmd, "/etc/systemd/system/stackpier-demo.service") || strings.Contains(c.Cmd, "daemon-reload") {
			t.Fatalf("must NOT write unit or reload systemd on sha256 mismatch: %s", c.Cmd)
		}
		if strings.Contains(c.Cmd, "/.env") {
			t.Fatalf("must NOT write .env after sha256 mismatch: %s", c.Cmd)
		}
		if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-task-sha-") {
			cleanedStage = true
		}
	}
	if !cleanedStage {
		t.Fatalf("expected staging directory cleanup on sha256 mismatch")
	}
}

func TestSEC04_SudoStagingSuccessAndMidwayFailureCleanup(t *testing.T) {
	binBytes := []byte("sudo-binary")
	binSHA := sha256Hex(binBytes)

	t.Run("sudo deploy success cleans stage and uses sudo -n install", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 1000, true), nil
			case strings.HasPrefix(cmd, "sha256sum "):
				return remote.CommandResult{Stdout: binSHA + "  /tmp/stage/artifact\n", ExitCode: 0}, nil
			case strings.Contains(cmd, "systemctl show"):
				return remote.CommandResult{Stdout: "loaded\nactive\nrunning\n", ExitCode: 0}, nil
			default:
				return remote.CommandResult{ExitCode: 0}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, rm)
		res, err := drv.DeployBinary(context.Background(), driver.DeployBinaryRequest{
			WorkloadRef:      driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "svc"},
			TaskID:           "task-sudo-ok",
			DesiredState:     driver.DesiredStateRunning,
			ArtifactID:       "art-1",
			ArtifactFilename: "svc",
			ArtifactSHA256:   binSHA,
			ArtifactContent:  bytes.NewReader(binBytes),
			Env:              map[string]string{"TOKEN": "secret-token-123"},
		})
		if err != nil {
			t.Fatalf("DeployBinary sudo failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateRunning {
			t.Fatalf("ObservedState = %q, want running", res.ObservedState)
		}

		// All uploaded files must go into /tmp/stackpier-stage-task-sudo-ok-*
		for _, u := range rm.uploads {
			if !strings.HasPrefix(u.Path, "/tmp/stackpier-stage-task-sudo-ok-") {
				t.Fatalf("sudo mode uploaded outside private stage dir: %s", u.Path)
			}
		}

		var hasSudoEnvInstall, hasSudoUnitInstall, hasSudoBinInstall, hasStageCleanup bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "sudo -n install -m 0600") && strings.Contains(c.Cmd, "/.env") {
				hasSudoEnvInstall = true
			}
			if strings.Contains(c.Cmd, "sudo -n install -m 0644") && strings.Contains(c.Cmd, "stackpier-svc.service") {
				hasSudoUnitInstall = true
			}
			if strings.Contains(c.Cmd, "sudo -n install -m 0755") && strings.Contains(c.Cmd, "/releases/art-1/svc") {
				hasSudoBinInstall = true
			}
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-task-sudo-ok-") {
				hasStageCleanup = true
			}
		}
		if !hasSudoEnvInstall || !hasSudoUnitInstall || !hasSudoBinInstall || !hasStageCleanup {
			t.Fatalf("missing sudo steps: env=%v unit=%v bin=%v cleanup=%v",
				hasSudoEnvInstall, hasSudoUnitInstall, hasSudoBinInstall, hasStageCleanup)
		}
	})

	t.Run("midway failure and canceled context still clean /tmp/stackpier-stage-*", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		rm := &mockStreamRemote{}
		rm.execFn = func(callCtx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 1000, true), nil
			case strings.HasPrefix(cmd, "sha256sum "):
				return remote.CommandResult{Stdout: binSHA + "  /tmp/stage/artifact\n", ExitCode: 0}, nil
			case strings.Contains(cmd, "systemctl daemon-reload"):
				// Simulate cancellation + failure midway through deployment.
				cancel()
				return remote.CommandResult{Stderr: "daemon-reload failed", ExitCode: 1}, nil
			default:
				return remote.CommandResult{ExitCode: 0}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, rm)
		_, err := drv.DeployBinary(ctx, driver.DeployBinaryRequest{
			WorkloadRef:      driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "svc"},
			TaskID:           "task-sudo-fail",
			DesiredState:     driver.DesiredStateRunning,
			ArtifactID:       "art-1",
			ArtifactFilename: "svc",
			ArtifactSHA256:   binSHA,
			ArtifactContent:  bytes.NewReader(binBytes),
		})
		if err == nil {
			t.Fatalf("expected deployment failure on daemon-reload error")
		}

		var cleanupFound bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-task-sudo-fail-") {
				cleanupFound = true
				if c.CtxErr != nil {
					t.Fatalf("cleanup must use context.WithoutCancel(ctx), got ctx.Err()=%v", c.CtxErr)
				}
			}
		}
		if !cleanupFound {
			t.Fatalf("SEC-04 violated: /tmp/stackpier-stage-task-sudo-fail-* was not cleaned up after midway failure")
		}
	})

	t.Run("midway upload failure still cleans /tmp/stackpier-stage-*", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			if strings.Contains(cmd, "CAP_SYSTEMD=") {
				return preflightResponse(true, 1000, true), nil
			}
			return remote.CommandResult{ExitCode: 0}, nil
		}
		rm.uploadFn = func(ctx context.Context, target remote.Target, path string, src io.Reader) error {
			return &remote.ConnectError{Message: "sftp broken pipe"}
		}

		drv := driver.NewSystemdDriver(rm, rm)
		_, err := drv.DeployBinary(context.Background(), driver.DeployBinaryRequest{
			WorkloadRef:      driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "svc"},
			TaskID:           "task-upload-fail",
			DesiredState:     driver.DesiredStateRunning,
			ArtifactID:       "art-1",
			ArtifactFilename: "svc",
			ArtifactSHA256:   binSHA,
			ArtifactContent:  bytes.NewReader(binBytes),
		})
		assertAppErr(t, err, http.StatusBadGateway, apperr.CodeSSHConnectFailed)

		var cleanupFound bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-task-upload-fail-") {
				cleanupFound = true
			}
		}
		if !cleanupFound {
			t.Fatalf("SEC-04 violated: /tmp/stackpier-stage-task-upload-fail-* was not cleaned up after upload failure")
		}
	})
}

func TestDeployBinary_DesiredStateStopped(t *testing.T) {
	binBytes := []byte("stopped-binary")
	binSHA := sha256Hex(binBytes)

	rm := &mockStreamRemote{}
	rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		switch {
		case strings.Contains(cmd, "CAP_SYSTEMD="):
			return preflightResponse(true, 0, true), nil
		case strings.HasPrefix(cmd, "sha256sum "):
			return remote.CommandResult{Stdout: binSHA + "  /tmp/stage/artifact\n", ExitCode: 0}, nil
		case strings.Contains(cmd, "systemctl show"):
			return remote.CommandResult{Stdout: "loaded\ninactive\ndead\n", ExitCode: 0}, nil
		default:
			return remote.CommandResult{ExitCode: 0}, nil
		}
	}

	drv := driver.NewSystemdDriver(rm, rm)
	res, err := drv.DeployBinary(context.Background(), driver.DeployBinaryRequest{
		WorkloadRef:      driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "idle"},
		TaskID:           "task-stop",
		DesiredState:     driver.DesiredStateStopped,
		ArtifactID:       "art-1",
		ArtifactFilename: "idle",
		ArtifactSHA256:   binSHA,
		ArtifactContent:  bytes.NewReader(binBytes),
	})
	if err != nil {
		t.Fatalf("DeployBinary stopped failed: %v", err)
	}
	if res.ObservedState != driver.ObservedStateStopped {
		t.Fatalf("ObservedState = %q, want stopped", res.ObservedState)
	}

	var hasDisableNow bool
	for _, c := range rm.snapshotCmds() {
		if strings.Contains(c.Cmd, "enable --now") {
			t.Fatalf("must not run enable --now when desired_state=stopped: %s", c.Cmd)
		}
		if strings.Contains(c.Cmd, "disable --now") && strings.Contains(c.Cmd, "stackpier-idle.service") {
			hasDisableNow = true
		}
	}
	if !hasDisableNow {
		t.Fatalf("expected systemctl disable --now for desired_state=stopped")
	}
}

func TestDeploySystemdService_AndExecFallback(t *testing.T) {
	t.Run("sudo systemd_service skips releases/current and applies extra unit options", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 1000, true), nil
			case strings.Contains(cmd, "systemctl show"):
				return remote.CommandResult{Stdout: "loaded\nactive\nrunning\n", ExitCode: 0}, nil
			default:
				return remote.CommandResult{ExitCode: 0}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, rm)
		res, err := drv.DeploySystemdService(context.Background(), driver.DeploySystemdServiceRequest{
			WorkloadRef:   driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "worker"},
			TaskID:        "task-svc",
			DesiredState:  driver.DesiredStateRunning,
			ExecStart:     "/usr/local/bin/worker --threads 4",
			WorkingDir:    "/srv/worker",
			RunUser:       "worker",
			RestartPolicy: "on-failure",
			ExtraUnitOptions: map[string]string{
				"After":       "postgresql.service",
				"RestartSec":  "5s",
				"LimitNOFILE": "65536",
			},
			Env: map[string]string{"DB_PASS": "ultra-secret"},
		})
		if err != nil {
			t.Fatalf("DeploySystemdService failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateRunning {
			t.Fatalf("ObservedState = %q, want running", res.ObservedState)
		}

		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "releases/") || strings.Contains(c.Cmd, "ln -sfn") || strings.Contains(c.Cmd, "sha256sum") {
				t.Fatalf("systemd_service must skip artifact/releases/current steps: %s", c.Cmd)
			}
		}

		unitUpload, ok := rm.uploadedBySuffix("/unit.service")
		if !ok {
			t.Fatalf("expected unit.service upload")
		}
		unitText := string(unitUpload.Content)
		for _, want := range []string{
			"After=postgresql.service",
			"WorkingDirectory=/srv/worker",
			"User=worker",
			"EnvironmentFile=/opt/stackpier/workloads/worker/.env",
			"ExecStart=/usr/local/bin/worker --threads 4",
			"Restart=on-failure",
			"LimitNOFILE=65536",
			"RestartSec=5s",
			"WantedBy=multi-user.target",
		} {
			if !strings.Contains(unitText, want) {
				t.Fatalf("unit missing %q:\n%s", want, unitText)
			}
		}
		// Ensure After is placed before [Service] (in [Unit]) and RestartSec/LimitNOFILE after [Service].
		svcIdx := strings.Index(unitText, "[Service]")
		afterIdx := strings.Index(unitText, "After=postgresql.service")
		restartSecIdx := strings.Index(unitText, "RestartSec=5s")
		if !(afterIdx >= 0 && afterIdx < svcIdx && restartSecIdx > svcIdx) {
			t.Fatalf("extra unit options placed in wrong sections:\n%s", unitText)
		}
		if strings.Contains(unitText, "ultra-secret") {
			t.Fatalf("SEC-04 violated: unit contains env secret:\n%s", unitText)
		}
	})

	t.Run("executor without StreamExecutor falls back to Exec and writes output", func(t *testing.T) {
		ex := &execOnlyRemote{
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case strings.Contains(cmd, "systemctl show"):
					return remote.CommandResult{Stdout: "loaded\nactive\nrunning\n", ExitCode: 0}, nil
				default:
					return remote.CommandResult{Stdout: "exec-stdout-marker\n", Stderr: "exec-stderr-marker\n", ExitCode: 0}, nil
				}
			},
		}
		up := &mockUploaderOnly{}
		var out bytes.Buffer
		drv := driver.NewSystemdDriver(ex, up)
		res, err := drv.DeploySystemdService(context.Background(), driver.DeploySystemdServiceRequest{
			WorkloadRef:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "plain"},
			TaskID:       "task-fallback",
			DesiredState: driver.DesiredStateRunning,
			ExecStart:    "/usr/bin/plain",
			Output:       &out,
		})
		if err != nil {
			t.Fatalf("DeploySystemdService exec fallback failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateRunning {
			t.Fatalf("ObservedState = %q, want running", res.ObservedState)
		}
		if !strings.Contains(out.String(), "exec-stdout-marker") || !strings.Contains(out.String(), "exec-stderr-marker") {
			t.Fatalf("expected Exec stdout/stderr forwarded to output, got:\n%s", out.String())
		}
	})
}

func TestStartStopRestart(t *testing.T) {
	ctx := context.Background()
	actions := []struct {
		name      string
		call      func(d *driver.SystemdDriver, req driver.ControlRequest) (string, error)
		wantCmd   string
		showOut   string
		wantState string
	}{
		{
			name:      "Start",
			call:      func(d *driver.SystemdDriver, req driver.ControlRequest) (string, error) { return d.Start(ctx, req) },
			wantCmd:   "sudo -n systemctl start -- 'stackpier-demo.service'",
			showOut:   "loaded\nactive\nrunning\n",
			wantState: driver.ObservedStateRunning,
		},
		{
			name:      "Stop",
			call:      func(d *driver.SystemdDriver, req driver.ControlRequest) (string, error) { return d.Stop(ctx, req) },
			wantCmd:   "sudo -n systemctl stop -- 'stackpier-demo.service'",
			showOut:   "loaded\ninactive\ndead\n",
			wantState: driver.ObservedStateStopped,
		},
		{
			name:      "Restart",
			call:      func(d *driver.SystemdDriver, req driver.ControlRequest) (string, error) { return d.Restart(ctx, req) },
			wantCmd:   "sudo -n systemctl restart -- 'stackpier-demo.service'",
			showOut:   "loaded\nactive\nrunning\n",
			wantState: driver.ObservedStateRunning,
		},
	}

	for _, tc := range actions {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{}
			rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 1000, true), nil
				case strings.Contains(cmd, "systemctl show"):
					return remote.CommandResult{Stdout: tc.showOut, ExitCode: 0}, nil
				default:
					return remote.CommandResult{ExitCode: 0}, nil
				}
			}

			drv := driver.NewSystemdDriver(rm, nil)
			state, err := tc.call(drv, driver.ControlRequest{
				WorkloadRef: driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			})
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if state != tc.wantState {
				t.Fatalf("%s state = %q, want %q", tc.name, state, tc.wantState)
			}
			var found bool
			for _, c := range rm.snapshotCmds() {
				if c.Cmd == tc.wantCmd {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected command %q, got %+v", tc.wantCmd, rm.snapshotCmds())
			}
		})
	}

	t.Run("non-zero systemctl exit code returns error", func(t *testing.T) {
		rm := &mockStreamRemote{
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				return remote.CommandResult{Stderr: "Job for stackpier-demo.service failed.", ExitCode: 1}, nil
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.Start(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
		})
		assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
	})
}

func TestSyncStatusAndStateMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		stdout    string
		wantState string
	}{
		{"running", "loaded\nactive\nrunning\n", driver.ObservedStateRunning},
		{"active exited", "loaded\nactive\nexited\n", driver.ObservedStateRunning},
		{"stopped", "loaded\ninactive\ndead\n", driver.ObservedStateStopped},
		{"failed active state", "loaded\nfailed\nfailed\n", driver.ObservedStateFailed},
		{"failed load error", "error\ninactive\ndead\n", driver.ObservedStateFailed},
		{"failed bad setting", "bad-setting\ninactive\ndead\n", driver.ObservedStateFailed},
		{"deploying activating", "loaded\nactivating\nstart\n", driver.ObservedStateDeploying},
		{"deploying reloading", "loaded\nreloading\nreload\n", driver.ObservedStateDeploying},
		{"unknown not-found", "not-found\ninactive\ndead\n", driver.ObservedStateUnknown},
		{"key-value format", "LoadState=loaded\nActiveState=active\nSubState=running\n", driver.ObservedStateRunning},
		{"empty output", "", driver.ObservedStateUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{
				execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
					if !strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState --value") ||
						!strings.Contains(cmd, "'stackpier-demo.service'") {
						t.Fatalf("unexpected SyncStatus cmd: %s", cmd)
					}
					return remote.CommandResult{Stdout: tc.stdout, ExitCode: 0}, nil
				},
			}
			drv := driver.NewSystemdDriver(rm, nil)
			got, err := drv.SyncStatus(ctx, driver.SyncStatusRequest{
				WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			})
			if err != nil {
				t.Fatalf("SyncStatus failed: %v", err)
			}
			if got != tc.wantState {
				t.Fatalf("SyncStatus = %q, want %q", got, tc.wantState)
			}
		})
	}

	t.Run("transport errors map to AppError", func(t *testing.T) {
		errCases := []struct {
			err        error
			wantStatus int
			wantCode   string
		}{
			{&remote.HostKeyMismatchError{ExpectedFingerprint: "SHA256:a", ObservedFingerprint: "SHA256:b"}, http.StatusConflict, apperr.CodeSSHHostKeyMismatch},
			{&remote.AuthError{Message: "auth failed"}, http.StatusBadGateway, apperr.CodeSSHAuthFailed},
			{&remote.ConnectError{Message: "dial failed"}, http.StatusBadGateway, apperr.CodeSSHConnectFailed},
			{&remote.TimeoutError{Message: "timeout"}, http.StatusGatewayTimeout, apperr.CodeSSHTimeout},
		}
		for _, tc := range errCases {
			rm := &mockStreamRemote{
				execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
					return remote.CommandResult{}, tc.err
				},
			}
			drv := driver.NewSystemdDriver(rm, nil)
			_, err := drv.SyncStatus(ctx, driver.SyncStatusRequest{
				WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			})
			assertAppErr(t, err, tc.wantStatus, tc.wantCode)
		}
	})
}

func TestReadLogs(t *testing.T) {
	ctx := context.Background()

	t.Run("out of range lines rejected with zero remote calls", func(t *testing.T) {
		for _, badLines := range []int{-1, -100, 2001, 99999} {
			rm := &mockStreamRemote{}
			drv := driver.NewSystemdDriver(rm, nil)
			_, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{
				WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
				Lines:       badLines,
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			if rm.totalRemoteCalls() != 0 {
				t.Fatalf("expected 0 remote calls for lines=%d, got %d", badLines, rm.totalRemoteCalls())
			}
		}
	})

	t.Run("default 200 lines as root", func(t *testing.T) {
		rm := &mockStreamRemote{
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				want := "journalctl -u 'stackpier-demo.service' -n 200 --no-pager"
				if cmd != want {
					t.Fatalf("cmd = %q, want %q", cmd, want)
				}
				return remote.CommandResult{Stdout: "line1\nline2\n", ExitCode: 0}, nil
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		logs, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{
			WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			Lines:       0,
		})
		if err != nil || logs != "line1\nline2\n" {
			t.Fatalf("ReadLogs = %q, %v; want line1\\nline2\\n, nil", logs, err)
		}
	})

	t.Run("custom lines with sudo -n for non-root", func(t *testing.T) {
		rm := &mockStreamRemote{
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				want := "sudo -n journalctl -u 'stackpier-demo.service' -n 2000 --no-pager"
				if cmd != want {
					t.Fatalf("cmd = %q, want %q", cmd, want)
				}
				return remote.CommandResult{Stdout: "sudo-log\n", ExitCode: 0}, nil
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		logs, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{
			WorkloadRef: driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			Lines:       2000,
		})
		if err != nil || logs != "sudo-log\n" {
			t.Fatalf("ReadLogs = %q, %v; want sudo-log\\n, nil", logs, err)
		}
	})

	t.Run("boundary lines=1 and permission denied mapping", func(t *testing.T) {
		rm := &mockStreamRemote{
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if cmd != "journalctl -u 'stackpier-demo.service' -n 1 --no-pager" {
					t.Fatalf("unexpected cmd: %s", cmd)
				}
				return remote.CommandResult{Stderr: "No journal files were opened due to insufficient permissions.\n", ExitCode: 1}, nil
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{
			WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
			Lines:       1,
		})
		assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
	})
}

func TestRemove_SuccessAbsentUnitAndFailurePreservation(t *testing.T) {
	ctx := context.Background()

	t.Run("sudo remove executes full cleanup sequence", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			if strings.Contains(cmd, "CAP_SYSTEMD=") {
				return preflightResponse(true, 1000, true), nil
			}
			return remote.CommandResult{ExitCode: 0}, nil
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
		})
		if err != nil {
			t.Fatalf("Remove failed: %v", err)
		}

		wantSeq := []string{
			"sudo -n systemctl disable --now -- 'stackpier-demo.service'",
			"sudo -n rm -f -- '/etc/systemd/system/stackpier-demo.service'",
			"sudo -n systemctl daemon-reload",
			"sudo -n rm -rf -- '/opt/stackpier/workloads/demo'",
		}
		cmds := rm.snapshotCmds()
		// Skip preflight cmd at index 0.
		if len(cmds) != 1+len(wantSeq) {
			t.Fatalf("got %d commands (%+v), want %d", len(cmds), cmds, 1+len(wantSeq))
		}
		for i, want := range wantSeq {
			if cmds[i+1].Cmd != want {
				t.Fatalf("step %d cmd = %q, want %q", i, cmds[i+1].Cmd, want)
			}
		}
	})

	t.Run("absent unit tolerates disable --now not-found and cleans remaining files", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 0, true), nil
			case strings.Contains(cmd, "systemctl disable --now"):
				return remote.CommandResult{Stderr: "Failed to disable unit: Unit file stackpier-demo.service does not exist.\n", ExitCode: 1}, nil
			default:
				return remote.CommandResult{ExitCode: 0}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, nil)
		if err := drv.Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
		}); err != nil {
			t.Fatalf("Remove with absent unit should succeed, got: %v", err)
		}
		if len(rm.snapshotCmds()) != 5 {
			t.Fatalf("expected all 5 commands (preflight + 4 remove steps), got %d", len(rm.snapshotCmds()))
		}
	})

	t.Run("permission error on disable --now is NOT swallowed and stops before rm", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 1000, true), nil
			case strings.Contains(cmd, "systemctl disable --now"):
				return remote.CommandResult{Stderr: "sudo: a password is required\n", ExitCode: 1}, nil
			default:
				t.Fatalf("must not continue remove after permission error: %s", cmd)
				return remote.CommandResult{}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
		})
		assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
	})

	t.Run("remote failure during rm -rf returns error so upper layer preserves DB record", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 0, true), nil
			case strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/demo'"):
				return remote.CommandResult{Stderr: "rm: cannot remove: Device or resource busy\n", ExitCode: 1}, nil
			default:
				return remote.CommandResult{ExitCode: 0}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
		})
		if err == nil {
			t.Fatalf("expected Remove to return error when rm -rf fails")
		}
	})

	t.Run("disconnect during disable --now returns SSH_CONNECT_FAILED", func(t *testing.T) {
		rm := &mockStreamRemote{}
		rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD="):
				return preflightResponse(true, 0, true), nil
			case strings.Contains(cmd, "systemctl disable --now"):
				return remote.CommandResult{}, &remote.ConnectError{Message: "connection reset"}
			default:
				t.Fatalf("must not continue remove after disconnect: %s", cmd)
				return remote.CommandResult{}, nil
			}
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
		})
		assertAppErr(t, err, http.StatusBadGateway, apperr.CodeSSHConnectFailed)
	})
}

func TestShellQuoteAndRenderEnvFile(t *testing.T) {
	if got := driver.ShellQuote("it's $(rm -rf /)"); got != `'it'\''s $(rm -rf /)'` {
		t.Fatalf("ShellQuote = %q, want %q", got, `'it'\''s $(rm -rf /)'`)
	}
	if got := driver.ShellQuote(""); got != "''" {
		t.Fatalf("ShellQuote('') = %q, want ''", got)
	}

	envText, err := driver.RenderEnvFile(map[string]string{
		"B_KEY": `hello "world" \ $1`,
		"A_KEY": "simple",
	})
	if err != nil {
		t.Fatalf("RenderEnvFile failed: %v", err)
	}
	aIdx := strings.Index(envText, `A_KEY="simple"`)
	bIdx := strings.Index(envText, `B_KEY="hello \"world\" \\ $1"`)
	if aIdx < 0 || bIdx < 0 || aIdx >= bIdx {
		t.Fatalf("unexpected RenderEnvFile output:\n%s", envText)
	}
}
