package driver_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// rvFixture models the surviving web service. Add a database in v1 only;
// its two mounts use the same named volume at different targets and modes.
type retiredServiceFixture struct {
	*rvFixture
	db                   *listedReplica
	mountless, reappears bool
	ups                  int
	retired              []string
}

func (f *retiredServiceFixture) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if c := f.db; c != nil {
		switch {
		case strings.Contains(cmd, "docker container inspect") && strings.HasSuffix(cmd, " -- '"+c.ID+"'"):
			out, err := renderProjectInspect(cmd, c.inspectedReplica)
			return remote.CommandResult{Stdout: out}, err
		case strings.HasSuffix(cmd, "docker container stop -- '"+c.ID+"'"):
			f.retired = append(f.retired, "stop")
			return remote.CommandResult{}, nil
		case strings.HasSuffix(cmd, "docker container rm -- '"+c.ID+"'"):
			f.retired = append(f.retired, "rm")
			if f.reappears {
				c.ID = strings.Repeat("e", 64)
				c.Mounts = []replicaMount{}
			} else {
				f.db = nil
			}
			return remote.CommandResult{}, nil
		}
	}
	r, err := f.rvFixture.Exec(ctx, target, cmd)
	if err != nil {
		return r, err
	}
	if strings.Contains(cmd, " up -d ") {
		f.ups++
		if f.ups == 1 {
			c := *f.project
			c.ID = strings.Repeat("c", 64)
			c.service = "db"
			c.Config.Labels = maps.Clone(c.Config.Labels)
			c.Config.Labels["com.docker.compose.service"] = "db"
			c.Mounts = []replicaMount{}
			if !f.mountless {
				c.Mounts = []replicaMount{{Type: "volume", Name: "archive", Destination: "/db"}, {Type: "volume", Name: "archive", Destination: "/writer", RW: true}}
				f.owners["archive"] = rvProject
			}
			f.db = &c
		} else {
			f.db = nil
		} // up --remove-orphans
	}
	if f.db != nil {
		if strings.Contains(cmd, "docker container ls -aq --no-trunc") {
			r.Stdout += "\n" + f.db.ID
		}
		if strings.Contains(cmd, " ps -a --format json") {
			r.Stdout = strings.TrimSuffix(r.Stdout, "]") + `,{"Service":"db","State":"running","Labels":"com.docker.compose.oneoff=False"}]`
		}
	}
	return r, nil
}

func TestRetireRemovedNamedVolumeService(t *testing.T) {
	const v2 = `{"name":"stackpier-blog","services":{"web":{"image":"app"}}}`
	for _, scenario := range []string{"matching", "previously mountless", "different ID", "wrong mode", "all missing", "part missing", "only unverified tmpfs", "extra volume", "extra bind", "extra tmpfs", "mountless lookalike after retirement"} {
		t.Run(scenario, func(t *testing.T) {
			f := &retiredServiceFixture{rvFixture: &rvFixture{files: map[string]string{}, owners: map[string]string{}}, mountless: scenario == "previously mountless", reappears: scenario == "mountless lookalike after retirement"}
			d := driver.NewDockerComposeDriver(f, f)
			req := driver.DeployComposeRequest{WorkloadRef: driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}, TaskID: "deploy-one"}
			if f.mountless {
				req.ComposeYAML = `{"name":"stackpier-blog","services":{"web":{"image":"app"},"db":{"image":"db"}}}`
				req.PrepareVolumes = assertVolumeJournal(t)
			} else {
				req.ComposeYAML = `{"name":"stackpier-blog","services":{"web":{"image":"app"},"db":{"image":"db","volumes":[{"type":"volume","source":"data","target":"/db","read_only":true},{"type":"volume","source":"data","target":"/writer"}]}},"volumes":{"data":{"name":"archive"}}}`
				req.PrepareVolumes = assertVolumeJournal(t, driver.ComposeVolumeUse{LogicalName: "data", ActualName: "archive"})
			}
			v1 := req.ComposeYAML
			var prior []driver.ComposeVolumeBinding
			req.PublishedVolumeBindings = func(b []driver.ComposeVolumeBinding) { prior = slices.Clone(b) }
			if _, err := d.Deploy(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			req.ComposeDeployTaskIDs = []string{req.TaskID}
			sample, err := d.DeployedProjectVolumes(t.Context(), req.WorkloadRef, req.TaskID)
			if err != nil || len(sample.ContainerIDs) != 2 {
				t.Fatalf("sample %v %v", sample, err)
			}
			req.ComposeVolumeContainerIDs = sample.ContainerIDs
			req.PreviousVolumeBindings = func(_ context.Context, engine driver.ComposeEngine, revision int) ([]driver.ComposeVolumeBinding, error) {
				if engine != *req.ComposeEngine || revision != 1 {
					t.Fatal("wrong receipt scope")
				}
				return prior, nil
			}
			switch scenario {
			case "different ID":
				f.db.ID = f.db.ID[:12] + strings.Repeat("f", 52)
			case "wrong mode":
				f.db.Mounts[0].RW = true
			case "all missing":
				f.db.Mounts = []replicaMount{}
			case "part missing":
				f.db.Mounts = f.db.Mounts[:1]
			case "only unverified tmpfs":
				f.db.Mounts = []replicaMount{{Type: "tmpfs", Destination: "/db"}}
			case "extra volume", "extra bind", "extra tmpfs":
				f.db.Mounts = append(f.db.Mounts, replicaMount{Type: strings.TrimPrefix(scenario, "extra "), Destination: "/extra", Name: "other"})
			}
			req.TaskID, req.DeployedRevision, req.ComposeYAML = "deploy-two", 1, v2
			allow := scenario == "matching" || f.mountless
			var prepares int
			req.PrepareVolumes = func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
				prepares++
				return func(context.Context) error { return nil }, nil
			}
			_, err = d.Deploy(t.Context(), req)
			wantFile, wantUps, wantPrepares := v1, 1, 0
			var wantRetired []string
			if allow {
				wantFile, wantUps = v2, 2
			}
			if allow || f.reappears {
				wantPrepares = 1
				if !f.mountless {
					wantRetired = []string{"stop", "rm"}
				}
			}
			if (err == nil) != allow || err != nil && !strings.Contains(err.Error(), "cannot confirm the mounts") || !slices.Equal(f.retired, wantRetired) || f.ups != wantUps || prepares != wantPrepares || f.files[rvDir+"/compose.yaml"] != wantFile || !f.mountless && f.owners["archive"] != rvProject {
				t.Fatalf("retired=%v prepares=%d ups=%d err=%v", f.retired, prepares, f.ups, err)
			}
		})
	}
}
