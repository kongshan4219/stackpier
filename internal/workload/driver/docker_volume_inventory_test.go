package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"text/template"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

const inventoryProbe = "UID=0\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nDIRECT_ENDPOINT=unix:///run/test-engine.sock\nDIRECT_ENGINE=fixture\n"

func inventoryRef() WorkloadRef {
	return WorkloadRef{ManagedRoot: "/opt/stackpier", Slug: "blog", ComposeEngine: &ComposeEngine{ID: "fixture", Endpoint: "unix:///run/test-engine.sock"}}
}

var inventoryID = strings.Repeat("a", 64)

const volumeRow = `{"Type":"volume","Destination":"/data","Name":"abc123","RW":false}`

type volumeFixture struct {
	probe, list, listWarning string
	containers               map[string]string
	inspect, remove          remote.CommandResult
	removeErr                error
	removeCalls              int
}

func newVolumeFixture() *volumeFixture {
	return &volumeFixture{probe: inventoryProbe, list: inventoryID, containers: map[string]string{inventoryID: `{"ID":"` + inventoryID + `","Mounts":[]}`}, inspect: remote.CommandResult{Stdout: "abc123\n"}, remove: remote.CommandResult{Stdout: "abc123\n"}}
}

func (f *volumeFixture) driver(t *testing.T) *DockerComposeDriver {
	t.Helper()
	return NewDockerComposeDriver(&stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
		if strings.Contains(cmd, "probe_client DIRECT") {
			return remote.CommandResult{Stdout: f.probe}, nil
		}
		if !strings.Contains(cmd, "env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock'") {
			t.Fatalf("query left bound Engine: %s", cmd)
		}
		switch {
		case strings.HasSuffix(cmd, "docker container ls -aq --no-trunc"):
			return remote.CommandResult{Stdout: f.list, Stderr: f.listWarning}, nil
		case strings.Contains(cmd, "docker container inspect --format"):
			for id, raw := range f.containers {
				if strings.HasSuffix(cmd, " -- '"+id+"'") {
					return remote.CommandResult{Stdout: raw}, nil
				}
			}
			return remote.CommandResult{ExitCode: 1, Stderr: "disappeared PRIVATE"}, nil
		case strings.Contains(cmd, "DOCKER_API_VERSION=1.41 docker volume inspect --format") && strings.HasSuffix(cmd, " -- 'abc123'"):
			return f.inspect, nil
		case strings.HasSuffix(cmd, "DOCKER_API_VERSION=1.41 docker volume rm -- 'abc123'"):
			f.removeCalls++
			return f.remove, f.removeErr
		default:
			t.Fatalf("unsafe or unexpected operation: %s", cmd)
			return remote.CommandResult{}, nil
		}
	}}, nil)
}

// The attachment and absence are individually valid observations, but they
// cannot both describe one complete state. Never authorize a delete on this basis.
func TestVolumeInventoryContradictoryAbsence(t *testing.T) {
	f := newVolumeFixture()
	f.containers[inventoryID] = `{"ID":"` + inventoryID + `","Mounts":[` + volumeRow + `]}`
	f.inspect = remote.CommandResult{ExitCode: 1, Stderr: "Error: No such volume: abc123"}
	got, err := f.driver(t).DeleteVolume(t.Context(), inventoryRef(), "abc123")
	if got != "unknown" || err == nil || f.removeCalls != 0 {
		t.Fatalf("contradictory check: %s, %v", got, err)
	}
}

