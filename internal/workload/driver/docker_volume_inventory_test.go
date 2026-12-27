package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

const inventoryProbe = "UID=0\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nDIRECT_ENDPOINT=unix:///run/test-engine.sock\nDIRECT_ENGINE=fixture\n"

func inventoryRef() WorkloadRef {
	return WorkloadRef{Target: remote.Target{Username: "root"}, ManagedRoot: "/opt/stackpier", Slug: "blog", ComposeEngine: &ComposeEngine{ID: "fixture", Endpoint: "unix:///run/test-engine.sock"}}
}

var inventoryID = strings.Repeat("a", 64)

const volumeRow = `{"Type":"volume","Destination":"/data","Name":"abc123","RW":false}`

func volumeProbeExec(t *testing.T, probe string) remote.Executor {
	t.Helper()
	return &stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
		if !strings.Contains(cmd, "probe_client DIRECT") {
			t.Fatalf("unexpected independent CLI call: %s", cmd)
		}
		return remote.CommandResult{Stdout: probe}, nil
	}}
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

func TestVolumeInventoryExactExistence(t *testing.T) {
	present := wireReply(200, `{"Name":"abc123","Mountpoint":"PRIVATE"}`)
	missing := wireReply(404, `{"message":"get abc123: no such volume"}`)
	unused := `{"Id":"` + inventoryID + `","Mounts":[]}`
	used := `{"Id":"` + strings.Repeat("b", 64) + `","State":"exited","Mounts":[` + volumeRow + `]}`
	for _, tc := range []struct{ name, list, inspect, state string }{
		{"present", `[` + unused + `]`, present, "unused"},
		{"absent", `[]`, missing, "absent"},
		{"third-party stopped read-only mount", `[` + unused + `,` + used + `]`, present, "in_use"},
		{"contradictory absence", `[` + used + `]`, missing, "unknown"},
		{"wrong volume", `[]`, wireReply(200, `{"Name":"abc123-other"}`), "unknown"},
		{"ambiguous volume", `[]`, wireReply(200, `{"Name":"PRIVATE","Name":"abc123"}`), "unknown"},
		{"foreign missing", `[]`, wireReply(404, `{"message":"get PRIVATE: no such volume"}`), "unknown"},
		{"driver error", `[]`, wireReply(500, `{"message":"get abc123: no such volume"}`), "unknown"},
		{"missing receipt", `[]`, "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, remove := range []bool{false, true} {
				duplex := &boundPipeFake{Executor: volumeProbeExec(t, inventoryProbe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, tc.list), tc.inspect, wireReply(204, "")}}
				d := NewDockerComposeDriver(duplex, nil)
				check, want := d.VolumeState, tc.state
				requests := []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1", "GET /v1.41/volumes/abc123"}
				if remove {
					check = d.DeleteVolume
					if want == "unused" {
						want = "deleted"
						requests = append(requests, "DELETE /v1.41/volumes/abc123")
					}
				}
				state, err := check(t.Context(), inventoryRef(), "abc123")
				if state != want || (err != nil) != (want == "unknown" || remove && want == "in_use") || !slices.Equal(duplex.requests, requests) {
					t.Fatalf("remove=%t: state=%q error=%v requests=%v", remove, state, err, duplex.requests)
				}
				assertInventorySafeError(t, err)
				if remove && want == "in_use" {
					assertVolumeConflict(t, err)
				}
			}
		})
	}
}

func TestVolumeInventoryDoesNotTrustPartialList(t *testing.T) {
	id := `"Id":"` + inventoryID + `"`
	for _, body := range []string{
		`null`, `{}`, `[`, `[null]`, `[{"Id":"truncated","Mounts":[]}]`,
		`[{` + id + `,"Mounts":[]},{` + id + `,"Mounts":[]}]`,
		`[{` + id + `,"Mounts":[` + volumeRow + `]},{}]`, // incomplete even after a positive match
		`[{` + id + `}]`, `[{` + id + `,"Mounts":null}]`, `[{` + id + `,"Mounts":{}}]`, `[{` + id + `,"Mounts":[null]}]`,
		`[{` + id + `,"Mounts":[{"Type":"new-driver","Destination":"/v","RW":true}]}]`,
		`[{` + id + `,"Mounts":[{"Type":"volume","Destination":"/v","RW":true}]}]`,
		`[{` + id + `,"Mounts":[{"Type":"volume","Destination":"relative","Name":"abc123","RW":true}]}]`,
		`[{` + id + `,"Mounts":[{"Type":"volume","Destination":"/v","Name":"abc123"}]}]`,
		`[{` + id + `,"Mounts":[` + volumeRow + `,` + volumeRow + `]}]`,
	} {
		duplex := &boundPipeFake{Executor: volumeProbeExec(t, inventoryProbe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, body)}}
		state, err := NewDockerComposeDriver(duplex, nil).DeleteVolume(t.Context(), inventoryRef(), "abc123")
		if state != "unknown" || err == nil || !slices.Equal(duplex.requests, []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1"}) {
			t.Fatalf("list %s: state=%s error=%v requests=%v", body, state, err, duplex.requests)
		}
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
