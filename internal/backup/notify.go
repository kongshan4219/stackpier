package backup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
)

func allowedAddress(ip netip.Addr, ranges []string) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	for _, prefix := range ranges {
		if p, err := netip.ParsePrefix(prefix); err == nil && p.Contains(ip) {
			return true
		}
	}
	return false
}

// SendWebhook delivers an event to an administrator-configured HTTPS destination.
func SendWebhook(ctx context.Context, h config.BackupWebhook, body string) string {
	return sendWebhook(ctx, h, body, nil)
}

func sendWebhook(ctx context.Context, h config.BackupWebhook, body string, roots *x509.CertPool) string {
	u, err := url.Parse(h.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.Fragment != "" {
		return "invalid_destination"
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 {
		return "resolve_failed"
	}
	for _, ip := range ips {
		if !allowedAddress(ip, h.AllowedCIDRs) {
			return "address_denied"
		}
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	// Dial the validated literal and preserve the original name for TLS.
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16384,
		TLSClientConfig: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12, RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		}}
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, strings.NewReader(body))
	if err != nil {
		return "invalid_destination"
	}
	req.Header.Set("Content-Type", "application/json")
	if h.CredentialFile != "" {
		st, err := os.Lstat(h.CredentialFile)
		if err != nil || !st.Mode().IsRegular() || runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 || st.Size() > 4096 {
			return "credential_unavailable"
		}
		f, err := os.Open(h.CredentialFile)
		if err != nil {
			return "credential_unavailable"
		}
		defer f.Close()
		cur, err := f.Stat()
		if err != nil || !os.SameFile(cur, st) {
			return "credential_unavailable"
		}
		token, err := io.ReadAll(io.LimitReader(f, 4097))
		if err != nil || len(token) > 4096 || len(strings.TrimSpace(string(token))) == 0 {
			return "credential_unavailable"
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	resp, err := client.Do(req)
	if err != nil {
		return "delivery_failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "response_rejected"
	}
	if n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 65537)); err != nil || n > 65536 {
		return "invalid_response"
	}
	return ""
}

func (c *Controller) deliver(ctx context.Context, event, destination string) error {
	var body string
	var tries, retries, interval int
	err := c.db.QueryRowContext(ctx, `SELECT n.body,n.tries,coalesce(json_extract(b.snapshot_json,'$.retry.max_retries'),0),coalesce(json_extract(b.snapshot_json,'$.retry.interval_sec'),60)
 FROM backup_notifications n JOIN backup_batches b ON b.id=json_extract(n.body,'$.batch_id') WHERE n.event_id=? AND n.destination_id=? AND n.status='pending'`, event, destination).Scan(&body, &tries, &retries, &interval)
	if err != nil {
		return planRead(err)
	}
	reason := "webhook_missing"
	for _, h := range c.cfg.BackupWebhooks {
		if h.ID == destination {
			reason = sendWebhook(ctx, h, body, nil)
			break
		}
	}
	status, next := "sent", ""
	if reason != "" {
		status = "failed"
		if tries < retries {
			status = "pending"
			next = at(c.now().Add(time.Second * time.Duration(interval)))
		}
	}
	_, err = c.db.ExecContext(ctx, "UPDATE backup_notifications SET status=?,tries=tries+1,next_at=?,reason=? WHERE event_id=? AND destination_id=?", status, next, reason, event, destination)
	if err == nil && reason != "" {
		return planConflict(reason)
	}
	return err
}

func (c *Controller) notify(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if c.lib.Ready() != nil {
			continue
		}
		var event, destination string
		err := c.db.QueryRowContext(ctx, "SELECT event_id,destination_id FROM backup_notifications WHERE status='pending' AND next_at<=? ORDER BY rowid LIMIT 1", at(c.now())).Scan(&event, &destination)
		if err != nil {
			continue
		}
		if c.EnterBackup != nil {
			leave, ok := c.EnterBackup()
			if !ok {
				continue
			}
			_ = c.deliver(ctx, event, destination)
			leave()
		} else {
			_ = c.deliver(ctx, event, destination)
		}
	}
}
