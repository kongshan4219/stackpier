package driver

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

type testDuplex struct {
	io.Reader
	io.Writer
}

func TestBackupControlResponses(t *testing.T) {
	for _, tc := range []struct {
		action, status, digest string
		valid                  bool
	}{
		{"status", "", "", false},
		{"status", "sealed", strings.Repeat("A", 64), false},
		{"status", "unknown", "", true},
		{"status", "not_started", "", false},
		{"status", "failed", strings.Repeat("c", 64), false},
		{"begin", "not_started", "", true},
		{"ack", "acknowledged", "", true},
		{"discard", "acknowledged", strings.Repeat("a", 64), false},
	} {
		req := BackupCommand{Protocol: 1, RequestID: "r", AttemptID: "a", Action: tc.action}
		raw, _ := json.Marshal(BackupResult{Protocol: 1, RequestID: "r", AttemptID: "a", Action: tc.action, Status: tc.status, ManifestDigest: tc.digest})
		frame := bytes.NewBuffer(binary.BigEndian.AppendUint32(nil, uint32(len(raw))))
		frame.Write(raw)
		if _, err := backupExchange(testDuplex{frame, io.Discard}, req, io.Discard); (err == nil) != tc.valid {
			t.Errorf("action %s status %q valid %v: %v", tc.action, tc.status, tc.valid, err)
		}
	}
}

func TestBackupPreflightGuardsCommand(t *testing.T) {
	ref := WorkloadRef{ManagedRoot: "/opt/stackpier", Slug: "demo", Target: remote.Target{ServerID: "s", HostKeyFingerprint: "sample"}}
	digest := strings.Repeat("a", 64)
	for _, test := range []string{"", "oversized", "foreign_server", "wrong_workload", "host_unverified", "empty_revision", "stale_release", "status_with_env"} {
		target := ref
		c := BackupCommand{Action: "begin", Identity: ProjectIdentity{ID: "w", Server: "s", Slug: "demo", TemplateID: "t", Type: "binary"},
			AttemptID: "operation", RequestID: "request", ApprovalDigest: digest, Method: "sample", ReleaseTask: "r", Version: 1, Revision: 1, EnvSHA: digest,
			Release: &Release{ID: "w", Task: "r", Version: 1, Revision: 1}}
		switch test {
		case "oversized":
			c.Env = map[string]string{"TOKEN": strings.Repeat("x", 65536)}
		case "foreign_server":
			target.Target.ServerID = "other"
		case "wrong_workload":
			c.Release.ID = "other"
		case "host_unverified":
			target.Target.HostKeyFingerprint = ""
		case "empty_revision":
			c.Revision = 0
		case "stale_release":
			c.Release.Revision++
		case "status_with_env":
			c.Action = "status"
			c.Env = map[string]string{"TOKEN": "do not send"}
		}
		if err := c.Validate(target); (err == nil) != (test == "") {
			t.Errorf("test %q %v", test, err)
		}
	}
}

func TestBackupExchangeRejectsBadFrames(t *testing.T) {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("body")))
	m := strings.Repeat("e", 64)
	req := BackupCommand{Protocol: 1, RequestID: "r", AttemptID: "a", Action: "fetch", ManifestDigest: m, SHA: sum, Size: 4}
	res := BackupResult{Protocol: 1, RequestID: "r", AttemptID: "a", Action: "fetch", ManifestDigest: m, SHA: sum, Length: 4, Status: "sealed"}
	for _, bad := range []string{"", "short", "extra", "swapped", "attempt", "length", "digest", "oversized", "manifest", "duplicate"} {
		test := res
		body := "body"
		switch bad {
		case "short":
			body = "bod"
		case "extra":
			body = "body!"
		case "swapped":
			body = "yodb"
		case "attempt":
			test.AttemptID = "other"
		case "length":
			test.Length = -1
		case "digest":
			test.SHA = m
		case "manifest":
			test.ManifestDigest = sum
		}
		raw, _ := json.Marshal(test)
		if bad == "duplicate" {
			raw = append([]byte(`{"attempt_id":"other",`), raw[1:]...)
		}
		frame := bytes.NewBuffer(nil)
		n := uint32(len(raw))
		if bad == "oversized" {
			n = 65537
		}
		binary.Write(frame, binary.BigEndian, n)
		frame.Write(raw)
		frame.WriteString(body)
		var in, out bytes.Buffer
		_, err := backupExchange(testDuplex{frame, &in}, req, &out)
		if bad == "" && (err != nil || out.String() != "body" || in.Len() < 5) {
			t.Fatalf("valid request %v", err)
		}
		if bad != "" && err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
