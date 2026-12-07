package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestSystemdRemove_DiffCleanupPreservesProtectedTargetsAndAncestors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wd := "/opt/stackpier/workloads/demo"
	protected := []driver.ProtectedMappingTarget{
		{TargetPath: wd + "/data/db", Kind: "directory"},
		{TargetPath: wd + "/conf/sub/app.yaml", Kind: "file"},
	}

	// Simulated remote directory entries by ancestor directory.
	dirEntries := map[string][]string{
		wd: {
			wd + "/.env",
			wd + "/current",
			wd + "/releases",
			wd + "/runtime-cache",
			wd + "/data",
			wd + "/data-extra", // prefix collision trap for "data"
			wd + "/conf",
		},
		wd + "/data": {
			wd + "/data/db",
			wd + "/data/tmp.log",
		},
		wd + "/conf": {
			wd + "/conf/sub",
			wd + "/conf/stale.conf",
		},
		wd + "/conf/sub": {
			wd + "/conf/sub/app.yaml",
			wd + "/conf/sub/extra.json",
		},
	}

	wantDeleted := []string{
		wd + "/.env",
		wd + "/conf/stale.conf",
		wd + "/conf/sub/extra.json",
		wd + "/current",
		wd + "/data-extra",
		wd + "/data/tmp.log",
		wd + "/releases",
		wd + "/runtime-cache",
	}

	t.Run("deletes exact diff and allows mount inside protected subtree", func(t *testing.T) {
		t.Parallel()
		var deletedCmds []string
		var mountCheckedCmds []string

		rm := &mockStreamRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD"):
					return remote.CommandResult{Stdout: "CAP_SYSTEMD=true\nUID=0\nCAP_SUDO=true\n"}, nil
				case strings.Contains(cmd, "systemctl show --all"):
					return remote.CommandResult{Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(dirEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					mountCheckedCmds = append(mountCheckedCmds, cmd)
					// Mount exists ONLY inside protected subtree .../data/db/submnt -> must NOT be checked as delete target.
					if strings.Contains(cmd, wd+"/data/db'") || strings.Contains(cmd, wd+"/conf/sub/app.yaml'") {
						t.Fatalf("mount check unexpectedly included protected target in cmd: %s", cmd)
					}
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
					deletedCmds = append(deletedCmds, cmd)
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "rm -rf -- '"+wd+"'"):
					t.Fatalf("diff cleanup must never delete whole workload_dir: %s", cmd)
				}
				return remote.CommandResult{}, nil
			},
		}

		var out bytes.Buffer
		err := driver.NewSystemdDriver(rm, nil).Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{
				Target:      rootTarget(),
				ManagedRoot: "/opt/stackpier",
				Slug:        "demo",
			},
			ProtectedTargets: protected,
			Output:           &out,
		})
		if err != nil {
			t.Fatalf("Remove failed: %v", err)
		}
		if len(mountCheckedCmds) < 2 {
			t.Fatalf("expected pre- and post-teardown scoped mount checks, got %d", len(mountCheckedCmds))
		}
		if len(deletedCmds) == 0 {
			t.Fatal("expected STACKPIER_DIFF_DELETE command to run")
		}
		joinedDel := strings.Join(deletedCmds, "\n")
		for _, p := range wantDeleted {
			if !strings.Contains(joinedDel, "'"+p+"'") {
				t.Errorf("expected diff delete to remove %q; cmds:\n%s", p, joinedDel)
			}
		}
		for _, kept := range []string{wd + "/data/db", wd + "/conf/sub/app.yaml", wd + "/data", wd + "/conf", wd + "/conf/sub"} {
			if strings.Contains(joinedDel, "'"+kept+"'") {
				t.Errorf("diff delete must NOT remove protected/ancestor path %q; cmds:\n%s", kept, joinedDel)
			}
		}
	})

	t.Run("blocks removal when mount exists inside actual delete target", func(t *testing.T) {
		t.Parallel()
		var sawDelete bool
		rm := &mockStreamRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD"):
					return remote.CommandResult{Stdout: "CAP_SYSTEMD=true\nUID=0\nCAP_SUDO=true\n"}, nil
				case strings.Contains(cmd, "systemctl show --all"):
					return remote.CommandResult{Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(dirEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					// Simulate mount found under runtime-cache (which is in deleteTargets).
					return remote.CommandResult{ExitCode: 3}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"), strings.Contains(cmd, "rm -rf"):
					sawDelete = true
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewSystemdDriver(rm, nil).Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{
				Target:      rootTarget(),
				ManagedRoot: "/opt/stackpier",
				Slug:        "demo",
			},
			ProtectedTargets: protected,
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "unsafe_mount" {
			t.Fatalf("details.reason = %v, want unsafe_mount", details["reason"])
		}
		if sawDelete {
			t.Fatal("destructive delete executed despite unsafe_mount on delete targets")
		}
	})
}

func TestSystemdTimerRemove_DiffCleanupAndHalfBuiltState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wd := "/opt/stackpier/workloads/cron"
	dirEntries := map[string][]string{
		wd: {
			wd + "/.env",
			wd + "/run.sh",
			wd + "/data",
		},
		wd + "/data": {
			wd + "/data/job.cfg",
			wd + "/data/tmp.cache",
		},
	}

	var deletedCmd string
	rm := &mockStreamRemote{
		customCheck: true,
		execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "CAP_SYSTEMD"):
				return remote.CommandResult{Stdout: "CAP_SYSTEMD=true\nUID=0\nCAP_SUDO=true\n"}, nil
			case strings.Contains(cmd, "systemctl show --all") && strings.Contains(cmd, "stackpier-cron.service") && strings.Contains(cmd, "stackpier-cron.timer"):
				// Half-built state: neither unit was ever installed because Stage 2 failed mid-sync.
				return remote.CommandResult{
					Stdout: "Id=stackpier-cron.service\nFragmentPath=\nLoadState=not-found\n\nId=stackpier-cron.timer\nFragmentPath=\nLoadState=not-found\n",
				}, nil
			case strings.Contains(cmd, "systemctl show --all") && strings.Contains(cmd, "stackpier-cron.timer"):
				return remote.CommandResult{Stdout: "Id=stackpier-cron.timer\nFragmentPath=\nLoadState=not-found\n"}, nil
			case strings.Contains(cmd, "systemctl show --all") && strings.Contains(cmd, "stackpier-cron.service"):
				return remote.CommandResult{Stdout: "Id=stackpier-cron.service\nFragmentPath=\nLoadState=not-found\n"}, nil
			case strings.Contains(cmd, "systemctl disable --now") || strings.Contains(cmd, "systemctl stop"):
				return remote.CommandResult{ExitCode: 5, Stderr: "Unit does not exist."}, nil
			case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
				return remote.CommandResult{Stdout: formatDiffEnumOutput(dirEntries)}, nil
			case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
				return remote.CommandResult{}, nil
			case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
				deletedCmd = cmd
				return remote.CommandResult{}, nil
			}
			return remote.CommandResult{}, nil
		},
	}

	err := driver.NewSystemdDriver(rm, nil).RemoveTimer(ctx, driver.ControlRequest{
		WorkloadRef: driver.WorkloadRef{
			Target:      rootTarget(),
			ManagedRoot: "/opt/stackpier",
			Slug:        "cron",
		},
		ProtectedTargets: []driver.ProtectedMappingTarget{
			{TargetPath: wd + "/data/job.cfg", Kind: "file"},
		},
	})
	if err != nil {
		t.Fatalf("RemoveTimer half-built diff cleanup failed: %v", err)
	}
	for _, want := range []string{wd + "/.env", wd + "/run.sh", wd + "/data/tmp.cache"} {
		if !strings.Contains(deletedCmd, "'"+want+"'") {
			t.Errorf("expected RemoveTimer diff delete to include %q, got: %s", want, deletedCmd)
		}
	}
	if strings.Contains(deletedCmd, "'"+wd+"/data/job.cfg'") || strings.Contains(deletedCmd, "'"+wd+"/data'") {
		t.Errorf("RemoveTimer diff delete must preserve job.cfg and its parent dir, got: %s", deletedCmd)
	}
}

