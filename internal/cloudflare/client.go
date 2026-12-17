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
	NameServers []string `json:"name_servers,omitempty"`
}

type Record struct{ ID, Type, Name, Content, Comment string }

type CAAData struct {
	Flags int    `json:"flags"`
	Tag   string `json:"tag"`
	Value string `json:"value"`
}

type SRVData struct {
	Priority int    `json:"priority"`
	Weight   int    `json:"weight"`
	Port     int    `json:"port"`
	Target   string `json:"target"`
}

type DNSRecord struct {
	ID         string     `json:"id"`
	Type       string     `json:"type"`
	Name       string     `json:"name"`
	Content    string     `json:"content"`
	TTL        int        `json:"ttl"`
	Proxied    bool       `json:"proxied"`
	Proxiable  bool       `json:"proxiable"`
	Priority   *int       `json:"priority,omitempty"`
	CAAData    *CAAData   `json:"-"`
	SRVData    *SRVData   `json:"-"`
	Comment    string     `json:"comment"`
	CreatedOn  *time.Time `json:"created_on"`
	ModifiedOn *time.Time `json:"modified_on"`
}

type DNSRecordWrite struct {
	Type     string
	Name     string
	Content  string
	TTL      int
	Proxied  bool
	Priority *int
	CAAData  *CAAData
	SRVData  *SRVData
	Comment  string
}

