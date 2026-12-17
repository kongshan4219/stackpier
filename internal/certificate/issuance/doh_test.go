package issuance

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

type dnsTransport func(*http.Request) (*http.Response, error)

func (f dnsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type directDNS struct {
	DNS
	calls  *[]string
	values []string
}

func (d directDNS) TXT(context.Context, string, cloudflare.Zone) ([]string, error) {
	*d.calls = append(*d.calls, "direct")
	return d.values, nil
}

func TestPropagationSources(t *testing.T) {
	const name = "_acme-challenge.example.org"
	const cf = "cloudflare-dns.com/dns-query"
	const google = "dns.google/resolve"
	const first = `{"name":"_acme-challenge.example.org.","type":16,"data":"\"one\""}`
	const second = `{"name":"_acme-challenge.example.org","type":16,"data":"two"}`
	answer := func(entries string) string { return `{"Status":0,"Answer":[` + entries + `]}` }
	both := answer(first + "," + second)
	for _, tc := range []struct{ label, primary, backup, want string }{
		{"primary", both, "", cf},
		{"transport timeout", "timeout", both, cf + "," + google},
		{"HTTP error", "unavailable", both, cf + "," + google},
		{"partial", answer(first), both, cf + "," + google},
		{"negative", `{"Status":3}`, both, cf + "," + google},
		{"no mixing", answer(first), answer(second), cf + "," + google + ",direct"},
		{"redirect", "redirect", both, cf + "," + google},
		{"malformed", "{", `{"Status":2}`, cf + "," + google + ",direct"},
		{"wrong owner", strings.ReplaceAll(both, "example.org", "other.org"), both, cf + "," + google},
		{"truncated", strings.Replace(both, "{", `{"TC":true,`, 1), both, cf + "," + google},
		{"wrong type", strings.ReplaceAll(both, ":16", ":1"), both, cf + "," + google},
		{"oversize", both + strings.Repeat(" ", 1<<20), both, cf + "," + google},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var calls []string
			transport := dnsTransport(func(r *http.Request) (*http.Response, error) {
				endpoint := r.URL.Host + r.URL.Path
				calls = append(calls, endpoint)
				if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.RawQuery != "name="+name+"&type=TXT" || r.Header.Get("Accept") != "application/dns-json" || r.Header.Get("Authorization") != "" || r.Body != nil {
					t.Fatalf("unexpected request %v", r)
				}
				body := tc.primary
				if endpoint == google {
					body = tc.backup
				}
				if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 5*time.Second {
					t.Fatal("missing DoH deadline")
				}
				if body == "timeout" {
					return nil, context.DeadlineExceeded
				}
				status := 200
				if body == "unavailable" {
					status, body = http.StatusServiceUnavailable, both
				}
				headers := http.Header{}
				if body == "redirect" {
					status = 302
					headers.Set("Location", "https://other.example/")
				}
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			e := New(nil, nil, Options{Transport: transport, Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }})
			e.opts.DNS = directDNS{calls: &calls, values: []string{"one", "two"}}
			group := []*pending{{challenge: challenge{name: name}, value: "one"}, {challenge: challenge{name: name}, value: "two"}}
			if err := e.propagate(t.Context(), group, route{}); err != nil || strings.Join(calls, ",") != tc.want {
				t.Fatalf("got %v %v, want %s", calls, err, tc.want)
			}
		})
	}
}

func TestCancelDuringDoHStopsFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls []string
	transport := dnsTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Host)
		cancel()
		return nil, r.Context().Err()
	})
	e := New(nil, nil, Options{Transport: transport, Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }})
	e.opts.DNS = directDNS{calls: &calls}
	group := []*pending{{challenge: challenge{name: "_acme-challenge.example.org"}, value: "one"}}
	if err := e.propagate(ctx, group, route{}); err == nil || strings.Join(calls, ",") != "cloudflare-dns.com" {
		t.Fatalf("calls after cancellation: %v, err=%v", calls, err)
	}
}