func TestDockerComposeRemove_DiffCleanupAndScopedOccupancy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wd := "/opt/stackpier/workloads/web"
	ref := driver.WorkloadRef{
		ComposeEngine: testComposeEngine(),
		Target:        rootTarget(),
		ManagedRoot:   "/opt/stackpier",
		Slug:          "web",
	}
	protected := []driver.ProtectedMappingTarget{
		{TargetPath: wd + "/data/db", Kind: "directory"},
	}
	dirEntries := map[string][]string{
		wd: {
			wd + "/.env",
			wd + "/compose.yaml",
			wd + "/runtime-cache",
			wd + "/data",
		},
		wd + "/data": {
			wd + "/data/db",
		},
	}

	t.Run("external container mounting protected subtree does NOT block diff uninstall", func(t *testing.T) {
		t.Parallel()
		var deletedCmd string
		var manifest []byte
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				if uri == allURI {
					return 200, []map[string]any{{
						"Id":     strings.Repeat("a", 64),
						"Labels": map[string]string{"com.docker.compose.project": "other-project"},
						"Mounts": []map[string]any{{
							"Type":        "bind",
							"Source":      wd + "/data/db/sub",
							"Destination": "/backup",
						}},
					}}
				}
				return 0, nil
			},
			uploadFn: func(_ context.Context, _ remote.Target, remotePath string, src io.Reader) error {
				body, err := io.ReadAll(src)
				if err != nil {
					return err
				}
				if strings.HasSuffix(remotePath, "/paths") {
					manifest = append([]byte(nil), body...)
				}
				return nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(dirEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "realpath -e -P -z"):
					return remote.CommandResult{Stdout: string(manifest)}, nil
				case strings.Contains(cmd, "/proc/self/mountinfo") && strings.Contains(cmd, "nsfs"):
					return remote.CommandResult{Stdout: "8:1 / /\n"}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
					deletedCmd = cmd
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "rm -rf -- '"+wd+"'"):
					t.Fatalf("diff compose remove must not rm -rf whole workload dir: %s", cmd)
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      ref,
				ProtectedTargets: protected,
			},
		})
		if err != nil {
			t.Fatalf("expected protected-subtree mount NOT to block diff remove, got err=%v", err)
		}
		for _, want := range []string{wd + "/.env", wd + "/compose.yaml", wd + "/runtime-cache"} {
			if !strings.Contains(deletedCmd, "'"+want+"'") {
				t.Errorf("expected diff delete to remove %q; cmd=%s", want, deletedCmd)
			}
		}
		if strings.Contains(deletedCmd, "'"+wd+"/data'") || strings.Contains(deletedCmd, "'"+wd+"/data/db'") {
			t.Errorf("diff delete must not remove protected data/db or ancestor data; cmd=%s", deletedCmd)
		}
	})

	t.Run("external container mounting delete target blocks diff uninstall", func(t *testing.T) {
		t.Parallel()
		var sawDelete bool
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				if uri == allURI {
					return 200, []map[string]any{{
						"Id":     strings.Repeat("b", 64),
						"Labels": map[string]string{"com.docker.compose.project": "other-project"},
						"Mounts": []map[string]any{{
							"Type":        "bind",
							"Source":      wd + "/runtime-cache/sub",
							"Destination": "/cache",
						}},
					}}
				}
				return 0, nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(dirEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
					sawDelete = true
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      ref,
				ProtectedTargets: protected,
			},
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "directory_referenced" {
			t.Fatalf("details.reason = %v, want directory_referenced", details["reason"])
		}
		if sawDelete {
			t.Fatal("diff delete executed despite external container referencing runtime-cache")
		}
	})

	t.Run("unbound half-built compose with protected targets cleans temp files and keeps targets", func(t *testing.T) {
		t.Parallel()
		unboundRef := ref
		unboundRef.ComposeEngine = &driver.ComposeEngine{} // Engine not yet bound (Stage 2 interrupted)
		halfEntries := map[string][]string{
			wd: {
				wd + "/.stackpier-sync-ab12cd34",
				wd + "/data",
			},
			wd + "/data": {
				wd + "/data/db",
			},
		}
		var deletedCmd string
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(halfEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
					deletedCmd = cmd
					return remote.CommandResult{}, nil
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      unboundRef,
				ProtectedTargets: protected,
			},
		})
		if err != nil {
			t.Fatalf("unbound half-built compose diff remove failed: %v", err)
		}
		if !strings.Contains(deletedCmd, "'"+wd+"/.stackpier-sync-ab12cd34'") {
			t.Fatalf("expected temp file cleanup, got: %s", deletedCmd)
		}
		if strings.Contains(deletedCmd, "'"+wd+"/data'") {
			t.Fatalf("must preserve protected data ancestor, got: %s", deletedCmd)
		}
	})

	t.Run("unbound half-built compose diff remove rejects external container referencing delete target", func(t *testing.T) {
		t.Parallel()
		unboundRef := ref
		unboundRef.ComposeEngine = &driver.ComposeEngine{}
		halfEntries := map[string][]string{
			wd: {
				wd + "/.stackpier-sync-ab12cd34",
				wd + "/data",
			},
			wd + "/data": {
				wd + "/data/db",
			},
		}
		var sawDelete bool
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				if uri == allURI {
					return 200, []map[string]any{{
						"Id":     strings.Repeat("e", 64),
						"Labels": map[string]string{"com.docker.compose.project": "other-project"},
						"Mounts": []map[string]any{{
							"Type":        "bind",
							"Source":      wd + "/.stackpier-sync-ab12cd34",
							"Destination": "/tmp/in-use",
						}},
					}}
				}
				return 0, nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(halfEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"), strings.Contains(cmd, "rm -rf"):
					sawDelete = true
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      unboundRef,
				ProtectedTargets: protected,
			},
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "directory_referenced" {
			t.Fatalf("details.reason = %v, want directory_referenced", details["reason"])
		}
		if sawDelete {
			t.Fatal("unbound diff delete executed despite external container referencing delete target")
		}
	})

	t.Run("unbound half-built compose diff remove rejects local volume referencing delete target", func(t *testing.T) {
		t.Parallel()
		unboundRef := ref
		unboundRef.ComposeEngine = &driver.ComposeEngine{}
		halfEntries := map[string][]string{
			wd: {
				wd + "/scratch",
				wd + "/data",
			},
			wd + "/data": {
				wd + "/data/db",
			},
		}
		var sawDelete bool
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				switch uri {
				case localListURI:
					return 200, map[string]any{"Volumes": []any{directoryVolume("other-local-vol", wd+"/scratch")}, "Warnings": nil}
				case directoryAPI + "/volumes/other-local-vol":
					return 200, directoryVolume("other-local-vol", wd+"/scratch")
				}
				return 0, nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(halfEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"), strings.Contains(cmd, "rm -rf"):
					sawDelete = true
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      unboundRef,
				ProtectedTargets: protected,
			},
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "directory_referenced" {
			t.Fatalf("details.reason = %v, want directory_referenced", details["reason"])
		}
		if sawDelete {
			t.Fatal("unbound diff delete executed despite local volume referencing delete target")
		}
	})

	t.Run("unbound half-built compose diff remove retains directory when global Engine inventory is unconfirmed", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"no_duplex", "inventory_500"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				unboundRef := ref
				unboundRef.ComposeEngine = &driver.ComposeEngine{}
				halfEntries := map[string][]string{
					wd: {
						wd + "/.stackpier-sync-ab12cd34",
						wd + "/data",
					},
					wd + "/data": {
						wd + "/data/db",
					},
				}
				var sawDelete bool
				host := &mockStreamRemote{
					customComposeConfig: true,
					customCheck:         true,
					directoryReply: func(uri string) (int, any) {
						if mode == "inventory_500" && uri == allURI {
							return 500, map[string]string{"message": "daemon error"}
						}
						return 0, nil
					},
					execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
						switch {
						case isDockerProbeCmd(cmd):
							return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
						case isComposePathCheckCmd(cmd):
							return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
						case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
							return remote.CommandResult{Stdout: formatDiffEnumOutput(halfEntries)}, nil
						case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
							return remote.CommandResult{}, nil
						case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"), strings.Contains(cmd, "rm -rf"):
							sawDelete = true
						}
						return remote.CommandResult{}, nil
					},
				}

				var exec remote.Executor = host
				if mode == "no_duplex" {
					exec = struct{ remote.Executor }{host}
				}
				err := driver.NewDockerComposeDriver(exec, host).Remove(ctx, driver.RemoveComposeRequest{
					ControlRequest: driver.ControlRequest{
						WorkloadRef:      unboundRef,
						ProtectedTargets: protected,
					},
				})
				if mode == "no_duplex" {
					appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
					details, _ := appErr.Details.(map[string]any)
					if details["reason"] != "directory_references_unconfirmed" {
						t.Fatalf("details.reason = %v, want directory_references_unconfirmed", details["reason"])
					}
				} else {
					appErr := assertAppErr(t, err, http.StatusUnprocessableEntity, apperr.CodeDockerUnavailable)
					details, _ := appErr.Details.(map[string]any)
					if details["reason"] != "volume_inventory_unconfirmed" {
						t.Fatalf("details.reason = %v, want volume_inventory_unconfirmed", details["reason"])
					}
				}
				if sawDelete {
					t.Fatal("unbound diff delete executed despite unconfirmed global Engine inventory")
				}
			})
		}
	})

	t.Run("unbound half-built compose diff remove allows cleanup when external container only references protected target", func(t *testing.T) {
		t.Parallel()
		unboundRef := ref
		unboundRef.ComposeEngine = &driver.ComposeEngine{}
		halfEntries := map[string][]string{
			wd: {
				wd + "/.stackpier-sync-ab12cd34",
				wd + "/data",
			},
			wd + "/data": {
				wd + "/data/db",
			},
		}
		var manifest []byte
		var deletedCmd string
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				if uri == allURI {
					return 200, []map[string]any{{
						"Id":     strings.Repeat("f", 64),
						"Labels": map[string]string{"com.docker.compose.project": "other-project"},
						"Mounts": []map[string]any{{
							"Type":        "bind",
							"Source":      wd + "/data/db",
							"Destination": "/protected",
						}},
					}}
				}
				return 0, nil
			},
			uploadFn: func(_ context.Context, _ remote.Target, remotePath string, content io.Reader) error {
				if strings.HasSuffix(remotePath, "/paths") {
					var err error
					manifest, err = io.ReadAll(content)
					return err
				}
				return nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(halfEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"):
					return remote.CommandResult{}, nil
				case strings.Contains(cmd, "realpath -e -P -z"):
					return remote.CommandResult{Stdout: string(manifest)}, nil
				case strings.Contains(cmd, "/proc/self/mountinfo") && strings.Contains(cmd, "nsfs"):
					return remote.CommandResult{Stdout: "8:1 / /\n"}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
					deletedCmd = cmd
					return remote.CommandResult{}, nil
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      unboundRef,
				ProtectedTargets: protected,
			},
		})
		if err != nil {
			t.Fatalf("expected protected-only external mount NOT to block unbound diff remove, got %v", err)
		}
		if !strings.Contains(deletedCmd, "'"+wd+"/.stackpier-sync-ab12cd34'") {
			t.Fatalf("expected temp file cleanup, got: %s", deletedCmd)
		}
		if strings.Contains(deletedCmd, "'"+wd+"/data'") {
			t.Fatalf("must preserve protected data ancestor, got: %s", deletedCmd)
		}
	})

	t.Run("unbound MappingDraft without protected targets rejects external container referencing workload_dir", func(t *testing.T) {
		t.Parallel()
		unboundRef := ref
		unboundRef.ComposeEngine = &driver.ComposeEngine{}
		var sawDelete bool
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				if uri == allURI {
					return 200, []map[string]any{{
						"Id":     strings.Repeat("d", 64),
						"Labels": map[string]string{"com.docker.compose.project": "other-project"},
						"Mounts": []map[string]any{{
							"Type":        "bind",
							"Source":      wd + "/sub",
							"Destination": "/app/sub",
						}},
					}}
				}
				return 0, nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "rm -rf"):
					sawDelete = true
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef: unboundRef,
			},
			MappingDraft: true,
		})
		appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "directory_referenced" {
			t.Fatalf("details.reason = %v, want directory_referenced", details["reason"])
		}
		if sawDelete {
			t.Fatal("unbound MappingDraft whole-directory delete executed despite external container reference")
		}
	})

	t.Run("no non-mapped files left still verifies project absence without rm -rf", func(t *testing.T) {
		t.Parallel()
		onlyProtectedEntries := map[string][]string{
			wd:           {wd + "/data"},
			wd + "/data": {wd + "/data/db"},
		}
		var sawDelete bool
		host := &mockStreamRemote{
			customComposeConfig: true,
			customCheck:         true,
			directoryReply: func(uri string) (int, any) {
				if uri == allURI+"&"+directoryProjectQuery("web") {
					// Simulate residual container from this project -> must still reject!
					return 200, []any{map[string]string{"Id": strings.Repeat("c", 64)}}
				}
				return 0, nil
			},
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					return remote.CommandResult{Stdout: formatDiffEnumOutput(onlyProtectedEntries)}, nil
				case strings.Contains(cmd, "STACKPIER_DIFF_DELETE"), strings.Contains(cmd, "rm -rf"):
					sawDelete = true
				}
				return remote.CommandResult{}, nil
			},
		}

		err := driver.NewDockerComposeDriver(host, host).Remove(ctx, driver.RemoveComposeRequest{
			ControlRequest: driver.ControlRequest{
				WorkloadRef:      ref,
				ProtectedTargets: protected,
			},
		})
		if err == nil {
			t.Fatal("expected residual project container to fail removal even when no diff files remain")
		}
		if sawDelete {
			t.Fatal("must not issue rm -rf when no non-mapped files exist")
		}
	})
}

