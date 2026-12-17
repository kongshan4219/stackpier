package certsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/remote"
)

type stubDuplex struct {
	stream io.ReadWriter
	err    error
}

func (s stubDuplex) Exec(context.Context, remote.Target, string) (remote.CommandResult, error) {
	return remote.CommandResult{}, s.err
}
func (s stubDuplex) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "", s.err
}
func (s stubDuplex) ExecDuplex(_ context.Context, _ remote.Target, _ string, exchange func(io.ReadWriter) error) error {
	return exchange(s.stream)
}

func TestRemoteCommitProtocol(t *testing.T) {
	for _, tc := range []struct {
		reply, want string
		allow       bool
	}{
		{`{"status":"synced","delivery_id":"del","directory_identity":"owner"}`, ResultSynced, true},
		{`{"status":"superseded"}`, ResultSuperseded, false},
		{`{"status":"needs_review","error":"transfer_failed"}`, ResultNeedsReview, true},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var sent bytes.Buffer
			stream := struct {
				io.Reader
				io.Writer
			}{strings.NewReader(`{"status":"need_upload","directory_identity":"owner","first_delivery":true}
{"status":"ready","delivery_id":"del","directory_identity":"owner"}
` + tc.reply + "\n"), &sent}
			driver := newSSHRemoteDriver(stubDuplex{stream: stream})
			res, err := driver.Sync(t.Context(), remote.Target{Username: "root", HostKeyFingerprint: "trusted"}, RemoteSyncRequest{
				OperationID: "op", DeliveryID: "del",
				PrepareUpload: func(context.Context, bool, string, string) (map[string][]byte, bool, error) {
					return map[string][]byte{"privkey.pem": []byte("synthetic")}, true, nil
				},
				AuthorizeSwitch: func(context.Context) (bool, error) {
					if !strings.Contains(sent.String(), "privkey.pem") {
						t.Fatal("authorization before transfer")
					}
					return tc.allow, nil
				},
			})
			if err != nil || res.Status != tc.want || !res.UploadSent {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			lines := strings.Split(strings.TrimSpace(sent.String()), "\n")
			var commit map[string]any
			if len(lines) != 3 || json.Unmarshal([]byte(lines[2]), &commit) != nil || commit["commit"] != tc.allow || commit["operation_id"] != "op" || commit["delivery_id"] != "del" {
				t.Fatal("missing or incorrect commit message")
			}
		})
	}
}

func TestRemoteCommandPrivilegeAndHostKeyGuards(t *testing.T) {
	// Non-root without sudo must be rejected before invoking SSH.
	if _, err := buildRemoteCommand(remote.Target{Username: "ops", UseSudo: false}); err == nil {
		t.Fatal("non-root without sudo allowed")
	}
	cmdRoot, err := buildRemoteCommand(remote.Target{Username: "root", UseSudo: false})
	if err != nil || strings.Contains(cmdRoot, "sudo") || !strings.Contains(cmdRoot, "python3 -I -c") {
		t.Fatalf("unexpected root command: %q %v", cmdRoot, err)
	}
	cmdSudo, err := buildRemoteCommand(remote.Target{Username: "ops", UseSudo: true})
	if err != nil || !strings.Contains(cmdSudo, "sudo -n") {
		t.Fatalf("unexpected sudo command: %q %v", cmdSudo, err)
	}

	drv := newSSHRemoteDriver(nil)
	if _, err := drv.Sync(t.Context(), remote.Target{Username: "root", HostKeyFingerprint: ""}, RemoteSyncRequest{}); err == nil {
		t.Fatal("empty host key fingerprint accepted by driver.Sync")
	}
	if _, err := drv.Reconcile(t.Context(), remote.Target{Username: "root", HostKeyFingerprint: ""}, RemoteReconcileRequest{}); err == nil {
		t.Fatal("empty host key fingerprint accepted by driver.Reconcile")
	}
}

func TestRemoteSyncPythonSyntax(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		py, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("python not installed on test host")
	}
	cmd := exec.CommandContext(t.Context(), py, "-c", "import ast, sys; ast.parse(sys.stdin.read())")
	cmd.Stdin = strings.NewReader(remoteSyncScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("remote_sync.py syntax error: %v\n%s", err, out)
	}
}

func TestPublicationExcludesFinalSwitch(t *testing.T) {
	vault := material.New(nil, t.TempDir())
	release, err := vault.AcquireSwitch(t.Context(), "A")
	if err != nil {
		t.Fatal(err)
	}
	other, err := vault.AcquireSwitch(t.Context(), "B")
	if err != nil {
		t.Fatal(err)
	}
	other()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := vault.AcquireSwitch(ctx, "A"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overlapping switch: %v", err)
	}
	release()
	again, err := vault.AcquireSwitch(t.Context(), "A")
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestRemoteFaults(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		py, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("Python not installed")
	}
	if out, err := exec.CommandContext(t.Context(), py, "-B", "remote_fault_test.py").CombinedOutput(); err != nil {
		t.Fatalf("remote fault cases: %v %s", err, out)
	}
}
