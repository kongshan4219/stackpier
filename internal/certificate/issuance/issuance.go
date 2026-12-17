// Package issuance coordinates ACME and DNS-01, keeping durable intent before
// each provider write. The caller owns run scheduling and local publication.
package issuance

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

type Vault interface {
	cloudflare.Secrets
	SaveKey(kind, id string, key []byte) error
	LoadKey(kind, id string) ([]byte, error)
	DeleteKey(kind, id string) error
}

type DNS interface {
	Check(context.Context, string, cloudflare.Zone) error
	TXT(context.Context, string, cloudflare.Zone) ([]string, error)
}
type Options struct {
	Transport    http.RoundTripper
	DNS          DNS
	Now          func() time.Time
	Wait         func(context.Context, time.Duration) error
	AllowStaging bool
	Credentials  *cloudflare.Credentials
}
type Engine struct {
	Credentials *cloudflare.Credentials
	groups      sync.Map
	db          *sql.DB
	vault       Vault
	opts        Options
	doh         *http.Client
}

func New(db *sql.DB, vault Vault, opts Options) *Engine {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	var doh *http.Client
	if opts.DNS == nil {
		opts.DNS = authority{net.DefaultResolver}
		doh = &http.Client{
			Transport:     opts.Transport,
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if opts.Wait == nil {
		opts.Wait = wait
	}
	creds := opts.Credentials
	if creds == nil {
		creds = cloudflare.NewCredentials(db, vault, opts.Transport, opts.Now)
	}
	return &Engine{db: db, vault: vault, opts: opts, doh: doh, Credentials: creds}
}

type Binding struct {
	ZoneID             string   `json:"zone_id"`
	ZoneName           string   `json:"zone_name"`
	CredentialID       string   `json:"credential_id"`
	CredentialRevision int64    `json:"credential_revision"`
	Domains            []string `json:"domains"`
}
type Plan struct {
	AccountID       string    `json:"account_id"`
	AccountRevision int64     `json:"account_revision"`
	Environment     string    `json:"environment"`
	Domains         []string  `json:"domains"`
	KeyAlgorithm    string    `json:"key_algorithm"`
	Bindings        []Binding `json:"bindings"`
}
type Result struct {
	FullchainPEM  string `json:"-"`
	PrivateKeyPEM string `json:"-"`
	CleanupState  string
	RetryAfter    time.Time
	Reason        string
}
