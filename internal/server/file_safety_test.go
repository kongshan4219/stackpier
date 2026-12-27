package server

import (
	"github.com/google/uuid"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrustedFileParents(t *testing.T) {
	cases := []struct {
		name, metadata string
		safe           bool
	}{
		{"root folders", "0:755:directory:1:1\n0:755:directory:1:2", true},
		{"sticky ancestor protects root child", "0:1777:directory:1:1\n0:700:directory:1:2", true},
		{"sticky immediate parent", "0:755:directory:1:1\n0:1777:directory:1:2", false},
		{"user owned directory", "0:755:directory:1:1\n1000:755:directory:1:2", false},
		{"writable ancestor", "0:777:directory:1:1\n0:700:directory:1:2", false},
		{"symlink ancestor", "0:755:symbolic link:1:1\n0:700:directory:1:2", false},
		{"group writable", "0:755:directory:1:1\n0:775:directory:1:2", false},
		{"malformed", "0:755:directory:1:1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trustedDirectoryChain(tc.metadata, 2); got != tc.safe {
				t.Fatalf("trusted=%v want %v", got, tc.safe)
			}
		})
	}
	if got := parentPaths("/tmp/root-owned/file"); strings.Join(got, ",") != "/,/tmp,/tmp/root-owned" {
		t.Fatal(got)
	}
}

func TestFileStageJournalSurvivesRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".file-staging")
	s := &Service{}
	if err := s.ConfigureFileStaging(dir); err != nil {
		t.Fatal(err)
	}
	stage := fileStage{Dir: "/var/tmp/.stackpier-" + uuid.NewString(), Parent: strings.Repeat("a", 64), Identity: "1:2:0:700:directory"}
	r := stageReceipt{OperationID: uuid.NewString(), Server: "srv", ServerIdentity: strings.Repeat("b", 64), Stage: stage}
	if err := s.recordStage(r); err != nil {
		t.Fatal(err)
	}
	restarted := &Service{}
	if err := restarted.ConfigureFileStaging(dir); err != nil {
		t.Fatal(err)
	}
	got := restarted.outstandingStages("srv", r.ServerIdentity)
	if len(got) != 1 || *got[0].stage != stage {
		t.Fatal(got)
	}
	if len(restarted.outstandingStages("other", r.ServerIdentity)) != 0 || len(restarted.outstandingStages("srv", strings.Repeat("c", 64))) != 0 {
		t.Fatal("identity scope not bound")
	}
	if err := restarted.clearStage(r.OperationID); err != nil {
		t.Fatal(err)
	}
	if len(restarted.outstandingStages("srv", r.ServerIdentity)) != 0 {
		t.Fatal("cleared receipt persisted")
	}
}
