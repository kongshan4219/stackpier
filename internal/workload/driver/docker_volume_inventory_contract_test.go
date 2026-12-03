package driver

import (
	"context"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Volume operations take their trusted scope from WorkloadRef, not arbitrary
// extra arguments to the public driver methods.
var _ interface {
	ProjectVolumeMounts(context.Context, WorkloadRef) ([]VolumeMount, error)
	VolumeState(context.Context, WorkloadRef, string) (string, error)
	DeleteVolume(context.Context, WorkloadRef, string) (string, error)
} = (*DockerComposeDriver)(nil)

func TestProjectVolumeMountsRefreshDoesNotEnrollNewIDs(t *testing.T) {
	ref := inventoryRef()
	ref.ComposeVolumeContainerIDs = []string{inventoryID}
	other := strings.Repeat("b", 64)
	d := NewDockerComposeDriver(&stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
		switch {
		case strings.Contains(cmd, "probe_client DIRECT"):
			return remote.CommandResult{Stdout: inventoryProbe}, nil
		case strings.Contains(cmd, "container ls -aq --no-trunc") && strings.Contains(cmd, "label=com.docker.compose.project=stackpier-blog"):
			return remote.CommandResult{Stdout: other + "\n" + inventoryID}, nil // even if all Compose labels match
		case strings.Contains(cmd, "container inspect") && strings.HasSuffix(cmd, " -- '"+inventoryID+"'"):
			return remote.CommandResult{Stdout: `{"ID":"` + inventoryID + `","Mounts":[` + volumeRow + `]}`}, nil
		default:
			t.Fatalf("inspecting non-enrolled container: %s", cmd)
			return remote.CommandResult{}, nil
		}
	}}, nil)
	got, err := d.ProjectVolumeMounts(t.Context(), ref)
	if err != nil || len(got) != 1 || got[0].ContainerID != inventoryID {
		t.Fatalf("project refresh: %+v, %v", got, err)
	}
}
