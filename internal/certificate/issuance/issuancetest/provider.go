// Package issuancetest supplies an in-memory ACME, Cloudflare and DNS peer.
// It never changes system trust or opens a network connection.
package issuancetest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

const Terms = "https://example.org/current-terms"

type obj = map[string]any

type Provider struct {
	mu                                                     sync.Mutex
	Roots                                                  *x509.CertPool
	ca                                                     *x509.Certificate
	key                                                    *ecdsa.PrivateKey
	TermsURL                                               string
	Contacts                                               []string
	Calls                                                  map[string]int
	Drop                                                   map[string]int
	Records                                                map[string]obj
	orders                                                 map[int]*testOrder
	Reuse                                                  map[string]bool
	Delegated                                              map[string]string
	Writes, Peak                                           int
	Hidden, WrongSAN, LoseCreation, LoseDelete, DenyDelete bool
	RenameOnDelete, DuplicateOnCreate                      bool
}

func New(t testing.TB) *Provider {
	t.Helper()
	issue := func(name string, parent *x509.Certificate, key *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(int64(len(name))), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		if parent == nil {
			parent, key = tmpl, k
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, k.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, k
	}
	root, rk := issue("Test Root", nil, nil)
	ca, k := issue("Test Intermediate", root, rk)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return &Provider{Roots: roots, key: k, ca: ca, TermsURL: Terms, Calls: map[string]int{}, Drop: map[string]int{}, Records: map[string]obj{}, orders: map[int]*testOrder{}, Reuse: map[string]bool{}, Delegated: map[string]string{}}
}
func (p *Provider) Options() issuance.Options {
	return issuance.Options{Transport: p, DNS: p, Wait: func(ctx context.Context, d time.Duration) error { return ctx.Err() }}
}

func (p *Provider) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	path := r.URL.Path
	p.Calls[path]++
	h := http.Header{"Content-Type": {"application/json"}, "Replay-Nonce": {fmt.Sprint(p.Calls[path])}}
	resp := func(status int, v any) (*http.Response, error) {
		if p.Drop[path] > 0 {
			p.Drop[path]--
			return nil, io.ErrUnexpectedEOF
		}
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	}
	if r.URL.Host == "api.cloudflare.com" {
		return p.cf(r, resp)
	}
	host := "https://" + r.URL.Host
	switch path {
	case "/directory":
		return resp(200, obj{"newAccount": host + "/new-account", "newNonce": host + "/nonce", "newOrder": host + "/new-order", "meta": obj{"termsOfService": p.TermsURL}})
	case "/nonce":
		return resp(200, nil)
	}
	var jws struct{ Payload string }
	if r.Body == nil || json.NewDecoder(r.Body).Decode(&jws) != nil {
		return nil, errors.New("invalid JWS envelope")
	}
	payload, err := base64.RawURLEncoding.DecodeString(jws.Payload)
	if err != nil {
		return nil, err
	}
	switch path {
	case "/new-account", "/account":
		var data struct {
			OnlyReturnExisting bool
			Contact            []string
		}
		if err := json.Unmarshal(payload, &data); err != nil {
			return nil, err
		}
		status := 200
		if data.OnlyReturnExisting {
			if p.Contacts == nil {
				return resp(400, obj{"type": "urn:ietf:params:acme:error:accountDoesNotExist"})
			}
		} else if path == "/account" || p.Contacts == nil {
			if path == "/new-account" {
				status = 201
			}
			p.Contacts = data.Contact
		}
		h.Set("Location", host+"/account")
		return resp(status, obj{"status": "valid", "contact": p.Contacts})
	}

	var id, index int
	_, _ = fmt.Sscanf(path, "/order/%d/", &id)
	code := 200
	if path == "/new-order" {
		var order struct{ Identifiers []struct{ Value string } }
		if err := json.Unmarshal(payload, &order); err != nil {
			return nil, err
		}
		id = len(p.orders) + 1
		o := &testOrder{}
		for _, identifier := range order.Identifiers {
			o.domains = append(o.domains, identifier.Value)
			o.valid = append(o.valid, p.Reuse[identifier.Value])
		}
		p.orders[id] = o
		code = 201
	}
	o := p.orders[id]
	if o == nil {
		return nil, fmt.Errorf("unknown path %s", path)
	}
	base := fmt.Sprintf("/order/%d", id)
	if strings.HasPrefix(path, base+"/auth/") || strings.HasPrefix(path, base+"/accept/") {
		_, _ = fmt.Sscanf(path[strings.LastIndexByte(path, '/')+1:], "%d", &index)
		name := o.domains[index]
		status := "pending"
		if strings.HasPrefix(path, base+"/accept/") {
			o.valid[index] = true
		}
		if o.valid[index] {
			status = "valid"
		}
		ch := obj{"type": "dns-01", "url": host + base + "/accept/" + fmt.Sprint(index), "token": fmt.Sprint("token", index), "status": status}
		if strings.HasPrefix(path, base+"/accept/") {
			return resp(200, ch)
		}
		return resp(200, obj{"identifier": obj{"type": "dns", "value": strings.TrimPrefix(name, "*.")}, "wildcard": strings.HasPrefix(name, "*."), "status": status, "challenges": []obj{ch}})
	}
	if path == base+"/cert" {
		if p.Drop[path] > 0 {
			p.Drop[path]--
			return nil, io.ErrUnexpectedEOF
		}
		h.Set("Content-Type", "application/pem-certificate-chain")
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(o.chain))}, nil
	}
	if path == base+"/finalize" {
		var data struct{ CSR string }
		if err := json.Unmarshal(payload, &data); err != nil {
			return nil, err
		}
		raw, err := base64.RawURLEncoding.DecodeString(data.CSR)
		if err != nil {
			return nil, err
		}
		csr, err := x509.ParseCertificateRequest(raw)
		if err != nil || csr.CheckSignature() != nil {
			return nil, errors.New("invalid CSR")
		}
		names := csr.DNSNames
		if p.WrongSAN {
			names = []string{"wrong.example.org"}
		}
		cert := &x509.Certificate{DNSNames: names, SerialNumber: big.NewInt(int64(id + 1000)), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, cert, p.ca, csr.PublicKey, p.key)
		if err != nil {
			return nil, err
		}
		for _, b := range [][]byte{der, p.ca.Raw} {
			o.chain += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b}))
		}
	}
	var identifiers []obj
	var auth []string
	state := "ready"
	for i, name := range o.domains {
		if !o.valid[i] {
			state = "pending"
		}
		auth = append(auth, host+base+"/auth/"+fmt.Sprint(i))
		identifiers = append(identifiers, obj{"type": "dns", "value": name})
	}
	if o.chain != "" {
		state = "valid"
	}
	h.Set("Location", host+base)
	return resp(code, obj{"status": state, "identifiers": identifiers, "authorizations": auth, "finalize": host + base + "/finalize", "certificate": host + base + "/cert", "expires": time.Now().Add(24 * time.Hour)})
}

