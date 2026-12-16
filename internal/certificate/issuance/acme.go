package issuance

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/crypto/acme"
)

func (e *Engine) generateKey(kind, id, algorithm string) (crypto.Signer, error) {
	var key crypto.Signer
	var err error
	switch algorithm {
	case "ec_p256":
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "rsa_2048":
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	default:
		return nil, invalid()
	}
	if err != nil {
		return nil, keyError()
	}
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil || e.vault.SaveKey(kind, id, raw) != nil {
		return nil, keyError()
	}
	return key, nil
}
func (e *Engine) signer(kind, id string) (crypto.Signer, error) {
	raw, err := e.vault.LoadKey(kind, id)
	if err != nil {
		return nil, keyError()
	}
	key, err := x509.ParsePKCS8PrivateKey(raw)
	signer, ok := key.(crypto.Signer)
	if err != nil || !ok {
		return nil, keyError()
	}
	return signer, nil
}

// Enforce the same authority even on URLs followed internally by x/crypto/acme.
type pinned struct {
	host string
	t    http.RoundTripper
}

func (p pinned) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != p.host || req.URL.User != nil {
		return nil, caError()
	}
	if p.t == nil {
		p.t = http.DefaultTransport
	}
	return p.t.RoundTrip(req)
}
func trusted(c *acme.Client, s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	dir, _ := url.Parse(c.DirectoryURL)
	return u.Scheme == "https" && u.Host == dir.Host && u.User == nil && u.Fragment == ""
}
func (e *Engine) acmeClient(a identity) (*acme.Client, error) {
	dir := acme.LetsEncryptURL
	if a.Environment == "staging" && e.opts.AllowStaging {
		dir = "https://acme-staging-v02.api.letsencrypt.org/directory"
	} else if a.Environment != "production" {
		return nil, invalid()
	}
	u, _ := url.Parse(dir)
	c := &acme.Client{DirectoryURL: dir, HTTPClient: &http.Client{
		Timeout: 30 * time.Second, Transport: pinned{u.Host, e.opts.Transport}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, RetryBackoff: func(int, *http.Request, *http.Response) time.Duration { return 0 }}
	if a.ID != "" {
		key, err := e.signer("account", a.ID)
		if err != nil {
			return nil, err
		}
		c.Key = key
		if a.url != "" {
			if !trusted(c, a.url) {
				return nil, caError()
			}
			c.KID = acme.KeyID(a.url)
		}
	}
	return c, nil
}
