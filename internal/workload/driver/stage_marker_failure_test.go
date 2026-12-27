package driver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestStageMarkerFailure(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	for _, tc := range []struct {
		name   string
		exists bool
	}{{"new empty directory", false}, {"existing empty directory", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stage := StageDirPrefix + "marker-test"
			local := filepath.Join(dir, "stage")
			if tc.exists {
				if err := os.Mkdir(local, 0700); err != nil {
					t.Fatal(err)
				}
			}
			d := newRemoteDriver(nil, nil)
			err := d.createStageDirUsing(t.Context(), remote.Target{Username: "root"}, stage, nil, func(script string) (string, int, error) {
				// Redirect the marker to a missing fixture directory to inject a write failure.
				script = strings.ReplaceAll(script, stage, "stage")
				cmd := exec.Command(sh, "-c", strings.ReplaceAll(script, "stage/.owner-", "stage/missing/.owner-"))
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					return string(out), exit.ExitCode(), nil
				}
				if err != nil {
					t.Fatal(err)
				}
				return string(out), 0, nil
			})
			if err == nil {
				t.Fatal("marker failure accepted")
			}
			_, err = os.Stat(local)
			if tc.exists && err != nil || !tc.exists && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected staging path after failure: stat err=%v", err)
			}
		})
	}
}
