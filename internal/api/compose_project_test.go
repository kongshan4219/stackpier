package api_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestM6ComposeProject(t *testing.T) {
	b := binaryFixture(t)
	b.call("POST", "workloads", systemdDraft("dockerfile", "web", "running", map[string]any{"dockerfile": "bin/server"}), 400)
	draft := func(file string) string {
		return systemdDraft("docker_compose", "web", "running", map[string]any{"compose_file": file})
	}
	for _, file := range []string{"", "../bin/server", "bin", "missing"} {
		b.call("POST", "workloads", draft(file), 400)
	}
	w := b.call("POST", "workloads", draft("bin/server"), 201)
	if spec := w["spec_json"].(map[string]any); len(spec) != 1 || spec["compose_file"] != "bin/server" {
		t.Fatal(spec)
	}
	path := "workloads/" + w["id"].(string)
	for _, bad := range []string{`{"spec_json":{"compose_file":"bin/server","pull":true}}`, `{"spec_json":{"compose_yaml":"services: {}"}}`, `{"spec_json":{"working_dir":".","compose_file":"bin/server"}}`, `{"desired_state":"enabled"}`} {
		b.call("PATCH", path, bad, 400)
	}
	for _, q := range []string{"service=%ZZ", "service=", "service=api&service=db", "service=--all", "lines=0", "lines=2001", "lines=1&lines=2"} {
		b.call("GET", path+"/logs?"+q, "", 400)
	}
	b.call("POST", path+"/actions/start?service=api", "", 400)
	b.call("POST", path+"/actions/start", `{"service":"api"}`, 400)
	for _, spec := range []string{
		"services:\n  api:\n    build: https://example.invalid/src",
		"services:\n  api:\n    build: /etc",
		"services:\n  api:\n    build: {context: .., dockerfile: ../Dockerfile}",
		"services:\n  api:\n    image: test\n    volumes: [../../data:/data]",
		"services:\n  api:\n    image: test\n    volumes: [./missing:/data]",
	} {
		b.add("one", spec)
		p := b.call("POST", path+"/deploy-preview", "", 200)
		if p["deploy_token"] != nil || len(p["conflicts"].([]any)) == 0 {
			t.Fatal(spec, p)
		}
	}
}

func TestM6ComposeOfflineAndReplicaDetails(t *testing.T) {
	b := binaryFixture(t)
	w := b.call("POST", "workloads", systemdDraft("docker_compose", "web", "running", map[string]any{"compose_file": "bin/server"}), 201)
	path := "workloads/" + w["id"].(string)
	const time = "2026-12-13T10:00:00+08:00"
	if _, err := b.db.Exec(`UPDATE workloads SET observed_state='running',last_synced_at=?,runtime_json='{"Services":[{"service":"web","containers":[{"id":"private-id","image":"private-image","name":"web-1","state":"running","health":"none","exit_code":null}]}]}' WHERE id=?`, time, w["id"]); err != nil {
		t.Fatal(err)
	}
	detail := b.call("GET", path, "", 200)
	svc := detail["compose_services"].([]any)[0].(map[string]any)
	replica := svc["containers"].([]any)[0].(map[string]any)
	if replica["name"] != "web-1" || replica["id"] != nil || replica["image"] != nil {
		t.Fatal(replica)
	}
	if _, err := b.db.Exec("UPDATE servers SET status='offline' WHERE id='s'"); err != nil {
		t.Fatal(err)
	}
	detail = b.call("GET", path, "", 200)
	if value, ok := detail["compose_services"]; !ok || value != nil || detail["observed_state"] != "server_offline" || detail["last_synced_at"] != time {
		t.Fatal(detail)
	}
}

// The fixture has no Engine. Valid candidates must reach its read-only
// Engine check. Invalid build paths must fail on the manager before SSH.
func TestM6ComposePreviewSources(t *testing.T) {
	b := binaryFixture(t)
	dir := filepath.Join(b.templatePath("one"), "bin")
	for name, data := range map[string]string{"Dockerfile": "FROM scratch", ".env": "SOURCE=."} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SOURCE", "/must/not/use")
	w := b.call("POST", "workloads", systemdDraft("docker_compose", "web", "running", map[string]any{"compose_file": "bin/server"}), 201)
	path := "workloads/" + w["id"].(string)
	for _, spec := range []string{
		"services:\n  api:\n    image: redis",
		"services:\n  api:\n    build: .\n    volumes: ['../data:/data','./Dockerfile:/file:ro']",
		"services:\n  api:\n    build: $SOURCE",
	} {
		b.add("one", spec)
		b.call("POST", path+"/deploy-preview", "", 422)
	}
	b.call("PATCH", path, `{"env_json":{"SOURCE":"/private-secret"}}`, 200)
	b.add("one", "services:\n  api:\n    image: test\n    build: $SOURCE")
	p := b.call("POST", path+"/deploy-preview", "", 200)
	if p["deploy_token"] != nil || !strings.Contains(p["conflicts"].([]any)[0].(map[string]any)["reason"].(string), "build") {
		t.Fatal(p)
	}
}
