package cloudflare

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}
func TestExplicitCredentialsAndPagination(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "ambient")
	t.Setenv("CLOUDFLARE_API_KEY", "ambient")
	t.Setenv("CLOUDFLARE_EMAIL", "ambient")
	t.Setenv("CLOUDFLARE_BASE_URL", "https://example.invalid")
	if _, err := NewClient("", nil); err == nil {
		t.Fatal("accepted empty token")
	}
	for _, token := range []string{"first", "second"} {
		pages := 0
		client, err := NewClient(token, roundTrip(func(r *http.Request) (*http.Response, error) {
			pages++
			if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Auth-Key") != "" || r.Header.Get("X-Auth-Email") != "" || r.URL.Host != "api.cloudflare.com" || r.URL.Path != "/client/v4/zones" || r.URL.Query().Get("page") != fmt.Sprint(pages) || pages > 2 {
				t.Errorf("wrong request %v %v", r.Header, r.URL)
				return response(403, "{}"), nil
			}
			return response(200, fmt.Sprintf(`{"result":[{"id":"z%d","name":"example%d.org","status":"active","name_servers":["example.ns"]}],"result_info":{"page":%d,"total_pages":2,"per_page":1}}`, pages, pages, pages)), nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		zones, err := client.Zones(t.Context())
		if err != nil || len(zones) != 2 || zones[1].ID != "z2" || len(zones[1].NameServers) != 1 {
			t.Fatalf("zones %v %v", zones, err)
		}
	}
}
func TestCreateDoesNotBlindlyRetryOrLeak(t *testing.T) {
	n := 0
	c, err := NewClient("my-token", roundTrip(func(r *http.Request) (*http.Response, error) {
		n++
		return response(503, `{"errors":[{"message":"my-token private-value"}]}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CreateTXT(context.Background(), "zone", "_acme-challenge.example.org", "private-value", "test")
	if n != 1 || err == nil || strings.Contains(err.Error(), "my-token") || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("%d calls: %v", n, err)
	}
}

func TestDNSRecordCRUDAndErrorClassification(t *testing.T) {
	var methods []string
	client, err := NewClient("secret-token-xyz", roundTrip(func(r *http.Request) (*http.Response, error) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/client/v4/zones/z1/dns_records":
			return response(200, `{"result":[
				{"id":"r1","type":"A","name":"example.com","content":"1.2.3.4","ttl":1,"proxied":true,"proxiable":true,"comment":"web","created_on":"2026-12-01T00:00:00Z","modified_on":"2026-12-02T00:00:00Z"},
				{"id":"r2","type":"CAA","name":"example.com","content":"0 issue \"letsencrypt.org\"","ttl":300,"proxied":false,"proxiable":false,"data":{"flags":0,"tag":"issue","value":"letsencrypt.org"}},
				{"id":"r3","type":"SRV","name":"_sip._tcp.example.com","content":"10 5060 sip.example.com","ttl":300,"proxied":false,"proxiable":false,"data":{"priority":10,"weight":5,"port":5060,"target":"sip.example.com."}}
			],"result_info":{"page":1,"total_pages":1,"per_page":100}}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/client/v4/zones/z1/dns_records":
			return response(400, `{"success":false,"errors":[{"code":81057,"message":"Record already exists secret-token-xyz"}]}`), nil
		case r.Method == http.MethodPut && r.URL.Path == "/client/v4/zones/z1/dns_records/r1":
			return response(200, `{"result":{"id":"r1","type":"A","name":"example.com","content":"5.6.7.8","ttl":120,"proxied":false,"proxiable":true,"comment":"updated"}}`), nil
		case r.Method == http.MethodDelete && r.URL.Path == "/client/v4/zones/z1/dns_records/r1":
			res := response(429, `{"success":false,"errors":[{"code":10000,"message":"rate limited secret-token-xyz"}]}`)
			res.Header.Set("Retry-After", "30")
			return res, nil
		default:
			return response(404, `{"success":false,"errors":[{"code":81044,"message":"not found"}]}`), nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}

	records, err := client.ListDNSRecords(t.Context(), "z1")
	if err != nil || len(records) != 3 {
		t.Fatalf("list records: %v %v", records, err)
	}
	if records[1].CAAData == nil || records[1].CAAData.Tag != "issue" || records[1].CAAData.Value != "letsencrypt.org" {
		t.Fatalf("unexpected CAA data: %+v", records[1].CAAData)
	}
	if records[2].SRVData == nil || records[2].SRVData.Port != 5060 || records[2].SRVData.Target != "sip.example.com" {
		t.Fatalf("unexpected SRV data: %+v", records[2].SRVData)
	}

	_, err = client.CreateDNSRecord(t.Context(), "z1", DNSRecordWrite{Type: "A", Name: "example.com", Content: "1.2.3.4", TTL: 1})
	var cfErr *Error
	if err == nil || !cfErrAs(err, &cfErr) || !cfErr.Conflict() || strings.Contains(err.Error(), "secret-token-xyz") {
		t.Fatalf("expected conflict error without leak, got %v", err)
	}

	updated, err := client.UpdateDNSRecord(t.Context(), "z1", "r1", DNSRecordWrite{Type: "A", Name: "example.com", Content: "5.6.7.8", TTL: 120})
	if err != nil || updated.Content != "5.6.7.8" || updated.TTL != 120 {
		t.Fatalf("unexpected update result: %+v %v", updated, err)
	}

	err = client.DeleteDNSRecord(t.Context(), "z1", "r1")
	if err == nil || !cfErrAs(err, &cfErr) || !cfErr.RateLimited() || cfErr.RetryAfter.IsZero() || strings.Contains(err.Error(), "secret-token-xyz") {
		t.Fatalf("expected rate limit error without leak, got %v", err)
	}
}

func cfErrAs(err error, target **Error) bool {
	if e, ok := err.(*Error); ok {
		*target = e
		return true
	}
	return false
}
