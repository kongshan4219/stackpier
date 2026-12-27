package workload

import (
	"github.com/kongshan4219/stackpier/internal/backup"
	"testing"
)

func TestRootMigrationResumeOnly(t *testing.T) {
	p := publishedInputs{work: Workload{ServerID: "s", ProjectStatus: ProjectStatus{TemplateID: "t"}}, source: backup.Source{ApprovalDigest: "new", Version: 3, Revision: 2}, legacyApprovalDigest: "old"}
	r := backup.Run{Source: backup.Source{ServerID: "s", TemplateID: "t", Version: 3, Revision: 2, ApprovalDigest: "old"}}
	if frozenSource(p, r, false) || !frozenSource(p, r, true) {
		t.Fatal("old scope must be allowed only for resume")
	}
	r.Source.ServerID = "other"
	if frozenSource(p, r, true) {
		t.Fatal("changed target accepted")
	}
}
