package backup

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
)

func TestWebhookPolicyAndBoundedResponses(t *testing.T) {
	var requests atomic.Int32
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer private-token" {
			t.Error("credential not supplied")
		}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/large":
			io.WriteString(w, strings.Repeat("x", 65537))
		default:
			w.WriteHeader(204)
		}
	}))
	defer tlsServer.Close()
	roots := x509.NewCertPool()
	roots.AddCert(tlsServer.Certificate())
	credential := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(credential, []byte("private-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hook := config.BackupWebhook{ID: "health", URL: tlsServer.URL, CredentialFile: credential, AllowedCIDRs: []string{"127.0.0.1/32"}}
	ctx := context.Background()
	if got := sendWebhook(ctx, hook, "{}", roots); got != "" {
		t.Fatal(got)
	}
	hook.URL = tlsServer.URL + "/redirect"
	if got := sendWebhook(ctx, hook, "{}", roots); got != "response_rejected" || requests.Load() != 2 {
		t.Fatal(got)
	}
	hook.URL = tlsServer.URL + "/large"
	if got := sendWebhook(ctx, hook, "{}", roots); got != "invalid_response" {
		t.Fatal(got)
	}
	if runtime.GOOS != "windows" {
		if e := os.Chmod(credential, 0644); e != nil {
			t.Fatal(e)
		}
		if got := sendWebhook(ctx, hook, "{}", roots); got != "credential_unavailable" {
			t.Fatal(got)
		}
	}
	hook.AllowedCIDRs = []string{"192.0.2.0/24"}
	if got := sendWebhook(ctx, hook, "{}", roots); got != "address_denied" || requests.Load() != 3 {
		t.Fatal(got)
	}
	if allowedAddress(netip.MustParseAddr("::ffff:127.0.0.1"), hook.AllowedCIDRs) {
		t.Fatal("mapped IP bypass")
	}
}

func TestNotificationFailureNeverRestartsBatch(t *testing.T) {
	c, r, p, _ := planFixture(t)
	ctx := t.Context()
	p.WebhookIDs = []string{"lost"}
	result, err := c.manual(ctx, frozenPlan{Plan: p}, "")
	if err != nil {
		t.Fatal(err)
	}
	id := result.(map[string]string)["batch_id"]
	if _, err = c.db.Exec("UPDATE backup_batches SET status='running' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err = c.db.Exec("UPDATE backup_items SET status='failed' WHERE batch_id=?", id); err != nil {
		t.Fatal(err)
	}
	if err = c.finish(ctx, id); err != nil {
		t.Fatal(err)
	}
	b, err := c.Batch(ctx, id)
	if err != nil || len(b.Notifications) != 1 || b.Status != "failed" {
		t.Fatal(b, err)
	}
	if err = c.deliver(ctx, b.Notifications[0].EventID, "lost"); err == nil {
		t.Fatal("unconfigured destination")
	}
	b, err = c.Batch(ctx, id)
	if err != nil || b.Notifications[0].Status != "failed" || len(r.queued) != 0 || b.Status != "failed" {
		t.Fatal(b, err)
	}
}
