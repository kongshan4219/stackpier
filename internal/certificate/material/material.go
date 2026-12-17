// Package material owns the certificate vault, immutable versions and local publication.
package material

import (
	"crypto/x509"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
)

var (
	ErrInvalid     = errors.New("invalid certificate material")
	ErrUnsupported = errors.New("atomic directory exchange unavailable")
	ErrTrust       = errors.New("public certificate roots unavailable")
	ErrConflict    = errors.New("certificate path or revision conflict")
	ErrProtected   = errors.New("protected certificate material")
	ErrUnknown     = errors.New("certificate operation needs review")
	ErrKey         = errors.New("certificate key unavailable or invalid")
)

type Store struct {
	db           *sql.DB
	data         string
	snapshot     bool
	once         sync.Once
	keyMu        sync.Mutex
	publications sync.Map // certificate ID -> channel closed when final switch completes
	keyID        string
	initErr      error
	supportErr   error
	switchDir    func(*directory, string, *directory, string, bool) error
	checkpoint   func(string) error
	Now          func() time.Time
	// OnPublish is an optional non-blocking wake signal invoked after a local
	// publication commits to SQLite. Durability relies on certificate_sync_pending.
	OnPublish func()
	// Roots is reserved for an isolated test instance.
	Roots *x509.CertPool
}

func New(db *sql.DB, dataDir string) *Store {
	p, err := filepath.Abs(dataDir)
	if err != nil || dataDir == "" {
		p = ""
	}
	return &Store{db: db, data: p, Now: clock.Now, switchDir: switchDir}
}

type Paths struct {
	Directory  string `json:"directory"`
	Cert       string `json:"cert"`
	Chain      string `json:"chain"`
	Fullchain  string `json:"fullchain"`
	PrivateKey string `json:"private_key"`
}

func (s *Store) Paths(directory string) Paths {
	if name, err := Directory(directory, ""); err != nil || name != directory || s.data == "" {
		return Paths{}
	}
	d := filepath.Join(s.data, "cert", directory)
	return Paths{d, filepath.Join(d, "cert.pem"), filepath.Join(d, "chain.pem"), filepath.Join(d, "fullchain.pem"), filepath.Join(d, "privkey.pem")}
}

type Input struct {
	FullchainPEM  string `json:"fullchain_pem"`
	CertPEM       string `json:"cert_pem"`
	ChainPEM      string `json:"chain_pem"`
	PrivateKeyPEM string `json:"private_key_pem"`
}

type Version struct {
	ID                string    `json:"id"`
	Number            int       `json:"number"`
	Source            string    `json:"source"`
	Domains           []string  `json:"domains"`
	Serial            string    `json:"serial"`
	FingerprintSHA256 string    `json:"fingerprint_sha256"`
	Issuer            string    `json:"issuer"`
	KeyAlgorithm      string    `json:"key_algorithm"`
	NotBefore         time.Time `json:"not_before"`
	NotAfter          time.Time `json:"not_after"`
	CreatedAt         time.Time `json:"created_at,omitzero"`
	ProtectedReasons  []string  `json:"protected_reasons"`
	CanRestore        bool      `json:"can_restore"`
	Digest            string    `json:"-"`
}

type Operation struct {
	RunID, CertificateID, Directory, Identity string
	Revision                                  int
	Domains                                   []string
}
