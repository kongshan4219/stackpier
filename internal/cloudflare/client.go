// Package cloudflare binds each Cloudflare client to one explicit API token.
package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	sdk "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/user"
	"github.com/cloudflare/cloudflare-go/v7/zones"
)

type Zone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	NameServers []string `json:"-"`
}

type Record struct{ ID, Type, Name, Content, Comment string }
type Client struct {
	tokens  *user.TokenService
	zones   *zones.ZoneService
	records *dns.RecordService
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type Error struct {
	Status     int
	RetryAfter time.Time
}

func (e *Error) Error() string { return "Cloudflare API request failed" }
func (e *Error) Denied() bool  { return e.Status == 401 || e.Status == 403 }

func providerError(err error) error {
	var e *sdk.Error
	if errors.As(err, &e) {
		problem := &Error{Status: e.StatusCode}
		if e.Response != nil {
			problem.RetryAfter = RetryTime(e.Response.Header.Get("Retry-After"), time.Now())
		}
		return problem
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return &Error{}
}

func RetryTime(s string, now time.Time) time.Time {
	if d, err := strconv.ParseUint(s, 10, 32); err == nil {
		return now.Add(time.Second * time.Duration(d))
	}
	at, _ := http.ParseTime(s)
	return at
}

func NewClient(token string, t http.RoundTripper) (*Client, error) {
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, &Error{Status: 401}
	}
	h := &http.Client{Timeout: 20 * time.Second, Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// Construct only the SDK services we use. NewClient would merge environment
	// credentials, headers and endpoints, defeating per-credential isolation.
	opts := []option.RequestOption{option.WithEnvironmentProduction(), option.WithHTTPClient(h), option.WithAPIToken(token), option.WithMaxRetries(0)}
	return &Client{user.NewTokenService(opts...), zones.NewZoneService(opts...), dns.NewRecordService(opts...)}, nil
}

func (c *Client) Verify(ctx context.Context) (bool, error) {
	result, err := c.tokens.Verify(ctx)
	if err != nil || result == nil {
		return false, providerError(err)
	}
	return result.Status == user.TokenVerifyResponseStatusActive, nil
}

// The SDK's GetNextPage clones with context.Background and requests an extra
// page after the last non-empty page. Preserve cancellation on every call.
func pages[T any](ctx context.Context, fetch func(context.Context, float64) (*pagination.V4PagePaginationArray[T], error)) ([]T, error) {
	var result []T
	for n := int64(1); ; n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p, err := fetch(ctx, float64(n))
		if err != nil || p == nil || p.Result == nil {
			return nil, providerError(err)
		}
		if p.ResultInfo.Page != 0 && p.ResultInfo.Page != n {
			return nil, &Error{}
		}
		result = append(result, p.Result...)
		var meta struct {
			TotalPages int64 `json:"total_pages"`
		}
		_ = json.Unmarshal([]byte(p.ResultInfo.JSON.RawJSON()), &meta)
		if meta.TotalPages > 0 && n >= meta.TotalPages || meta.TotalPages == 0 && (p.ResultInfo.PerPage == 0 || int64(len(p.Result)) < p.ResultInfo.PerPage) {
			return result, nil
		}
		if len(p.Result) == 0 {
			return nil, &Error{}
		}
	}
}

func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	all, err := pages(ctx, func(ctx context.Context, n float64) (*pagination.V4PagePaginationArray[zones.Zone], error) {
		return c.zones.List(ctx, zones.ZoneListParams{Page: sdk.F(n), PerPage: sdk.F(50.0)})
	})
	if err != nil {
		return nil, err
	}
	result := make([]Zone, 0, len(all))
	for _, z := range all {
		if !identifier.MatchString(z.ID) || z.Name == "" {
			return nil, &Error{}
		}
		result = append(result, Zone{z.ID, strings.ToLower(strings.TrimSuffix(z.Name, ".")), string(z.Status), z.NameServers})
	}
	return result, nil
}

func record(r *dns.RecordResponse, err error) (Record, error) {
	if err != nil || r == nil || !identifier.MatchString(r.ID) {
		return Record{}, providerError(err)
	}
	value := r.Content
	if r.Type == "TXT" && len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	return Record{r.ID, string(r.Type), strings.ToLower(strings.TrimSuffix(r.Name, ".")), value, r.Comment}, nil
}

func (c *Client) Records(ctx context.Context, zone, name string) ([]Record, error) {
	if !identifier.MatchString(zone) {
		return nil, &Error{}
	}
	all, err := pages(ctx, func(ctx context.Context, n float64) (*pagination.V4PagePaginationArray[dns.RecordResponse], error) {
		return c.records.List(ctx, dns.RecordListParams{ZoneID: sdk.F(zone), Name: sdk.F(dns.RecordListParamsName{Exact: sdk.F(name)}), Page: sdk.F(n), PerPage: sdk.F(100.0)})
	})
	if err != nil {
		return nil, err
	}
	records := make([]Record, 0, len(all))
	for i := range all {
		r, err := record(&all[i], nil)
		if err != nil {
			return nil, err
		}
		if r.Name == name {
			records = append(records, r)
		}
	}
	return records, nil
}

func (c *Client) CreateTXT(ctx context.Context, zone, name, value, comment string) (Record, error) {
	if !identifier.MatchString(zone) {
		return Record{}, &Error{}
	}
	return record(c.records.New(ctx, dns.RecordNewParams{ZoneID: sdk.F(zone), Body: dns.TXTRecordParam{
		Type: sdk.F(dns.TXTRecordTypeTXT), Name: sdk.F(name), Content: sdk.F(strconv.Quote(value)), Comment: sdk.F(comment), TTL: sdk.F(dns.TTL(60)),
	}}))
}

func (c *Client) Get(ctx context.Context, zone, id string) (Record, error) {
	if !identifier.MatchString(zone) || !identifier.MatchString(id) {
		return Record{}, &Error{}
	}
	return record(c.records.Get(ctx, id, dns.RecordGetParams{ZoneID: sdk.F(zone)}))
}

func (c *Client) Delete(ctx context.Context, zone, id string) error {
	if !identifier.MatchString(zone) || !identifier.MatchString(id) {
		return &Error{}
	}
	res, err := c.records.Delete(ctx, id, dns.RecordDeleteParams{ZoneID: sdk.F(zone)})
	if err != nil || res == nil || res.ID != id {
		return providerError(err)
	}
	return nil
}
