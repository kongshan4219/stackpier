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
