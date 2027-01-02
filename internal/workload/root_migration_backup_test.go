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

func TestFreshRunRejectsChangedOperationalLimits(t *testing.T) {
	p := publishedInputs{work: Workload{ServerID: "s", ProjectStatus: ProjectStatus{TemplateID: "t"}}, source: backup.Source{ApprovalDigest: "same", Version: 3, Revision: 2, TimeoutSec: 120, MaxBytes: 100, RequiresRunning: true}}
	r := backup.Run{Source: backup.Source{ServerID: "s", TemplateID: "t", Version: 3, Revision: 2, ApprovalDigest: "same", TimeoutSec: 60, MaxBytes: 100, RequiresRunning: true}}
	if frozenSource(p, r, false) || !frozenSource(p, r, true) {
		t.Fatal("queued export must reject changed timeout; existing recovery remains valid")
	}
	r.Source.TimeoutSec = 120
	if !frozenSource(p, r, false) {
		t.Fatal("matching run rejected")
	}
	r.Source.MaxBytes = 99
	if frozenSource(p, r, false) {
		t.Fatal("changed size bound accepted")
	}
	r.Source.MaxBytes = 100
	r.Source.RequiresRunning = false
	if frozenSource(p, r, false) {
		t.Fatal("changed runtime condition accepted")
	}
}

func TestLegacyTemplateScopeResumeOnly(t *testing.T) {
	p := publishedInputs{
		work:                 Workload{ServerID: "s", ProjectStatus: ProjectStatus{TemplateID: "t"}},
		source:               backup.Source{ApprovalDigest: "new", Version: 3, Revision: 2, RunAs: "root"},
		legacyTemplateDigest: "old", legacyConfig: backup.TemplateBackupConfig{RunAs: "app"},
	}
	r := backup.Run{Source: backup.Source{ServerID: "s", TemplateID: "t", Version: 3, Revision: 2, ApprovalDigest: "old", RunAs: "app"}}
	if frozenSource(p, r, false) || !frozenSource(p, r, true) {
		t.Fatal("historical scope must only permit resume")
	}
	r.Source.RunAs = "other"
	if frozenSource(p, r, true) {
		t.Fatal("historical source accepted wrong owner")
	}
	r.Source.ApprovalDigest = "new"
	if frozenSource(p, r, false) {
		t.Fatal("new export accepted non-root owner")
	}
	r.Source.RunAs = "root"
	if !frozenSource(p, r, false) {
		t.Fatal("new root source rejected")
	}
}
