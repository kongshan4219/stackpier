package driver_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestSystemdRemoveRetriesAfterPartialCleanup(t *testing.T) {
	const wd = "/opt/stackpier/workloads/demo"
	const unit = "stackpier-demo.service"
	const absent = "Id=" + unit + "\nFragmentPath=\nLoadState=not-found\n"
	for _, fail := range []string{"incomplete listing after reload", "partial diff delete"} {
		t.Run(fail, func(t *testing.T) {
			files := []string{wd + "/.env"} // unprotected entries; cache will appear during teardown
			var unitRemoved, reloaded, retry, confirmedAbsent bool
			var mountChecked []string
			var deletes int
			host := &mockStreamRemote{customCheck: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "CAP_SYSTEMD="):
					return preflightResponse(true, 0, true), nil
				case strings.Contains(cmd, "check_file") && strings.Contains(cmd, "systemctl show --all"):
					if reloaded {
						return remote.CommandResult{Stdout: absent, ExitCode: 4}, nil
					}
					return managedIdentity(cmd), nil
				case strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE"):
					listing := formatDiffEnumOutput(map[string][]string{wd: append(slices.Clone(files), wd+"/data"), wd + "/data": {wd + "/data/db"}})
					if reloaded && !retry && fail == "incomplete listing after reload" {
						listing = strings.TrimSuffix(listing, "STACKPIER_DIFF_OK\x00") // exit zero, no completion marker
					}
					return remote.CommandResult{Stdout: listing}, nil
				case strings.HasSuffix(cmd, "systemctl disable --now -- '"+unit+"'"):
					if !slices.Equal(mountChecked, files) {
						t.Fatal("teardown attempted without checking current delete targets")
					}
					if reloaded {
						return remote.CommandResult{Stderr: "Unit does not exist.", ExitCode: 1}, nil
					}
				case strings.HasSuffix(cmd, "systemctl show --all -p Id -p FragmentPath -p LoadState -- '"+unit+"'"):
					confirmedAbsent = true
					return remote.CommandResult{Stdout: absent, ExitCode: 4}, nil
				case strings.HasSuffix(cmd, "rm -f -- '/etc/systemd/system/"+unit+"'"):
					if retry && !confirmedAbsent {
						t.Fatal("retry continued destructive cleanup without confirming the missing unit")
					}
					unitRemoved = true
				case strings.HasSuffix(cmd, "systemctl daemon-reload"):
					if !unitRemoved {
						t.Fatal("reload before unit removal")
					}
					if !reloaded {
						files = append(files, wd+"/shutdown.cache")
					}
					reloaded, mountChecked = true, nil
				case strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS"), strings.Contains(cmd, "STACKPIER_DIFF_DELETE"):
					// Both commands pass each target as a positional argument. Exclude the
					// script itself: the workload root is a guard argument, never an rm operand.
					pos := strings.LastIndex(cmd, " sh ")
					if pos < 0 {
						t.Fatalf("missing cleanup arguments: %s", cmd)
					}
					args := strings.Fields(cmd[pos+len(" sh "):])
					deleting := strings.Contains(cmd, "STACKPIER_DIFF_DELETE")
					if deleting {
						if len(args) == 0 || args[0] != driver.ShellQuote(wd) || !reloaded || !slices.Equal(mountChecked, files) {
							t.Fatal("deletion not guarded by the workload root and a current mount check")
						}
						args = args[1:]
					}
					var want []string
					for _, p := range files {
						want = append(want, driver.ShellQuote(p))
					}
					slices.Sort(args)
					if !slices.Equal(args, want) {
						t.Fatalf("unexpected cleanup targets: got %v, want %v", args, want)
					}
					if !deleting {
						mountChecked = slices.Clone(files)
						break
					}
					deletes++
					if !retry {
						files = files[1:] // rm removed .env before it failed on shutdown.cache
						return remote.CommandResult{ExitCode: 1, Stderr: "device busy"}, nil
					}
					files = nil
				default:
					t.Fatalf("unexpected remote command (whole-directory fallback is forbidden): %s", cmd)
				}
				return remote.CommandResult{}, nil
			}}
			d := driver.NewSystemdDriver(host, nil)
			req := driver.ControlRequest{WorkloadRef: driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"},
				ProtectedTargets: []driver.ProtectedMappingTarget{{TargetPath: wd + "/data/db", Kind: "directory"}}}
			err := d.Remove(t.Context(), req)
			if fail == "partial diff delete" {
				app := assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
				details, _ := app.Details.(map[string]any)
				if details["step"] != "remove non-mapped workload files" || details["exit_code"] != 1 || deletes != 1 || !slices.Equal(files, []string{wd + "/shutdown.cache"}) {
					t.Fatalf("partial cleanup: details=%v deletes=%d remaining=%v", details, deletes, files)
				}
			} else {
				app := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				details, _ := app.Details.(map[string]any)
				if details["reason"] != "unsafe_workload_path" || deletes != 0 || !reloaded {
					t.Fatalf("incomplete post-teardown listing: details=%v deletes=%d reloaded=%t", details, deletes, reloaded)
				}
			}
			retry, mountChecked = true, nil
			if err := d.Remove(t.Context(), req); err != nil || !confirmedAbsent || len(files) != 0 {
				t.Fatalf("retry: confirmedAbsent=%t remaining=%v err=%v", confirmedAbsent, files, err)
			}
		})
	}
}