type Client struct {
	tokens  *user.TokenService
	zones   *zones.ZoneService
	records *dns.RecordService
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type Error struct {
	Status     int
	Codes      []int64
	RetryAfter time.Time
}

func (e *Error) Error() string      { return "Cloudflare API request failed" }
func (e *Error) Denied() bool       { return e.Status == 401 || e.Status == 403 }
func (e *Error) NotFound() bool     { return e.Status == 404 }
func (e *Error) RateLimited() bool  { return e.Status == 429 }
func (e *Error) Rejected() bool     { return (e.Status == 400 || e.Status == 422) && !e.Conflict() }
func (e *Error) Conflict() bool {
	if e.Status == 409 {
		return true
	}
	for _, code := range e.Codes {
		switch code {
		case 81053, 81054, 81057, 81058:
			return true
		}
	}
	return false
}

func providerError(err error) error {
	var e *sdk.Error
	if errors.As(err, &e) {
		problem := &Error{Status: e.StatusCode}
		for _, item := range e.Errors {
			if item.Code != 0 {
				problem.Codes = append(problem.Codes, item.Code)
			}
		}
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

func parseDNSRecord(r *dns.RecordResponse, err error) (DNSRecord, error) {
	if err != nil || r == nil || !identifier.MatchString(r.ID) {
		return DNSRecord{}, providerError(err)
	}
	rec := DNSRecord{
		ID:        r.ID,
		Type:      strings.ToUpper(string(r.Type)),
		Name:      strings.ToLower(strings.TrimSuffix(r.Name, ".")),
		Content:   r.Content,
		TTL:       int(r.TTL),
		Proxied:   r.Proxied,
		Proxiable: r.Proxiable,
		Comment:   r.Comment,
	}
	if !r.CreatedOn.IsZero() {
		t := r.CreatedOn
		rec.CreatedOn = &t
	}
	if !r.ModifiedOn.IsZero() {
		t := r.ModifiedOn
		rec.ModifiedOn = &t
	}
	var rawPayload struct {
		Priority *float64        `json:"priority"`
		Data     json.RawMessage `json:"data"`
	}
	if raw := r.JSON.RawJSON(); raw != "" {
		_ = json.Unmarshal([]byte(raw), &rawPayload)
	}
	if rec.Type == "MX" {
		p := int(r.Priority)
		if rawPayload.Priority != nil {
			p = int(*rawPayload.Priority)
		}
		rec.Priority = &p
	}
	dataRaw := rawPayload.Data
	if len(dataRaw) == 0 && r.Data != nil {
		dataRaw, _ = json.Marshal(r.Data)
	}
	if len(dataRaw) > 0 && string(dataRaw) != "null" {
		switch rec.Type {
		case "CAA":
			var d struct {
				Flags float64 `json:"flags"`
				Tag   string  `json:"tag"`
				Value string  `json:"value"`
			}
			if json.Unmarshal(dataRaw, &d) == nil {
				rec.CAAData = &CAAData{Flags: int(d.Flags), Tag: d.Tag, Value: d.Value}
			}
		case "SRV":
			var d struct {
				Priority float64 `json:"priority"`
				Weight   float64 `json:"weight"`
				Port     float64 `json:"port"`
				Target   string  `json:"target"`
			}
			if json.Unmarshal(dataRaw, &d) == nil {
				rec.SRVData = &SRVData{
					Priority: int(d.Priority),
					Weight:   int(d.Weight),
					Port:     int(d.Port),
					Target:   strings.TrimSuffix(d.Target, "."),
				}
			}
		}
	}
	return rec, nil
}

func (c *Client) ListDNSRecords(ctx context.Context, zone string) ([]DNSRecord, error) {
	if !identifier.MatchString(zone) {
		return nil, &Error{Status: 400}
	}
	all, err := pages(ctx, func(ctx context.Context, n float64) (*pagination.V4PagePaginationArray[dns.RecordResponse], error) {
		return c.records.List(ctx, dns.RecordListParams{ZoneID: sdk.F(zone), Page: sdk.F(n), PerPage: sdk.F(100.0)})
	})
	if err != nil {
		return nil, err
	}
	result := make([]DNSRecord, 0, len(all))
	for i := range all {
		rec, err := parseDNSRecord(&all[i], nil)
		if err != nil {
			return nil, err
		}
		result = append(result, rec)
	}
	return result, nil
}

func (c *Client) GetDNSRecord(ctx context.Context, zone, id string) (DNSRecord, error) {
	if !identifier.MatchString(zone) || !identifier.MatchString(id) {
		return DNSRecord{}, &Error{Status: 400}
	}
	return parseDNSRecord(c.records.Get(ctx, id, dns.RecordGetParams{ZoneID: sdk.F(zone)}))
}

func buildRecordBody(in DNSRecordWrite) (dns.RecordNewParamsBodyUnion, error) {
	ttl := dns.TTL(in.TTL)
	switch strings.ToUpper(in.Type) {
	case "A":
		return dns.ARecordParam{
			Type:    sdk.F(dns.ARecordTypeA),
			Name:    sdk.F(in.Name),
			Content: sdk.F(in.Content),
			TTL:     sdk.F(ttl),
			Proxied: sdk.F(in.Proxied),
			Comment: sdk.F(in.Comment),
		}, nil
	case "AAAA":
		return dns.AAAARecordParam{
			Type:    sdk.F(dns.AAAARecordTypeAAAA),
			Name:    sdk.F(in.Name),
			Content: sdk.F(in.Content),
			TTL:     sdk.F(ttl),
			Proxied: sdk.F(in.Proxied),
			Comment: sdk.F(in.Comment),
		}, nil
	case "CNAME":
		return dns.CNAMERecordParam{
			Type:    sdk.F(dns.CNAMERecordTypeCNAME),
			Name:    sdk.F(in.Name),
			Content: sdk.F(in.Content),
			TTL:     sdk.F(ttl),
			Proxied: sdk.F(in.Proxied),
			Comment: sdk.F(in.Comment),
		}, nil
	case "TXT":
		return dns.TXTRecordParam{
			Type:    sdk.F(dns.TXTRecordTypeTXT),
			Name:    sdk.F(in.Name),
			Content: sdk.F(in.Content),
			TTL:     sdk.F(ttl),
			Comment: sdk.F(in.Comment),
		}, nil
	case "MX":
		priority := 0.0
		if in.Priority != nil {
			priority = float64(*in.Priority)
		}
		return dns.MXRecordParam{
			Type:     sdk.F(dns.MXRecordTypeMX),
			Name:     sdk.F(in.Name),
			Content:  sdk.F(in.Content),
			Priority: sdk.F(priority),
			TTL:      sdk.F(ttl),
			Comment:  sdk.F(in.Comment),
		}, nil
	case "NS":
		return dns.NSRecordParam{
			Type:    sdk.F(dns.NSRecordTypeNS),
			Name:    sdk.F(in.Name),
			Content: sdk.F(in.Content),
			TTL:     sdk.F(ttl),
			Comment: sdk.F(in.Comment),
		}, nil
	case "CAA":
		if in.CAAData == nil {
			return nil, &Error{Status: 400}
		}
		return dns.CAARecordParam{
			Type: sdk.F(dns.CAARecordTypeCAA),
			Name: sdk.F(in.Name),
			TTL:  sdk.F(ttl),
			Data: sdk.F(dns.CAARecordDataParam{
				Flags: sdk.F(float64(in.CAAData.Flags)),
				Tag:   sdk.F(in.CAAData.Tag),
				Value: sdk.F(in.CAAData.Value),
			}),
			Comment: sdk.F(in.Comment),
		}, nil
	case "SRV":
		if in.SRVData == nil {
			return nil, &Error{Status: 400}
		}
		return dns.SRVRecordParam{
			Type: sdk.F(dns.SRVRecordTypeSRV),
			Name: sdk.F(in.Name),
			TTL:  sdk.F(ttl),
			Data: sdk.F(dns.SRVRecordDataParam{
				Priority: sdk.F(float64(in.SRVData.Priority)),
				Weight:   sdk.F(float64(in.SRVData.Weight)),
				Port:     sdk.F(float64(in.SRVData.Port)),
				Target:   sdk.F(in.SRVData.Target),
			}),
			Comment: sdk.F(in.Comment),
		}, nil
	default:
		return nil, &Error{Status: 400}
	}
}

func (c *Client) CreateDNSRecord(ctx context.Context, zone string, in DNSRecordWrite) (DNSRecord, error) {
	if !identifier.MatchString(zone) {
		return DNSRecord{}, &Error{Status: 400}
	}
	body, err := buildRecordBody(in)
	if err != nil {
		return DNSRecord{}, err
	}
	return parseDNSRecord(c.records.New(ctx, dns.RecordNewParams{ZoneID: sdk.F(zone), Body: body}))
}

func (c *Client) UpdateDNSRecord(ctx context.Context, zone, id string, in DNSRecordWrite) (DNSRecord, error) {
	if !identifier.MatchString(zone) || !identifier.MatchString(id) {
		return DNSRecord{}, &Error{Status: 400}
	}
	body, err := buildRecordBody(in)
	if err != nil {
		return DNSRecord{}, err
	}
	updateBody, ok := body.(dns.RecordUpdateParamsBodyUnion)
	if !ok {
		return DNSRecord{}, &Error{Status: 400}
	}
	return parseDNSRecord(c.records.Update(ctx, id, dns.RecordUpdateParams{ZoneID: sdk.F(zone), Body: updateBody}))
}

func (c *Client) DeleteDNSRecord(ctx context.Context, zone, id string) error {
	if !identifier.MatchString(zone) || !identifier.MatchString(id) {
		return &Error{Status: 400}
	}
	res, err := c.records.Delete(ctx, id, dns.RecordDeleteParams{ZoneID: sdk.F(zone)})
	if err != nil || res == nil || res.ID != id {
		return providerError(err)
	}
	return nil
}

func ValidIdentifier(id string) bool {
	return identifier.MatchString(id)
}