func TestProtectedTargetsDefenseAssertions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wd := "/opt/stackpier/workloads/demo"
	badCases := [][]driver.ProtectedMappingTarget{
		{{TargetPath: wd, Kind: "directory"}},
		{{TargetPath: "/etc/passwd", Kind: "file"}},
		{{TargetPath: wd + "/../escape", Kind: "file"}},
		{{TargetPath: wd + "/ok", Kind: "symlink"}},
		{{TargetPath: wd + "/bad\npath", Kind: "file"}},
	}
	for i, targets := range badCases {
		rm := &mockStreamRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				t.Fatalf("case %d: unexpected remote command %s", i, cmd)
				return remote.CommandResult{}, nil
			},
		}
		err := driver.NewSystemdDriver(rm, nil).Remove(ctx, driver.ControlRequest{
			WorkloadRef: driver.WorkloadRef{
				Target:      rootTarget(),
				ManagedRoot: "/opt/stackpier",
				Slug:        "demo",
			},
			ProtectedTargets: targets,
		})
		assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
	}
}

func formatDiffEnumOutput(entries map[string][]string) string {
	var all []string
	for _, list := range entries {
		all = append(all, list...)
	}
	slices.Sort(all)
	var b strings.Builder
	for _, p := range all {
		fmt.Fprintf(&b, "%s\x00", p)
	}
	b.WriteString("STACKPIER_DIFF_OK\x00")
	return b.String()
}
