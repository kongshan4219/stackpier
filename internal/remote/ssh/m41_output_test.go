package ssh_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestM41ComposeActionOutput(t *testing.T) {
	srv, client, target := setupTransport(t)
	// A behavioral RED on clients which only support merged output.
	split, ok := any(client).(remote.SplitStreamExecutor)
	if !ok {
		t.Fatal("SSH client has no pipe-preserving streaming capability")
	}
	srv.setExecHandler(func(string) execResponse {
		return execResponse{stdout: "Container x Restar", stderr: "ted\n", exitCode: 17}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var out, diag, merged bytes.Buffer
	tail, code, err := split.ExecStreamSplit(ctx, target, "fixture", io.MultiWriter(&out, &merged), io.MultiWriter(&diag, &merged), 5)
	if err != nil || code != 17 || out.String() != "Container x Restar" || diag.String() != "ted\n" {
		t.Fatalf("lost pipe identity or exit status: stdout=%q stderr=%q code=%d err=%v", out.String(), diag.String(), code, err)
	}
	if tail != merged.String()[merged.Len()-5:] {
		t.Fatal("private tail does not match bounded, serialized delivery order")
	}
}