func assertInventorySafeError(t *testing.T, err error) {
	t.Helper()
	b, _ := json.Marshal(err)
	if strings.Contains(fmt.Sprintf("%s %v", b, err), "PRIVATE") {
		t.Fatal("inventory error leaked a private value")
	}
}
func assertVolumeConflict(t *testing.T, err error) {
	t.Helper()
	var app *apperr.AppError
	if !errors.As(err, &app) || app.Status != http.StatusConflict || app.Code != apperr.CodeConflict {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestVolumeInventoryRechecksAllContainers(t *testing.T) {
	f := newVolumeFixture()
	d := f.driver(t)
	ref := inventoryRef()
	if got, err := d.VolumeState(t.Context(), ref, "abc123"); got != "unused" || err != nil {
		t.Fatalf("initial state: %q, %v", got, err)
	}
	// Outside, stopped, one-off, read-only; none of those narrow occupancy.
	other := strings.Repeat("b", 64)
	f.list += "\n" + other
	f.containers[other] = `{"ID":"` + other + `","Mounts":[` + volumeRow + `]}`
	if got, err := d.VolumeState(t.Context(), ref, "abc123"); got != "in_use" || err != nil {
		t.Fatalf("occupied state: %q, %v", got, err)
	}
	got, err := d.DeleteVolume(t.Context(), ref, "abc123")
	if got != "in_use" || f.removeCalls != 0 {
		t.Fatalf("occupied: %q; deletes=%d", got, f.removeCalls)
	}
	assertVolumeConflict(t, err)
	delete(f.containers, inventoryID)
	f.list = other + "\n" + inventoryID // incomplete even after a positive match
	if _, err := d.VolumeState(t.Context(), ref, "abc123"); err == nil {
		t.Fatal("partial container scan reported as complete")
	}
}

func TestVolumeInventoryRefusesIncompleteMounts(t *testing.T) {
	for _, fields := range []string{
		"", `,"Mounts":null`, `,"Mounts":{}`, `,"Mounts":[null]`, `,"Mounts":[{}]`,
		`,"Mounts":[{"Type":"new-driver","Destination":"/v","RW":true}]`,
		`,"Mounts":[{"Type":"volume","Destination":"/v","RW":true}]`,
		`,"Mounts":[{"Type":"volume","Name":"known","Destination":"relative","RW":true}]`,
		`,"Mounts":[{"Type":"volume","Name":"known","Destination":"/v"}]`,
		`,"Mounts":[` + volumeRow + `,` + volumeRow + `]`,
	} {
		t.Run(fields, func(t *testing.T) {
			f := newVolumeFixture()
			f.containers[inventoryID] = `{"ID":"` + inventoryID + `"` + fields + `}`
			got, err := f.driver(t).DeleteVolume(t.Context(), inventoryRef(), "abc123")
			if got != "unknown" || err == nil || f.removeCalls != 0 {
				t.Fatalf("got %q, %v; deletes=%d", got, err, f.removeCalls)
			}
		})
	}
}

func TestVolumeInventoryDoesNotTrustPartialList(t *testing.T) {
	for _, change := range []func(*volumeFixture){
		func(f *volumeFixture) { f.listWarning = "partial results PRIVATE" },
		func(f *volumeFixture) { f.list += "\n" + inventoryID },
		func(f *volumeFixture) { f.list += "\ntruncated" },
		func(f *volumeFixture) { f.containers[inventoryID] = `{"ID":"other","Mounts":[]}` },
	} {
		f := newVolumeFixture()
		change(f)
		got, err := f.driver(t).DeleteVolume(t.Context(), inventoryRef(), "abc123")
		if got != "unknown" || err == nil || f.removeCalls != 0 {
			t.Fatalf("partial scan authorized removal: %s, %v", got, err)
		}
		assertInventorySafeError(t, err)
	}
}

func TestVolumeInventoryExactExistence(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr, state string
		exit                        int
	}{
		{"exact name", "abc123\n", "", "unused", 0},
		{"authoritative absence", "\n", "Error response from daemon: get abc123: no such volume", "absent", 1},
		{"CLI not found response", "\n", "Error: No such volume: abc123", "absent", 1},
		{"prefix match", "abc123-other", "", "unknown", 0},
		{"unexpected missing name", "", "Error response from daemon: get PRIVATE: no such volume", "unknown", 1},
		{"driver error", "", "failed to read PRIVATE: no such volume", "unknown", 1},
		{"incompatible minimum API", "", "Error response from daemon: client version 1.41 is too old", "unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVolumeFixture()
			f.inspect = remote.CommandResult{Stdout: tc.stdout, Stderr: tc.stderr, ExitCode: tc.exit}
			d := f.driver(t)
			ref := inventoryRef()
			got, err := d.VolumeState(t.Context(), ref, "abc123")
			if got != tc.state || (err != nil) != (got == "unknown") {
				t.Fatalf("state=%q, err=%v", got, err)
			}
			assertInventorySafeError(t, err)
			if got != "unused" {
				got, err = d.DeleteVolume(t.Context(), ref, "abc123")
				if got != tc.state || (err != nil) != (got == "unknown") || f.removeCalls != 0 {
					t.Fatalf("delete=%q, err=%v; attempts=%d", got, err, f.removeCalls)
				}
			}
		})
	}
}

// Exercise the actual CLI projection, not just its downstream JSON decoder.
func TestVolumeInventoryProjection(t *testing.T) {
	for _, wire := range []string{`{}`, `{"Mounts":null}`, `{"Mounts":[]}`, `{"Mounts":[{"Type":"bind","Source":"PRIVATE","Destination":"/ok","RW":true}]}`} {
		var obj struct {
			ID     string
			Config struct{ Env []string }
			Mounts []struct {
				Type, Name, Source, Destination string
				RW                              bool
			}
		}
		if err := json.Unmarshal([]byte(wire), &obj); err != nil {
			t.Fatal(err)
		}
		obj.Config.Env = []string{"PRIVATE"}
		tmpl := template.Must(template.New("cli").Funcs(template.FuncMap{"json": func(v any) (string, error) { b, e := json.Marshal(v); return string(b), e }}).Parse(inventoryMountFormat))
		var b strings.Builder
		if err := tmpl.Execute(&b, obj); err != nil {
			t.Fatal(err)
		}
		var got struct{ Mounts []map[string]any }
		if json.Unmarshal([]byte(b.String()), &got) != nil || (got.Mounts == nil) != (obj.Mounts == nil) || strings.Contains(b.String(), "PRIVATE") {
			t.Fatalf("bad projection: %s", b.String())
		}
	}
}
