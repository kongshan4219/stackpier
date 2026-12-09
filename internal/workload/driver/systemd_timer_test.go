package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

var timerServiceInCheck = regexp.MustCompile(`/etc/systemd/system/(stackpier-[a-z0-9-]+\.service)`)
var timerUnitInCheck = regexp.MustCompile(`/etc/systemd/system/(stackpier-[a-z0-9-]+\.timer)`)

func managedTimerIdentity(cmd string) remote.CommandResult {
	svcMatch := timerServiceInCheck.FindStringSubmatch(cmd)
	tmrMatch := timerUnitInCheck.FindStringSubmatch(cmd)
	var parts []string
	if len(svcMatch) == 2 {
		u := svcMatch[1]
		parts = append(parts, fmt.Sprintf("Id=%s\nFragmentPath=/etc/systemd/system/%s\nLoadState=loaded", u, u))
	}
	if len(tmrMatch) == 2 {
		u := tmrMatch[1]
		parts = append(parts, fmt.Sprintf("Id=%s\nFragmentPath=/etc/systemd/system/%s\nLoadState=loaded", u, u))
	}
	return remote.CommandResult{Stdout: strings.Join(parts, "\n\n") + "\n"}
}

func isTimerPreflightCheckCmd(cmd string) bool {
	return strings.Contains(cmd, "check_file") &&
		strings.Contains(cmd, "systemctl show --all -p Id") &&
		strings.Contains(cmd, ".timer")
}

func TestTimerAndComposeNamespaceValidation(t *testing.T) {
	if got := driver.ManagedTimerUnitName("backup"); got != "stackpier-backup.timer" {
		t.Fatalf("ManagedTimerUnitName = %q, want stackpier-backup.timer", got)
	}
	if got := driver.ManagedTimerUnitPath("backup"); got != "/etc/systemd/system/stackpier-backup.timer" {
		t.Fatalf("ManagedTimerUnitPath = %q, want /etc/systemd/system/stackpier-backup.timer", got)
	}
	if got := driver.ManagedComposeProjectName("webapp"); got != "stackpier-webapp" {
		t.Fatalf("ManagedComposeProjectName = %q, want stackpier-webapp", got)
	}

	t.Run("ValidateTimerNamespace valid", func(t *testing.T) {
		tns, err := driver.ValidateTimerNamespace("/opt/stackpier/", "backup-1", "", "", "")
		if err != nil {
			t.Fatalf("ValidateTimerNamespace failed: %v", err)
		}
		if tns.ManagedRoot != "/opt/stackpier" ||
			tns.Slug != "backup-1" ||
			tns.UnitName != "stackpier-backup-1.service" ||
			tns.UnitPath != "/etc/systemd/system/stackpier-backup-1.service" ||
			tns.TimerUnitName != "stackpier-backup-1.timer" ||
			tns.TimerUnitPath != "/etc/systemd/system/stackpier-backup-1.timer" ||
			tns.WorkloadDir != "/opt/stackpier/workloads/backup-1" {
			t.Fatalf("unexpected TimerNamespace: %+v", tns)
		}

		tns2, err := driver.ValidateTimerNamespace(
			"/opt/stackpier",
			"backup-1",
			"stackpier-backup-1.service",
			"stackpier-backup-1.timer",
			"/opt/stackpier/workloads/backup-1/",
		)
		if err != nil {
			t.Fatalf("explicit matching timer namespace failed: %v", err)
		}
		if tns2 != tns {
			t.Fatalf("tns2 = %+v, want %+v", tns2, tns)
		}
	})

	t.Run("ValidateTimerNamespace rejects unmanaged inputs", func(t *testing.T) {
		badCases := []struct {
			name, root, slug, svc, timer, dir string
		}{
			{"foreign service", "/opt/stackpier", "backup", "cron.service", "", ""},
			{"mismatched service slug", "/opt/stackpier", "backup", "stackpier-other.service", "", ""},
			{"foreign timer", "/opt/stackpier", "backup", "", "apt-daily.timer", ""},
			{"mismatched timer slug", "/opt/stackpier", "backup", "", "stackpier-other.timer", ""},
			{"timer with service ext", "/opt/stackpier", "backup", "", "stackpier-backup.service", ""},
			{"escaped workload dir", "/opt/stackpier", "backup", "", "", "/opt/stackpier/workloads/../etc"},
			{"foreign workload dir", "/opt/stackpier", "backup", "", "", "/etc/systemd/system"},
			{"bad managed root", "/etc", "backup", "", "", ""},
			{"bad slug", "/opt/stackpier", "Bad_Slug", "", "", ""},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := driver.ValidateTimerNamespace(tc.root, tc.slug, tc.svc, tc.timer, tc.dir)
				assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			})
		}
	})

	t.Run("ValidateComposeNamespace valid and invalid", func(t *testing.T) {
		cns, err := driver.ValidateComposeNamespace("/opt/stackpier/", "blog", "", "")
		if err != nil {
			t.Fatalf("ValidateComposeNamespace failed: %v", err)
		}
		if cns.ManagedRoot != "/opt/stackpier" ||
			cns.Slug != "blog" ||
			cns.ProjectName != "stackpier-blog" ||
			cns.WorkloadDir != "/opt/stackpier/workloads/blog" ||
			cns.ComposePath != "/opt/stackpier/workloads/blog/compose.yaml" ||
			cns.EnvPath != "/opt/stackpier/workloads/blog/.env" {
			t.Fatalf("unexpected ComposeNamespace: %+v", cns)
		}

		cns2, err := driver.ValidateComposeNamespace("/opt/stackpier", "blog", "stackpier-blog", "/opt/stackpier/workloads/blog")
		if err != nil {
			t.Fatalf("explicit matching compose namespace failed: %v", err)
		}
		if cns2 != cns {
			t.Fatalf("cns2 = %+v, want %+v", cns2, cns)
		}

		badCases := []struct {
			name, root, slug, project, dir string
		}{
			{"foreign project", "/opt/stackpier", "blog", "blog", ""},
			{"1panel project", "/opt/stackpier", "blog", "1panel-blog", ""},
			{"mismatched project slug", "/opt/stackpier", "blog", "stackpier-other", ""},
			{"escaped dir", "/opt/stackpier", "blog", "", "/opt/stackpier/workloads/blog/../other"},
			{"wrong dir", "/opt/stackpier", "blog", "", "/var/lib/docker"},
			{"bad root", "/", "blog", "", ""},
			{"bad slug", "/opt/stackpier", "-bad", "", ""},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := driver.ValidateComposeNamespace(tc.root, tc.slug, tc.project, tc.dir)
				assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			})
		}
	})
}