type testOrder struct {
	domains []string
	valid   []bool
	chain   string
}

func (p *Provider) Check(_ context.Context, name string, z cloudflare.Zone) error {
	if zone := p.Delegated[name]; zone != "" && zone != z.ID {
		return errors.New("delegation mismatch")
	}
	return nil
}
func (p *Provider) TXT(_ context.Context, name string, z cloudflare.Zone) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Hidden {
		return nil, nil
	}
	var values []string
	for _, r := range p.Records {
		if r["name"] == name && r["type"] == "TXT" {
			values = append(values, strings.Trim(r["content"].(string), "\""))
		}
	}
	return values, nil
}

func (p *Provider) cf(r *http.Request, resp func(int, any) (*http.Response, error)) (*http.Response, error) {
	zone, name := "zone1", "example.org"
	switch r.Header.Get("Authorization") {
	case "Bearer first":
	case "Bearer second":
		zone, name = "zone2", "other.org"
	default:
		return resp(403, obj{})
	}
	path := strings.TrimPrefix(r.URL.Path, "/client/v4")
	if path == "/user/tokens/verify" {
		return resp(200, obj{"result": obj{"status": "active"}})
	}
	if path == "/zones" {
		return resp(200, obj{"result": []obj{{"id": zone, "name": name, "status": "active", "name_servers": []string{"ns.example.org"}}}})
	}
	prefix := "/zones/" + zone + "/dns_records"
	if !strings.HasPrefix(path, prefix) {
		return resp(403, obj{})
	}
	id := strings.TrimPrefix(path, prefix+"/")
	if path == prefix {
		if r.Method == "POST" {
			p.Writes++
			var record obj
			if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
				return nil, err
			}
			id = fmt.Sprint("r", p.Writes)
			record["id"] = id
			p.Records[id] = record
			if len(p.Records) > p.Peak {
				p.Peak = len(p.Records)
			}
			if p.DuplicateOnCreate {
				duplicate := maps.Clone(record)
				duplicate["id"] = id + "b"
				p.Records[id+"b"] = duplicate
				return nil, io.ErrUnexpectedEOF
			}
			if p.LoseCreation {
				return nil, io.ErrUnexpectedEOF
			}
			return resp(200, obj{"result": record})
		}
		records := []obj{}
		for _, record := range p.Records {
			if record["name"] == r.URL.Query().Get("name.exact") {
				records = append(records, record)
			}
		}
		return resp(200, obj{"result": records})
	}
	rec, ok := p.Records[id]
	if !ok {
		return resp(404, obj{})
	}
	if r.Method == "DELETE" {
		if p.RenameOnDelete {
			rec["name"] = "renamed.example.org"
			return nil, io.ErrUnexpectedEOF
		}
		if p.DenyDelete {
			return resp(403, obj{})
		}
		delete(p.Records, id)
		if p.LoseDelete {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return resp(200, obj{"result": rec})
}
