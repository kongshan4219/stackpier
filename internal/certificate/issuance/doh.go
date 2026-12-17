package issuance

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

func containsGroup(values []string, group []*pending) bool {
	for _, p := range group {
		if !slices.Contains(values, p.value) {
			return false
		}
	}
	return true
}

// Never combine partial answers from different caches. The authoritative
// lookup remains the final check and supplies the existing error diagnostics.
func (e *Engine) visibleOverHTTPS(ctx context.Context, group []*pending) bool {
	for _, endpoint := range []string{"https://cloudflare-dns.com/dns-query", "https://dns.google/resolve"} {
		if ctx.Err() != nil {
			return false
		}
		values := e.lookupDoH(ctx, endpoint, group[0].name)
		if containsGroup(values, group) {
			return true
		}
	}
	return false
}

func (e *Engine) lookupDoH(ctx context.Context, endpoint, name string) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?name="+url.QueryEscape(name)+"&type=TXT", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := e.doh.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return nil
	}
	var reply struct {
		Status *int
		TC     bool
		Answer []struct {
			Name string
			Type int
			Data string
		}
	}
	if json.Unmarshal(data, &reply) != nil || reply.Status == nil || *reply.Status != 0 || reply.TC {
		return nil
	}
	var values []string
	for _, rr := range reply.Answer {
		if rr.Type != 16 || host(rr.Name) != name {
			continue
		}
		// ACME DNS-01 digests fit in one TXT string. Providers may quote it.
		value := rr.Data
		if len(value) >= 2 && strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") {
			value = value[1 : len(value)-1]
		}
		values = append(values, value)
	}
	return values
}
