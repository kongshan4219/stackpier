package driver

import (
	"encoding/json"
	"strings"
	"testing"
	"text/template"
)

// Execute the CLI projection on a typed wire response: simply feeding a
// malformed projection into the driver would miss range turning nil into [].
func TestMountInventoryProjection(t *testing.T) {
	const wire = `{"Id":"test","State":{"Status":"exited"},"Config":{"Env":["PRIVATE"],"Labels":{"com.docker.compose.service":"web","secret":"PRIVATE"}},"HostConfig":{"AutoRemove":true,"VolumesFrom":null}`
	for _, tc := range []struct {
		name, field string
		known       bool
	}{
		{"missing", "", false}, {"null", `,"Mounts":null`, false}, {"empty", `,"Mounts":[]`, true}, {"bind", `,"Mounts":[{"Type":"bind","Source":"/data","Destination":"/app","Mode":"PRIVATE"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response struct {
				ID     string `json:"Id"`
				State  struct{ Status string }
				Config struct {
					Env    []string
					Labels map[string]string
				}
				HostConfig struct {
					AutoRemove  bool
					VolumesFrom []string
				}
				Mounts []struct {
					Type, Source, Destination, Name, Mode string
					RW                                    bool
				}
			}
			if err := json.Unmarshal([]byte(wire+tc.field+"}"), &response); err != nil {
				t.Fatal(err)
			}
			for _, format := range []string{directMountFormat, downMountFormat} {
				tmpl := template.Must(template.New("inspect").Funcs(template.FuncMap{"json": func(v any) (string, error) { b, e := json.Marshal(v); return string(b), e }}).Parse(format))
				var out strings.Builder
				if err := tmpl.Execute(&out, response); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(out.String(), "PRIVATE") {
					t.Fatal("inspect disclosed an unrelated field")
				}
				var c directMountInspect
				if err := json.Unmarshal([]byte(out.String()), &c); err != nil {
					t.Fatal(err)
				}
				if c.AutoRemove == nil || !*c.AutoRemove || (c.checkAutoRemove() == nil) != tc.known {
					t.Fatalf("wrong AutoRemove decision for %s", tc.name)
				}
			}
		})
	}
}