func TestRenderComposeEnvFile(t *testing.T) {
	t.Run("empty map", func(t *testing.T) {
		got, err := driver.RenderComposeEnvFile(nil)
		if err != nil {
			t.Fatalf("RenderComposeEnvFile(nil) failed: %v", err)
		}
		if got != "# Managed by StackPier\n" {
			t.Fatalf("got %q, want header only", got)
		}
	})

	t.Run("single quotes without apostrophe and double quotes with escaping when apostrophe present", func(t *testing.T) {
		got, err := driver.RenderComposeEnvFile(map[string]string{
			"Z_PLAIN":    "hello world",
			"A_BCRYPT":   "$2a$10$abcdef123456",
			"B_SECRET":   "$SECRET_${VAR}",
			"C_EMPTY":    "",
			"D_HASH":     `val # not comment "quoted" \tail`,
			"E_APOS":     `it's $SECRET and $2a$10$x`,
			"F_APOS_ESC": `say "it's" \path\end`,
		})
		if err != nil {
			t.Fatalf("RenderComposeEnvFile failed: %v", err)
		}
		want := strings.Join([]string{
			"# Managed by StackPier",
			`A_BCRYPT='$2a$10$abcdef123456'`,
			`B_SECRET='$SECRET_${VAR}'`,
			`C_EMPTY=''`,
			`D_HASH='val # not comment "quoted" \tail'`,
			`E_APOS="it's \$SECRET and \$2a\$10\$x"`,
			`F_APOS_ESC="say \"it's\" \\path\\end"`,
			`Z_PLAIN='hello world'`,
		}, "\n") + "\n"
		if got != want {
			t.Fatalf("RenderComposeEnvFile mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("validation errors on invalid keys and control values", func(t *testing.T) {
		badMaps := []map[string]string{
			{"": "val"},
			{"1BAD": "val"},
			{"BAD-KEY": "val"},
			{"BAD KEY": "val"},
			{"GOOD": "line1\nline2"},
			{"GOOD": "line1\rline2"},
			{"GOOD": "line1\r\nline2"},
			{"GOOD": "nul\x00byte"},
		}
		for i, env := range badMaps {
			_, err := driver.RenderComposeEnvFile(env)
			if err == nil {
				t.Fatalf("case %d: expected error for %#v", i, env)
			}
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		}
	})
}

func TestSEC03_TimerZeroRemoteCallsOnViolations(t *testing.T) {
	ctx := context.Background()

	badRefs := []struct {
		name string
		ref  driver.WorkloadRef
	}{
		{
			name: "non-stackpier service unit",
			ref:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup", UnitName: "sshd.service"},
		},
		{
			name: "non-stackpier timer unit",
			ref:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup", TimerUnitName: "systemd-tmpfiles-clean.timer"},
		},
		{
			name: "mismatched timer unit slug",
			ref:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup", TimerUnitName: "stackpier-other.timer"},
		},
		{
			name: "escaped workload dir",
			ref:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup", WorkloadDir: "/opt/stackpier/workloads/../etc"},
		},
		{
			name: "foreign workload dir",
			ref:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup", WorkloadDir: "/var/tmp/backup"},
		},
	}

	for _, tc := range badRefs {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{customCheck: true}
			drv := driver.NewSystemdDriver(rm, nil)

			_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
				WorkloadRef: tc.ref,
				ExecStart:   "/usr/bin/true",
				OnCalendars: []string{"daily"},
			})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.StartTimer(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.StopTimer(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.TriggerTimer(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			_, err = drv.SyncTimerStatus(ctx, driver.SyncStatusRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			err = drv.RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: tc.ref})
			assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

			if rm.totalRemoteCalls() != 0 {
				t.Fatalf("expected 0 remote calls on SEC-03 violation, got %d", rm.totalRemoteCalls())
			}
		})
	}

	t.Run("invalid deploy inputs reject before remote calls", func(t *testing.T) {
		validRef := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup"}
		badDeploys := []struct {
			name string
			req  driver.DeploySystemdTimerRequest
		}{
			{
				name: "empty OnCalendars",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true"},
			},
			{
				name: "blank OnCalendar",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true", OnCalendars: []string{"   "}},
			},
			{
				name: "newline injection in OnCalendar",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true", OnCalendars: []string{"daily\nUnit=sshd.service"}},
			},
			{
				name: "trailing backslash in OnCalendar",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true", OnCalendars: []string{`daily\`}},
			},
			{
				name: "missing exec_start and script_content",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, OnCalendars: []string{"daily"}},
			},
			{
				name: "whitespace-only script_content",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ScriptContent: " \r\n\t ", OnCalendars: []string{"daily"}},
			},
			{
				name: "NUL byte in script_content",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ScriptContent: "echo \x00hi", OnCalendars: []string{"daily"}},
			},
			{
				name: "privilege prefix in exec_start",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "+/bin/true", OnCalendars: []string{"daily"}},
			},
			{
				name: "invalid desired_state",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true", OnCalendars: []string{"daily"}, DesiredState: "running"},
			},
			{
				name: "newline in description",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true", OnCalendars: []string{"daily"}, Description: "ok\nExecStart=/evil"},
			},
			{
				name: "trailing backslash in description",
				req:  driver.DeploySystemdTimerRequest{WorkloadRef: validRef, ExecStart: "/bin/true", OnCalendars: []string{"daily"}, Description: `ok\`},
			},
		}

		for _, tc := range badDeploys {
			t.Run(tc.name, func(t *testing.T) {
				rm := &mockStreamRemote{customCheck: true}
				beforeCalled := false
				tc.req.BeforeMutation = func() error {
					beforeCalled = true
					return nil
				}
				drv := driver.NewSystemdDriver(rm, nil)
				_, err := drv.DeploySystemdTimer(ctx, tc.req)
				assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				if beforeCalled {
					t.Fatal("BeforeMutation should not have been called")
				}
				if rm.totalRemoteCalls() != 0 {
					t.Fatalf("expected 0 remote calls, got %d", rm.totalRemoteCalls())
				}
			})
		}
	})
}

func TestDeploySystemdTimer_CalendarValidationBeforeMutation(t *testing.T) {
	ctx := context.Background()
	ref := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "backup"}

	t.Run("invalid OnCalendar fails with 400 VALIDATION_ERROR before BeforeMutation and staging", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				if strings.Contains(cmd, "systemd-analyze calendar --") {
					return remote.CommandResult{
						Stderr:   "Failed to parse calendar specification 'not-a-valid-schedule': Invalid argument",
						ExitCode: 1,
					}, nil
				}
				return remote.CommandResult{ExitCode: 0}, nil
			},
		}
		beforeCalled := false
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef: ref,
			ExecStart:   "/usr/bin/backup",
			OnCalendars: []string{"not-a-valid-schedule"},
			BeforeMutation: func() error {
				beforeCalled = true
				return nil
			},
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["field"] != "spec.schedule" {
			t.Fatalf("details.field = %v, want spec.schedule", details["field"])
		}
		if beforeCalled {
			t.Fatal("BeforeMutation must not be called when systemd-analyze calendar fails")
		}
		if rm.uploadCalls != 0 {
			t.Fatalf("expected 0 uploads, got %d", rm.uploadCalls)
		}
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "stackpier-stage-") || strings.Contains(c.Cmd, "mkdir") || strings.Contains(c.Cmd, "install") {
				t.Fatalf("unexpected mutating command executed after failed calendar validation: %s", c.Cmd)
			}
		}
	})

	t.Run("second OnCalendar expression fails before mutation", func(t *testing.T) {
		var validated []string
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				if strings.Contains(cmd, "systemd-analyze calendar --") {
					validated = append(validated, cmd)
					if strings.Contains(cmd, "bad-second") {
						return remote.CommandResult{Stderr: "Failed to parse calendar specification", ExitCode: 1}, nil
					}
					return remote.CommandResult{Stdout: "Normalized form: *-*-* 00:00:00\n", ExitCode: 0}, nil
				}
				return remote.CommandResult{}, nil
			},
		}
		beforeCalled := false
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef: ref,
			ExecStart:   "/usr/bin/backup",
			OnCalendars: []string{"daily", "bad-second"},
			BeforeMutation: func() error {
				beforeCalled = true
				return nil
			},
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["field"] != "spec.schedule" {
			t.Fatalf("details.field = %v, want spec.schedule", details["field"])
		}
		if len(validated) != 2 {
			t.Fatalf("expected 2 systemd-analyze calls, got %d", len(validated))
		}
		if beforeCalled || rm.uploadCalls != 0 {
			t.Fatalf("beforeCalled=%v uploads=%d, want false and 0", beforeCalled, rm.uploadCalls)
		}
	})

	t.Run("missing systemd-analyze maps to REMOTE_PERMISSION_DENIED not VALIDATION_ERROR", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				if strings.Contains(cmd, "systemd-analyze calendar --") {
					return remote.CommandResult{
						Stderr:   "sh: 1: systemd-analyze: not found",
						ExitCode: 127,
					}, nil
				}
				return remote.CommandResult{}, nil
			},
		}
		beforeCalled := false
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef: ref,
			ExecStart:   "/usr/bin/backup",
			OnCalendars: []string{"daily"},
			BeforeMutation: func() error {
				beforeCalled = true
				return nil
			},
		})
		assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
		if beforeCalled || rm.uploadCalls != 0 {
			t.Fatalf("beforeCalled=%v uploads=%d, want false and 0", beforeCalled, rm.uploadCalls)
		}
	})

	t.Run("invalid OnCalendar echoing permission or missing-binary phrases still returns 400 VALIDATION_ERROR", func(t *testing.T) {
		cases := []struct {
			name   string
			expr   string
			stderr string
		}{
			{
				name:   "echoes permission denied",
				expr:   "permission denied",
				stderr: "Failed to parse calendar specification 'permission denied': Invalid argument",
			},
			{
				name:   "echoes access denied",
				expr:   "access denied",
				stderr: "Failed to parse calendar specification 'access denied': Invalid argument",
			},
			{
				name:   "echoes systemd-analyze not found",
				expr:   "systemd-analyze: not found",
				stderr: "Failed to parse calendar specification 'systemd-analyze: not found': Invalid argument",
			},
			{
				name:   "echoes system not booted with systemd",
				expr:   "system has not been booted with systemd",
				stderr: "Failed to parse calendar specification 'system has not been booted with systemd': Invalid argument",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rm := &mockStreamRemote{
					customCheck: true,
					execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
						if strings.Contains(cmd, "CAP_SYSTEMD=") {
							return preflightResponse(true, 0, true), nil
						}
						if strings.Contains(cmd, "systemd-analyze calendar --") {
							return remote.CommandResult{
								Stderr:   tc.stderr,
								ExitCode: 1,
							}, nil
						}
						return remote.CommandResult{}, nil
					},
				}
				beforeCalled := false
				drv := driver.NewSystemdDriver(rm, nil)
				_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
					WorkloadRef: ref,
					ExecStart:   "/usr/bin/backup",
					OnCalendars: []string{tc.expr},
					BeforeMutation: func() error {
						beforeCalled = true
						return nil
					},
				})
				appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				details, _ := appErr.Details.(map[string]any)
				if details["field"] != "spec.schedule" {
					t.Fatalf("details.field = %v, want spec.schedule", details["field"])
				}
				if beforeCalled || rm.uploadCalls != 0 {
					t.Fatalf("beforeCalled=%v uploads=%d, want false and 0", beforeCalled, rm.uploadCalls)
				}
			})
		}
	})

	t.Run("exit 126/127 and non-parse permission or missing errors map to REMOTE_PERMISSION_DENIED", func(t *testing.T) {
		cases := []struct {
			name     string
			expr     string
			stderr   string
			exitCode int
		}{
			{
				name:     "exit 126 permission denied",
				expr:     "daily",
				stderr:   "sh: 1: systemd-analyze: Permission denied",
				exitCode: 126,
			},
			{
				name:     "exit 126 takes precedence even when stderr contains parse phrase",
				expr:     "failed to parse calendar specification",
				stderr:   "sh: 1: systemd-analyze: Permission denied (failed to parse calendar specification)",
				exitCode: 126,
			},
			{
				name:     "exit 127 takes precedence even when stderr contains parse phrase",
				expr:     "failed to parse calendar specification",
				stderr:   "sh: 1: systemd-analyze: not found (failed to parse calendar specification)",
				exitCode: 127,
			},
			{
				name:     "exit 1 non-parse permission denied",
				expr:     "daily",
				stderr:   "Access denied",
				exitCode: 1,
			},
			{
				name:     "exit 1 non-parse sudo password required",
				expr:     "daily",
				stderr:   "sudo: a password is required",
				exitCode: 1,
			},
			{
				name:     "exit 1 non-parse systemd not booted",
				expr:     "daily",
				stderr:   "System has not been booted with systemd as init system (PID 1). Can't operate.",
				exitCode: 1,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rm := &mockStreamRemote{
					customCheck: true,
					execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
						if strings.Contains(cmd, "CAP_SYSTEMD=") {
							return preflightResponse(true, 0, true), nil
						}
						if strings.Contains(cmd, "systemd-analyze calendar --") {
							return remote.CommandResult{
								Stderr:   tc.stderr,
								ExitCode: tc.exitCode,
							}, nil
						}
						return remote.CommandResult{}, nil
					},
				}
				beforeCalled := false
				drv := driver.NewSystemdDriver(rm, nil)
				_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
					WorkloadRef: ref,
					ExecStart:   "/usr/bin/backup",
					OnCalendars: []string{tc.expr},
					BeforeMutation: func() error {
						beforeCalled = true
						return nil
					},
				})
				assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
				if beforeCalled || rm.uploadCalls != 0 {
					t.Fatalf("beforeCalled=%v uploads=%d, want false and 0", beforeCalled, rm.uploadCalls)
				}
			})
		}
	})
}

func TestDeploySystemdTimer_SingleAndMultiOnCalendar(t *testing.T) {
	ctx := context.Background()

	t.Run("single OnCalendar enabled with root target", func(t *testing.T) {
		var order []string
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					order = append(order, "preflight")
					return preflightResponse(true, 0, true), nil
				case strings.Contains(cmd, "systemd-analyze calendar --"):
					order = append(order, "calendar")
					return remote.CommandResult{Stdout: "Normalized form: *-*-* 00:00:00\n"}, nil
				case isTimerPreflightCheckCmd(cmd):
					order = append(order, "checkManagedTimer")
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "mkdir -m 0700"):
					order = append(order, "createStage")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl daemon-reload"):
					order = append(order, "daemon-reload")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl enable --now --"):
					order = append(order, "enable-timer")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-backup.timer'"):
					order = append(order, "query-timer")
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=active\nSubState=waiting\n"}, nil
				case strings.Contains(cmd, "rm -rf -- '/tmp/stackpier-stage-"):
					order = append(order, "cleanup-stage")
					return remote.CommandResult{}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		var outBuf bytes.Buffer
		drv := driver.NewSystemdDriver(rm, nil)
		res, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef: driver.WorkloadRef{
				Target:      rootTarget(),
				ManagedRoot: "/opt/stackpier",
				Slug:        "backup",
			},
			BeforeMutation: func() error {
				order = append(order, "beforeMutation")
				return nil
			},
			TaskID:       "task-timer-1",
			Description:  "Nightly backup",
			DesiredState: driver.DesiredStateEnabled,
			ExecStart:    "/usr/local/bin/backup --full",
			OnCalendars:  []string{"daily"},
			Persistent:   true,
			WorkingDir:   "/var/backups",
			RunUser:      "backupuser",
			Env:          map[string]string{"DB_SECRET": "top-secret-$value"},
			Output:       &outBuf,
		})
		if err != nil {
			t.Fatalf("DeploySystemdTimer failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateEnabled {
			t.Fatalf("ObservedState = %q, want %q", res.ObservedState, driver.ObservedStateEnabled)
		}
		if res.Namespace.UnitName != "stackpier-backup.service" || res.Namespace.WorkloadDir != "/opt/stackpier/workloads/backup" {
			t.Fatalf("unexpected Namespace: %+v", res.Namespace)
		}

		// Verify strict ordering: preflight -> calendar -> checkManagedTimer -> beforeMutation -> createStage -> ... -> daemon-reload -> checkManagedTimer -> enable-timer -> query-timer -> cleanup-stage
		wantOrder := []string{"preflight", "calendar", "checkManagedTimer", "beforeMutation", "createStage", "daemon-reload", "checkManagedTimer", "enable-timer", "query-timer", "cleanup-stage"}
		if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
			t.Fatalf("step order = %v, want %v", order, wantOrder)
		}

		// Verify .env upload & 0600 install
		envUp, ok := rm.uploadedBySuffix("/env")
		if !ok {
			t.Fatal("expected .env upload")
		}
		if !strings.Contains(string(envUp.Content), `DB_SECRET="top-secret-$value"`) {
			t.Fatalf("unexpected .env content:\n%s", string(envUp.Content))
		}

		// Verify .service unit (Type=oneshot, EnvironmentFile, no plaintext env SEC-04)
		svcUp, ok := rm.uploadedBySuffix("/unit.service")
		if !ok {
			t.Fatal("expected unit.service upload")
		}
		svcStr := string(svcUp.Content)
		for _, wantLine := range []string{
			"[Unit]",
			"Description=Nightly backup",
			"[Service]",
			"Type=oneshot",
			"WorkingDirectory=/var/backups",
			"User=backupuser",
			"EnvironmentFile=/opt/stackpier/workloads/backup/.env",
			"ExecStart=/usr/local/bin/backup --full",
		} {
			if !strings.Contains(svcStr, wantLine) {
				t.Fatalf("service unit missing %q:\n%s", wantLine, svcStr)
			}
		}
		if strings.Contains(svcStr, "top-secret-$value") || strings.Contains(svcStr, "DB_SECRET") {
			t.Fatalf("SEC-04 violation: service unit leaked env secret:\n%s", svcStr)
		}

		// Verify .timer unit
		tmrUp, ok := rm.uploadedBySuffix("/unit.timer")
		if !ok {
			t.Fatal("expected unit.timer upload")
		}
		tmrStr := string(tmrUp.Content)
		for _, wantLine := range []string{
			"[Unit]",
			"Description=Nightly backup",
			"[Timer]",
			"OnCalendar=daily",
			"Persistent=true",
			"Unit=stackpier-backup.service",
			"[Install]",
			"WantedBy=timers.target",
		} {
			if !strings.Contains(tmrStr, wantLine) {
				t.Fatalf("timer unit missing %q:\n%s", wantLine, tmrStr)
			}
		}

		// Verify SEC-04 output redaction & command flags
		if strings.Contains(outBuf.String(), "top-secret-$value") {
			t.Fatalf("SEC-04 violation: deploy output leaked env secret: %s", outBuf.String())
		}
		var hasEnv0600, hasSvc0644, hasTmr0644, hasEnableNow bool
		for _, c := range rm.snapshotCmds() {
			assertHasLCAllC(t, c.Cmd)
			if strings.Contains(c.Cmd, "install -m 0600") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/backup/.env") {
				hasEnv0600 = true
			}
			if strings.Contains(c.Cmd, "install -m 0644") && strings.Contains(c.Cmd, "/etc/systemd/system/stackpier-backup.service") {
				hasSvc0644 = true
			}
			if strings.Contains(c.Cmd, "install -m 0644") && strings.Contains(c.Cmd, "/etc/systemd/system/stackpier-backup.timer") {
				hasTmr0644 = true
			}
			if strings.Contains(c.Cmd, "systemctl enable --now -- 'stackpier-backup.timer'") {
				hasEnableNow = true
			}
		}
		if !hasEnv0600 || !hasSvc0644 || !hasTmr0644 || !hasEnableNow {
			t.Fatalf("missing expected install/enable cmds: env0600=%v svc0644=%v tmr0644=%v enableNow=%v", hasEnv0600, hasSvc0644, hasTmr0644, hasEnableNow)
		}
	})

	t.Run("multi OnCalendar disabled with sudo target", func(t *testing.T) {
		var calendarCmds []string
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 1000, true), nil
				case strings.Contains(cmd, "systemd-analyze calendar --"):
					calendarCmds = append(calendarCmds, cmd)
					return remote.CommandResult{Stdout: "Normalized form: ok\n"}, nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-multi.timer'"):
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		res, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef: driver.WorkloadRef{
				Target:      sudoTarget(),
				ManagedRoot: "/opt/stackpier",
				Slug:        "multi",
			},
			DesiredState: driver.DesiredStateDisabled,
			ExecStart:    "/usr/bin/echo multi",
			OnCalendars:  []string{"*-01-15 03:00:00", "Mon *-01-* 03:00:00"},
			Persistent:   false,
		})
		if err != nil {
			t.Fatalf("DeploySystemdTimer multi failed: %v", err)
		}
		if res.ObservedState != driver.ObservedStateDisabled {
			t.Fatalf("ObservedState = %q, want %q", res.ObservedState, driver.ObservedStateDisabled)
		}
		if len(calendarCmds) != 2 {
			t.Fatalf("expected 2 calendar validation commands, got %d: %v", len(calendarCmds), calendarCmds)
		}

		tmrUp, ok := rm.uploadedBySuffix("/unit.timer")
		if !ok {
			t.Fatal("expected unit.timer upload")
		}
		tmrStr := string(tmrUp.Content)
		for _, wantLine := range []string{
			"OnCalendar=*-01-15 03:00:00",
			"OnCalendar=Mon *-01-* 03:00:00",
			"Persistent=false",
			"Unit=stackpier-multi.service",
			"WantedBy=timers.target",
		} {
			if !strings.Contains(tmrStr, wantLine) {
				t.Fatalf("multi timer unit missing %q:\n%s", wantLine, tmrStr)
			}
		}

		var hasDisableNow, hasStageCleanup bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "sudo -n systemctl disable --now -- 'stackpier-multi.timer'") {
				hasDisableNow = true
			}
			if strings.Contains(c.Cmd, "rm -rf -- '/tmp/stackpier-stage-") {
				hasStageCleanup = true
			}
		}
		if !hasDisableNow || !hasStageCleanup {
			t.Fatalf("disableNow=%v stageCleanup=%v, want both true", hasDisableNow, hasStageCleanup)
		}
	})

	t.Run("midway failure cleans up staging directory (SEC-04)", func(t *testing.T) {
		var cleanedStage bool
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 1000, true), nil
				case strings.Contains(cmd, "systemd-analyze calendar --"):
					return remote.CommandResult{Stdout: "ok\n"}, nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "/etc/systemd/system/stackpier-fail.timer"):
					return remote.CommandResult{Stderr: "disk full", ExitCode: 1}, nil
				case strings.Contains(cmd, "rm -rf -- '/tmp/stackpier-stage-"):
					cleanedStage = true
					return remote.CommandResult{}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef: driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "fail"},
			ExecStart:   "/usr/bin/true",
			OnCalendars: []string{"daily"},
		})
		if err == nil {
			t.Fatal("expected midway deploy failure")
		}
		if !cleanedStage {
			t.Fatal("SEC-04 violation: staging directory was not cleaned up on midway failure")
		}
	})

	t.Run("BeforeMutation error aborts before stage creation", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				if strings.Contains(cmd, "systemd-analyze calendar --") {
					return remote.CommandResult{Stdout: "ok\n"}, nil
				}
				if isTimerPreflightCheckCmd(cmd) {
					return managedTimerIdentity(cmd), nil
				}
				return remote.CommandResult{}, nil
			},
		}
		sentinel := errors.New("abort before mutation")
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef:    driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "abort"},
			ExecStart:      "/usr/bin/true",
			OnCalendars:    []string{"daily"},
			BeforeMutation: func() error { return sentinel },
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want sentinel", err)
		}
		if rm.uploadCalls != 0 {
			t.Fatalf("expected 0 uploads, got %d", rm.uploadCalls)
		}
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "stackpier-stage-") {
				t.Fatalf("unexpected staging command after BeforeMutation error: %s", c.Cmd)
			}
		}
	})

	t.Run("observed state mismatch after deploy returns error", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case strings.Contains(cmd, "systemd-analyze calendar --"):
					return remote.CommandResult{Stdout: "ok\n"}, nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-mismatch.timer'"):
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef:  driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "mismatch"},
			DesiredState: driver.DesiredStateEnabled,
			ExecStart:    "/usr/bin/true",
			OnCalendars:  []string{"daily"},
		})
		assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
	})
}

func TestDeploySystemdTimer_ScriptContentHandling(t *testing.T) {
	ctx := context.Background()

	newOKMock := func(slug string) *mockStreamRemote {
		return &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case strings.Contains(cmd, "systemd-analyze calendar --"):
					return remote.CommandResult{Stdout: "ok\n"}, nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-"+slug+".timer'"):
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=active\nSubState=waiting\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}
	}

	t.Run("CRLF without shebang normalizes to LF and uses /bin/sh", func(t *testing.T) {
		rm := newOKMock("job1")
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef:   driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "job1"},
			ScriptContent: "echo line1\r\necho line2\r\n",
			OnCalendars:   []string{"hourly"},
			Persistent:    true,
		})
		if err != nil {
			t.Fatalf("DeploySystemdTimer failed: %v", err)
		}

		scriptUp, ok := rm.uploadedBySuffix("/run.sh")
		if !ok {
			t.Fatal("expected run.sh upload")
		}
		if string(scriptUp.Content) != "echo line1\necho line2\n" {
			t.Fatalf("run.sh content = %q, want LF-normalized script", string(scriptUp.Content))
		}

		var installed0755 bool
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "install -m 0755") && strings.Contains(c.Cmd, "/opt/stackpier/workloads/job1/run.sh") {
				installed0755 = true
			}
		}
		if !installed0755 {
			t.Fatal("expected run.sh to be installed with mode 0755")
		}

		svcUp, ok := rm.uploadedBySuffix("/unit.service")
		if !ok {
			t.Fatal("expected unit.service upload")
		}
		if !strings.Contains(string(svcUp.Content), "ExecStart=/bin/sh /opt/stackpier/workloads/job1/run.sh\n") {
			t.Fatalf("expected /bin/sh ExecStart, got:\n%s", string(svcUp.Content))
		}
	})

	t.Run("CRLF with shebang normalizes to LF and invokes run.sh directly", func(t *testing.T) {
		rm := newOKMock("job2")
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef:   driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "job2"},
			ScriptContent: "#!/usr/bin/env bash\r\nset -euo pipefail\r\necho ok\r\n",
			OnCalendars:   []string{"hourly"},
			Persistent:    true,
		})
		if err != nil {
			t.Fatalf("DeploySystemdTimer failed: %v", err)
		}

		scriptUp, ok := rm.uploadedBySuffix("/run.sh")
		if !ok {
			t.Fatal("expected run.sh upload")
		}
		if strings.ContainsRune(string(scriptUp.Content), '\r') {
			t.Fatalf("run.sh still contains CR: %q", string(scriptUp.Content))
		}
		if string(scriptUp.Content) != "#!/usr/bin/env bash\nset -euo pipefail\necho ok\n" {
			t.Fatalf("run.sh content = %q", string(scriptUp.Content))
		}

		svcUp, ok := rm.uploadedBySuffix("/unit.service")
		if !ok {
			t.Fatal("expected unit.service upload")
		}
		if !strings.Contains(string(svcUp.Content), "ExecStart=/opt/stackpier/workloads/job2/run.sh\n") {
			t.Fatalf("expected direct run.sh ExecStart, got:\n%s", string(svcUp.Content))
		}
	})

	t.Run("updating from script to exec_start cleans stale run.sh after daemon-reload", func(t *testing.T) {
		rm := newOKMock("job3")
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef:   driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "job3"},
			ExecStart:     "/usr/bin/echo updated",
			ScriptContent: "",
			OnCalendars:   []string{"hourly"},
			Persistent:    true,
		})
		if err != nil {
			t.Fatalf("DeploySystemdTimer failed: %v", err)
		}

		if _, ok := rm.uploadedBySuffix("/run.sh"); ok {
			t.Fatal("did not expect run.sh upload when ScriptContent is empty")
		}

		cmds := rm.snapshotCmds()
		svcInstallIdx := -1
		daemonReloadIdx := -1
		rmStaleIdx := -1
		for i, c := range cmds {
			if strings.Contains(c.Cmd, "install -m 0644") && strings.Contains(c.Cmd, "/etc/systemd/system/stackpier-job3.service") {
				svcInstallIdx = i
			}
			if strings.Contains(c.Cmd, "systemctl daemon-reload") {
				daemonReloadIdx = i
			}
			if strings.Contains(c.Cmd, "rm -f -- '/opt/stackpier/workloads/job3/run.sh'") {
				rmStaleIdx = i
			}
		}
		if svcInstallIdx == -1 || daemonReloadIdx == -1 || rmStaleIdx == -1 {
			t.Fatalf("missing expected commands: svcInstallIdx=%d daemonReloadIdx=%d rmStaleIdx=%d cmds=%+v", svcInstallIdx, daemonReloadIdx, rmStaleIdx, cmds)
		}
		if !(svcInstallIdx < daemonReloadIdx && daemonReloadIdx < rmStaleIdx) {
			t.Fatalf("expected stale run.sh removal after service install and daemon-reload: svcInstallIdx=%d daemonReloadIdx=%d rmStaleIdx=%d", svcInstallIdx, daemonReloadIdx, rmStaleIdx)
		}

		svcUp, ok := rm.uploadedBySuffix("/unit.service")
		if !ok {
			t.Fatal("expected unit.service upload")
		}
		if !strings.Contains(string(svcUp.Content), "ExecStart=/usr/bin/echo updated\n") {
			t.Fatalf("expected ExecStart=/usr/bin/echo updated, got:\n%s", string(svcUp.Content))
		}
	})

	t.Run("does not remove stale run.sh when unit install or daemon-reload fails", func(t *testing.T) {
		failCases := []struct {
			name         string
			failContains string
		}{
			{
				name:         "service unit install fails",
				failContains: "/etc/systemd/system/stackpier-jobfail.service",
			},
			{
				name:         "timer unit install fails",
				failContains: "/etc/systemd/system/stackpier-jobfail.timer",
			},
			{
				name:         "daemon-reload fails",
				failContains: "systemctl daemon-reload",
			},
		}

		for _, tc := range failCases {
			t.Run(tc.name, func(t *testing.T) {
				var cleanedStage bool
				rm := &mockStreamRemote{
					customCheck: true,
					execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
						switch {
						case strings.Contains(cmd, "CAP_SYSTEMD="):
							return preflightResponse(true, 0, true), nil
						case strings.Contains(cmd, "systemd-analyze calendar --"):
							return remote.CommandResult{Stdout: "ok\n"}, nil
						case isTimerPreflightCheckCmd(cmd):
							return managedTimerIdentity(cmd), nil
						case strings.Contains(cmd, tc.failContains):
							return remote.CommandResult{Stderr: "simulated failure", ExitCode: 1}, nil
						case strings.Contains(cmd, "rm -rf -- '/tmp/stackpier-stage-"):
							cleanedStage = true
							return remote.CommandResult{}, nil
						default:
							return remote.CommandResult{}, nil
						}
					},
				}

				drv := driver.NewSystemdDriver(rm, nil)
				_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
					WorkloadRef:   driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "jobfail"},
					ExecStart:     "/usr/bin/echo updated",
					ScriptContent: "",
					OnCalendars:   []string{"hourly"},
					Persistent:    true,
				})
				if err == nil {
					t.Fatalf("expected deploy failure when %s", tc.name)
				}
				if !cleanedStage {
					t.Fatal("expected staging directory cleanup on failure")
				}
				for _, c := range rm.snapshotCmds() {
					if strings.Contains(c.Cmd, "rm -f -- '/opt/stackpier/workloads/jobfail/run.sh'") {
						t.Fatalf("must not delete stale run.sh before %s succeeds; executed: %s", tc.name, c.Cmd)
					}
				}
			})
		}
	})

	// The old script can still be needed if the installed replacement cannot
	// be activated and verified. A cleanup error after activation is different:
	// the timer is live, but the deploy must not report complete success.
	for _, tc := range []struct{ fault, wantSteps, detailKey, detailValue string }{
		{"foreign timer after reload", "reload,identity,stage cleanup", "reason", "unmanaged_unit"},
		{"state query fails", "reload,identity,enable,observe,stage cleanup", "step", "systemctl show"},
		{"stale script removal fails", "reload,identity,enable,observe,remove script,stage cleanup", "step", "remove stale run.sh"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			rm := newOKMock("job")
			base := rm.execFn
			var steps []string
			rm.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.HasSuffix(cmd, "systemctl daemon-reload"):
					steps = append(steps, "reload")
				case isTimerPreflightCheckCmd(cmd) && len(steps) > 0:
					steps = append(steps, "identity")
					if tc.fault == "foreign timer after reload" {
						r := managedTimerIdentity(cmd)
						r.Stdout = strings.Replace(r.Stdout, "/etc/systemd/system/stackpier-job.timer", "/usr/lib/systemd/system/stackpier-job.timer", 1)
						return r, nil
					}
				case strings.Contains(cmd, "systemctl enable --now -- 'stackpier-job.timer'"):
					steps = append(steps, "enable")
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-job.timer'"):
					steps = append(steps, "observe")
					if tc.fault == "state query fails" {
						return remote.CommandResult{ExitCode: 1, Stderr: "Failed to connect to bus"}, nil
					}
				case strings.Contains(cmd, "rm -f -- '/opt/stackpier/workloads/job/run.sh'"):
					steps = append(steps, "remove script")
					return remote.CommandResult{ExitCode: 1, Stderr: "read-only filesystem"}, nil
				case strings.Contains(cmd, "rm -rf -- '/tmp/stackpier-stage-job-update-"):
					steps = append(steps, "stage cleanup")
				}
				return base(ctx, target, cmd)
			}
			res, err := driver.NewSystemdDriver(rm, nil).DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
				WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "job"},
				TaskID:      "job-update", ExecStart: "/usr/bin/true", OnCalendars: []string{"hourly"},
			})
			status, code := http.StatusInternalServerError, apperr.CodeInternalError
			if tc.fault == "foreign timer after reload" {
				status, code = http.StatusBadRequest, apperr.CodeValidationError
			}
			app := assertAppErr(t, err, status, code)
			details, _ := app.Details.(map[string]any)
			if details[tc.detailKey] != tc.detailValue || res.ObservedState != "" || strings.Join(steps, ",") != tc.wantSteps {
				t.Fatalf("details=%v state=%q steps=%v, want %s", details, res.ObservedState, steps, tc.wantSteps)
			}
		})
	}

	t.Run("both exec_start and script_content writes run.sh and honors explicit exec_start", func(t *testing.T) {
		rm := newOKMock("job4")
		drv := driver.NewSystemdDriver(rm, nil)
		_, err := drv.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			WorkloadRef:   driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "job4"},
			ExecStart:     "/bin/bash /opt/stackpier/workloads/job4/run.sh --flag",
			ScriptContent: "echo flagged\r\n",
			OnCalendars:   []string{"hourly"},
			Persistent:    true,
		})
		if err != nil {
			t.Fatalf("DeploySystemdTimer failed: %v", err)
		}

		scriptUp, ok := rm.uploadedBySuffix("/run.sh")
		if !ok {
			t.Fatal("expected run.sh upload")
		}
		if string(scriptUp.Content) != "echo flagged\n" {
			t.Fatalf("run.sh content = %q, want LF-normalized", string(scriptUp.Content))
		}
		svcUp, ok := rm.uploadedBySuffix("/unit.service")
		if !ok {
			t.Fatal("expected unit.service upload")
		}
		if !strings.Contains(string(svcUp.Content), "ExecStart=/bin/bash /opt/stackpier/workloads/job4/run.sh --flag\n") {
			t.Fatalf("unexpected service unit:\n%s", string(svcUp.Content))
		}
	})
}

func TestTimerControl_StartStopTriggerAndSync(t *testing.T) {
	ctx := context.Background()
	ref := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"}

	t.Run("StartTimer enables and starts .timer", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-demo.timer'"):
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=active\nSubState=waiting\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		state, err := drv.StartTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
		if err != nil {
			t.Fatalf("StartTimer failed: %v", err)
		}
		if state != driver.ObservedStateEnabled {
			t.Fatalf("state = %q, want %q", state, driver.ObservedStateEnabled)
		}
		var found bool
		for _, c := range rm.snapshotCmds() {
			assertHasLCAllC(t, c.Cmd)
			if c.Cmd == "LC_ALL=C systemctl enable --now -- 'stackpier-demo.timer'" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected enable --now command, got %+v", rm.snapshotCmds())
		}
	})

	t.Run("StopTimer disables and stops .timer", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-demo.timer'"):
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		state, err := drv.StopTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
		if err != nil {
			t.Fatalf("StopTimer failed: %v", err)
		}
		if state != driver.ObservedStateDisabled {
			t.Fatalf("state = %q, want %q", state, driver.ObservedStateDisabled)
		}
		var found bool
		for _, c := range rm.snapshotCmds() {
			if c.Cmd == "LC_ALL=C systemctl disable --now -- 'stackpier-demo.timer'" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected disable --now command, got %+v", rm.snapshotCmds())
		}
	})

	t.Run("TriggerTimer starts .service and queries .timer state", func(t *testing.T) {
		var startedService, queriedTimer, queriedService bool
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case cmd == "LC_ALL=C systemctl start -- 'stackpier-demo.service'":
					startedService = true
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-demo.timer'"):
					queriedTimer = true
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=active\nSubState=waiting\n"}, nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-demo.service'"):
					queriedService = true
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		state, err := drv.TriggerTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
		if err != nil {
			t.Fatalf("TriggerTimer failed: %v", err)
		}
		if !startedService {
			t.Fatal("expected TriggerTimer to start stackpier-demo.service")
		}
		if !queriedTimer || queriedService {
			t.Fatalf("queriedTimer=%v queriedService=%v, want true and false", queriedTimer, queriedService)
		}
		if state != driver.ObservedStateEnabled {
			t.Fatalf("TriggerTimer state = %q, want %q", state, driver.ObservedStateEnabled)
		}
	})

	t.Run("TriggerTimer on disabled timer preserves disabled state", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl show -p LoadState -p ActiveState -p SubState -- 'stackpier-demo.timer'"):
					return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\n"}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}
		drv := driver.NewSystemdDriver(rm, nil)
		state, err := drv.TriggerTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
		if err != nil {
			t.Fatalf("TriggerTimer failed: %v", err)
		}
		if state != driver.ObservedStateDisabled {
			t.Fatalf("state = %q, want %q", state, driver.ObservedStateDisabled)
		}
	})

	t.Run("SyncTimerStatus queries .timer and enforces managed identity", func(t *testing.T) {
		cases := []struct {
			name      string
			stdout    string
			exitCode  int
			wantState string
			wantErr   bool
		}{
			{
				name:      "enabled",
				stdout:    "Id=stackpier-demo.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\nActiveState=active\nSubState=waiting\n",
				wantState: driver.ObservedStateEnabled,
			},
			{
				name:      "disabled",
				stdout:    "Id=stackpier-demo.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\nActiveState=inactive\nSubState=dead\n",
				wantState: driver.ObservedStateDisabled,
			},
			{
				name:      "not-found",
				stdout:    "Id=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\nActiveState=inactive\nSubState=dead\n",
				exitCode:  4,
				wantState: driver.ObservedStateUnknown,
			},
			{
				name:    "foreign fragment rejected",
				stdout:  "Id=stackpier-demo.timer\nFragmentPath=/lib/systemd/system/stackpier-demo.timer\nLoadState=loaded\nActiveState=active\nSubState=waiting\n",
				wantErr: true,
			},
			{
				name:    "alias id rejected",
				stdout:  "Id=other.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\nActiveState=active\nSubState=waiting\n",
				wantErr: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotCmd string
				rm := &mockStreamRemote{
					customCheck: true,
					execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
						gotCmd = cmd
						return remote.CommandResult{Stdout: tc.stdout, ExitCode: tc.exitCode}, nil
					},
				}
				drv := driver.NewSystemdDriver(rm, nil)
				state, err := drv.SyncTimerStatus(ctx, driver.SyncStatusRequest{WorkloadRef: ref})
				if !strings.Contains(gotCmd, "'stackpier-demo.timer'") {
					t.Fatalf("expected SyncTimerStatus to query .timer, got %q", gotCmd)
				}
				if tc.wantErr {
					assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
					return
				}
				if err != nil {
					t.Fatalf("SyncTimerStatus failed: %v", err)
				}
				if state != tc.wantState {
					t.Fatalf("state = %q, want %q", state, tc.wantState)
				}
			})
		}
	})
}

func TestParseSystemdTimerShow(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		want   string
	}{
		{"active waiting", "LoadState=loaded\nActiveState=active\nSubState=waiting\n", driver.ObservedStateEnabled},
		{"active running", "LoadState=loaded\nActiveState=active\nSubState=running\n", driver.ObservedStateEnabled},
		{"inactive dead", "LoadState=loaded\nActiveState=inactive\nSubState=dead\n", driver.ObservedStateDisabled},
		{"failed active", "LoadState=loaded\nActiveState=failed\nSubState=failed\n", driver.ObservedStateFailed},
		{"failed load error", "LoadState=error\nActiveState=inactive\nSubState=dead\n", driver.ObservedStateFailed},
		{"failed bad-setting", "LoadState=bad-setting\nActiveState=inactive\nSubState=dead\n", driver.ObservedStateFailed},
		{"not-found", "LoadState=not-found\nActiveState=inactive\nSubState=dead\n", driver.ObservedStateUnknown},
		{"activating", "LoadState=loaded\nActiveState=activating\nSubState=start\n", driver.ObservedStateDeploying},
		{"reloading", "LoadState=loaded\nActiveState=reloading\nSubState=reload\n", driver.ObservedStateDeploying},
		{"out-of-order kv", "SubState=waiting\nActiveState=active\nLoadState=loaded\n", driver.ObservedStateEnabled},
		{"legacy value lines", "loaded\ninactive\ndead\n", driver.ObservedStateDisabled},
		{"empty output", "", driver.ObservedStateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := driver.ParseSystemdTimerShow(tc.stdout); got != tc.want {
				t.Fatalf("ParseSystemdTimerShow(%q) = %q, want %q", tc.stdout, got, tc.want)
			}
		})
	}
}

func TestRemoveTimer(t *testing.T) {
	ctx := context.Background()
	ref := driver.WorkloadRef{Target: sudoTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"}

	t.Run("ordered full cleanup with sudo", func(t *testing.T) {
		var steps []string
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					steps = append(steps, "preflight")
					return preflightResponse(true, 1000, true), nil
				case isTimerPreflightCheckCmd(cmd):
					steps = append(steps, "checkManagedTimer")
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "/proc/self/mountinfo"):
					steps = append(steps, "mount-check")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl disable --now -- 'stackpier-demo.timer'"):
					steps = append(steps, "disable-timer")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl stop -- 'stackpier-demo.service'"):
					steps = append(steps, "stop-service")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "rm -f --") && strings.Contains(cmd, "/etc/systemd/system/stackpier-demo.timer") && strings.Contains(cmd, "/etc/systemd/system/stackpier-demo.service"):
					steps = append(steps, "rm-units")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "systemctl daemon-reload"):
					steps = append(steps, "daemon-reload")
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/demo'"):
					steps = append(steps, "rm-dir")
					return remote.CommandResult{}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		if err := drv.RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: ref}); err != nil {
			t.Fatalf("RemoveTimer failed: %v", err)
		}

		wantSteps := []string{"preflight", "checkManagedTimer", "mount-check", "disable-timer", "stop-service", "rm-units", "daemon-reload", "mount-check", "rm-dir"}
		if strings.Join(steps, ",") != strings.Join(wantSteps, ",") {
			t.Fatalf("RemoveTimer steps = %v, want %v", steps, wantSteps)
		}
		for _, c := range rm.snapshotCmds() {
			assertHasLCAllC(t, c.Cmd)
		}
	})

	t.Run("tolerates already-absent timer and service units", func(t *testing.T) {
		var removedDir bool
		var checked []string
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 1000, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return remote.CommandResult{
						ExitCode: 4,
						Stdout: "Id=stackpier-demo.service\nFragmentPath=\nLoadState=not-found\n\n" +
							"Id=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\n",
					}, nil
				case strings.Contains(cmd, "systemctl disable --now -- 'stackpier-demo.timer'"):
					return remote.CommandResult{Stderr: "Failed to disable unit: Unit file stackpier-demo.timer does not exist.", ExitCode: 1}, nil
				case strings.Contains(cmd, "systemctl stop -- 'stackpier-demo.service'"):
					return remote.CommandResult{Stderr: "Failed to stop stackpier-demo.service: Unit stackpier-demo.service not loaded.", ExitCode: 5}, nil
				case strings.HasPrefix(cmd, "LC_ALL=C sudo -n systemctl show --all -p Id -p FragmentPath -p LoadState -- "):
					for _, unit := range []string{"stackpier-demo.timer", "stackpier-demo.service"} {
						if strings.HasSuffix(cmd, " -- '"+unit+"'") {
							checked = append(checked, unit)
							return remote.CommandResult{ExitCode: 4, Stdout: "Id=" + unit + "\nFragmentPath=\nLoadState=not-found\n"}, nil
						}
					}
					return remote.CommandResult{}, fmt.Errorf("unexpected identity query: %s", cmd)
				case strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/demo'"):
					removedDir = true
					return remote.CommandResult{}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		if err := drv.RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: ref}); err != nil {
			t.Fatalf("RemoveTimer on absent units failed: %v", err)
		}
		if got := strings.Join(checked, ","); got != "stackpier-demo.timer,stackpier-demo.service" {
			t.Fatalf("confirmed units = %q, want timer then service", got)
		}
		if !removedDir {
			t.Fatal("expected workload directory to still be removed")
		}
	})

	t.Run("disable failure requires current evidence for this timer", func(t *testing.T) {
		const absent = "Id=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\n"
		cases := map[string]remote.CommandResult{
			"still loaded":              {Stdout: "Id=stackpier-demo.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\n"},
			"other unit":                {ExitCode: 4, Stdout: strings.Replace(absent, ".timer", ".service", 1)},
			"missing fragment property": {ExitCode: 4, Stdout: strings.Replace(absent, "FragmentPath=\n", "", 1)},
			"nonempty fragment":         {ExitCode: 4, Stdout: strings.Replace(absent, "FragmentPath=", "FragmentPath=/etc/systemd/system/stackpier-demo.timer", 1)},
			"conflicting identities":    {ExitCode: 4, Stdout: absent + "\n" + strings.Replace(absent, ".timer", ".service", 1)},
			"show permission denied":    {ExitCode: 4, Stdout: absent, Stderr: "Access denied"},
			"sudo command denied":       {ExitCode: 4, Stdout: absent, Stderr: "sudo: user is not allowed to execute systemctl show"},
			"unexpected show status":    {ExitCode: 1, Stdout: absent},
			"unreadable manager":        {ExitCode: 1, Stderr: "Failed to connect to bus"},
		}
		for name, result := range cases {
			t.Run(name, func(t *testing.T) {
				rm := &mockStreamRemote{customCheck: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					switch {
					case strings.Contains(cmd, "CAP_SYSTEMD="):
						return preflightResponse(true, 1000, true), nil
					case isTimerPreflightCheckCmd(cmd):
						return managedTimerIdentity(cmd), nil
					case strings.Contains(cmd, "systemctl disable --now --"):
						return remote.CommandResult{ExitCode: 1, Stderr: "No such file or directory"}, nil
					case strings.Contains(cmd, "systemctl show"):
						return result, nil
					}
					return remote.CommandResult{}, nil
				}}
				err := driver.NewSystemdDriver(rm, nil).RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
				if err == nil {
					t.Error("expected remove to fail")
				}
				if name == "sudo command denied" || name == "show permission denied" {
					assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
				}
				for _, c := range rm.snapshotCmds() {
					if strings.Contains(c.Cmd, "systemctl stop") || strings.Contains(c.Cmd, "rm -") || strings.Contains(c.Cmd, "daemon-reload") {
						t.Fatalf("unexpected command after disable failure: %s", c.Cmd)
					}
				}
			})
		}
	})

	t.Run("does not swallow permission denied during disable", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 1000, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl disable --now --"):
					return remote.CommandResult{Stderr: "sudo: a password is required", ExitCode: 1}, nil
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
		assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied)
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -f") || strings.Contains(c.Cmd, "rm -rf") {
				t.Fatalf("unexpected destructive command after permission denied: %s", c.Cmd)
			}
		}
	})

	t.Run("rejects unmanaged timer before any destructive command", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				return remote.CommandResult{
					Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n\n" +
						"Id=stackpier-demo.timer\nFragmentPath=/lib/systemd/system/stackpier-demo.timer\nLoadState=loaded\n",
				}, nil
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"}})
		assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		if rm.streamCalls != 0 {
			t.Fatalf("expected 0 action commands after unmanaged timer rejection, got %d", rm.streamCalls)
		}
	})

	t.Run("transport error during stop aborts cleanup", func(t *testing.T) {
		rm := &mockStreamRemote{
			customCheck: true,
			execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 1000, true), nil
				case isTimerPreflightCheckCmd(cmd):
					return managedTimerIdentity(cmd), nil
				case strings.Contains(cmd, "systemctl stop -- 'stackpier-demo.service'"):
					return remote.CommandResult{}, &remote.TimeoutError{Message: "timed out"}
				default:
					return remote.CommandResult{}, nil
				}
			},
		}

		drv := driver.NewSystemdDriver(rm, nil)
		err := drv.RemoveTimer(ctx, driver.ControlRequest{WorkloadRef: ref})
		assertAppErr(t, err, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
		for _, c := range rm.snapshotCmds() {
			if strings.Contains(c.Cmd, "rm -f") || strings.Contains(c.Cmd, "rm -rf") {
				t.Fatalf("unexpected destructive command after transport error: %s", c.Cmd)
			}
		}
	})
}
