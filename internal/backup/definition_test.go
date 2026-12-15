package backup

import (
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/artifact"
)

const sampleDefinition = `{"schema_version":1,"methods":[{"id":"full","name":"MySQL","kind":"script","entry":"dump.sh","interpreter":"/bin/sh","dependencies":["lib.sh"],"run_as":"mysql","env_names":["MYSQL_PWD"],"timeout_sec":600,"max_bytes":1200000,"max_entries":10,"format_id":"mysql-full-sql","format_version":1,"outputs":[{"path":"all_databases.sql","type":"file","required":true,"allow_empty":false}]}],"restore_profiles":[{"id":"mysql","format_id":"mysql-full-sql","format_version":1,"workload_types":["docker_compose"],"compatibility":"mysql-8","mode":"copy_before_start","target":"sql","owner":"root","permissions":448}]}`

func TestDefinitionAuthorizationAndSafety(t *testing.T) {
	v := artifact.Version{Number: 3, Entries: []artifact.Entry{{Path: "dump.sh", Type: "file", Mode: 0644, SHA: strings.Repeat("1", 64)}, {Path: "lib.sh", Type: "file", Mode: 0644, SHA: strings.Repeat("2", 64)}, {Path: "notes", Type: "file", Mode: 0644, SHA: strings.Repeat("3", 64)}}}
	parse := func() string {
		d, e := parseDefinition([]byte(sampleDefinition), v)
		if e != nil || !d.Valid || d.Enabled || len(d.Methods) != 1 || len(d.Methods[0].Files) != 2 || d.Methods[0].Digest == "" {
			t.Fatalf("definition %v %v", d, e)
		}
		if !slices.Equal(d.RestoreProfiles[0].RequiredChecks(), []string{"tables", "records", "routines", "accounts", "login"}) {
			t.Fatal("missing MySQL business checks")
		}
		return d.Methods[0].Digest
	}
	first := parse()
	v.Entries[2].SHA = strings.Repeat("4", 64)
	if parse() != first {
		t.Fatal("unrelated change requires approval")
	}
	v.Entries[1].SHA = strings.Repeat("5", 64)
	if parse() == first {
		t.Fatal("dependency change not detected")
	}
	for before, after := range map[string]string{
		`"schema_version":1`:  `"schema_version":2`,
		`"id":"full"`:         `"id":"other","id":"full"`,
		`"name":"MySQL"`:      `"name":"MySQL","Name":"test"`,
		`"lib.sh"`:            `"../lib.sh"`,
		`"dump.sh"`:           `"unknown"`,
		`"mysql"`:             `"root;uname"`,
		`"MYSQL_PWD"`:         `"LD_PRELOAD"`,
		`"/bin/sh"`:           `"/bin/sh -c"`,
		`"target":"sql"`:      `"target":"sql/subdir"`,
		`"all_databases.sql"`: `"other.sql"`,
		`"allow_empty":false`: `"allow_empty":true`,
		`"max_entries":10`:    `"max_entries":0`,
		`"permissions":448`:   `"permissions":448,"checks":["login","login"]`,
	} {
		raw := strings.Replace(sampleDefinition, before, after, 1)
		if _, err := parseDefinition([]byte(raw), v); err == nil {
			t.Errorf("accepted %s", after)
		}
	}
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "COMPOSE_PROJECT_NAME", "COMPOSE_FILE", "BASH_ENV"} {
		if _, err := parseDefinition([]byte(strings.Replace(sampleDefinition, "MYSQL_PWD", key, 1)), v); err == nil {
			t.Errorf("accepted reserved variable %s", key)
		}
	}
	v.Entries = append(v.Entries, artifact.Entry{Path: "data", Type: "directory"})
	if _, err := parseDefinition([]byte(sampleDefinition), v); err == nil {
		t.Fatal("template owns MySQL runtime")
	}
}
