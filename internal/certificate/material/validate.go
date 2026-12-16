package material

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
)

const maxInput = 1 << 20

var (
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	dirLabel = regexp.MustCompile(`^[a-z0-9_][a-z0-9._-]{0,254}$`)
	reserved = regexp.MustCompile(`^(con|aux|prn|nul|com[1-9]|lpt[1-9])($|\.)`)
)

func Domains(input []string) ([]string, error) {
	if len(input) == 0 {
		return nil, ErrInvalid
	}
	seen := make(map[string]bool)
	var out []string
	for _, raw := range input {
		if strings.IndexFunc(raw, func(r rune) bool { return r > 127 }) >= 0 {
			return nil, ErrInvalid
		}
		name := strings.TrimSuffix(strings.ToLower(raw), ".")
		host := strings.TrimPrefix(name, "*.")
		if _, err := netip.ParseAddr(host); err == nil || len(name) > 253 || !strings.Contains(host, ".") {
			return nil, ErrInvalid
		}
		for label := range strings.SplitSeq(host, ".") {
			if !dnsLabel.MatchString(label) {
				return nil, ErrInvalid
			}
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func Directory(name, primary string) (string, error) {
	if name == "" {
		names, err := Domains([]string{primary})
		if err != nil {
			return "", err
		}
		name = strings.TrimPrefix(names[0], "*.")
	}
	name = strings.ToLower(name)
	if !dirLabel.MatchString(name) || strings.HasSuffix(name, ".") || reserved.MatchString(name) {
		return "", ErrInvalid
	}
	return name, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func block(data []byte) (*pem.Block, []byte, error) {
	data = bytes.TrimSpace(data)
	b, rest := pem.Decode(data)
	// pem.Decode tolerates unrecognized text and skips malformed blocks.
	if b == nil || len(b.Headers) != 0 || !bytes.HasPrefix(data, []byte("-----BEGIN ")) || bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
		return nil, nil, ErrInvalid
	}
	return b, bytes.TrimSpace(rest), nil
}

func parseKey(data []byte) (crypto.Signer, string, error) {
	b, rest, err := block(data)
	if err != nil || len(rest) != 0 {
		return nil, "", ErrInvalid
	}
	var k any
	switch b.Type {
	case "EC PRIVATE KEY":
		k, err = x509.ParseECPrivateKey(b.Bytes)
	case "RSA PRIVATE KEY":
		k, err = x509.ParsePKCS1PrivateKey(b.Bytes)
	case "PRIVATE KEY":
		k, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	default:
		return nil, "", ErrInvalid
	}
	if err != nil {
		return nil, "", ErrInvalid
	}
	switch key := k.(type) {
	case *ecdsa.PrivateKey:
		if key.Curve == elliptic.P256() {
			return key, "ec_p256", nil
		}
	case *rsa.PrivateKey:
		if key.N.BitLen() == 2048 && key.Validate() == nil {
			return key, "rsa_2048", nil
		}
	}
	return nil, "", ErrInvalid
}

func certificates(in Input) ([]*x509.Certificate, error) {
	data := []byte(in.FullchainPEM)
	if in.FullchainPEM != "" {
		if in.CertPEM != "" || in.ChainPEM != "" {
			return nil, ErrInvalid
		}
	} else {
		if _, rest, err := block([]byte(in.CertPEM)); err != nil || len(rest) != 0 || strings.TrimSpace(in.ChainPEM) == "" {
			return nil, ErrInvalid
		}
		data = []byte(in.CertPEM + "\n" + in.ChainPEM)
	}
	var certs []*x509.Certificate
	for len(data) > 0 {
		b, rest, err := block(data)
		if err != nil || b.Type != "CERTIFICATE" || len(certs) >= 10 {
			return nil, ErrInvalid
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, ErrInvalid
		}
		certs = append(certs, c)
		data = rest
	}
	if len(certs) == 0 {
		return nil, ErrInvalid
	}
	return certs, nil
}

func (s *Store) Validate(input Input, exactDomains []string) (Version, error) {
	v, _, err := s.validate(input, exactDomains)
	return v, err
}

const (
	leafName  = "cert.pem"
	chainName = "chain.pem"
	fullName  = "fullchain.pem"
	keyName   = "privkey.pem"
)

type files map[string][]byte

func (s *Store) validate(in Input, exact []string) (Version, files, error) {
	if len(in.CertPEM)+len(in.ChainPEM)+len(in.FullchainPEM)+len(in.PrivateKeyPEM) > maxInput {
		return Version{}, nil, ErrInvalid
	}
	certs, err := certificates(in)
	if err != nil {
		return Version{}, nil, ErrInvalid
	}
	signer, algorithm, err := parseKey([]byte(in.PrivateKeyPEM))
	if err != nil {
		return Version{}, nil, ErrInvalid
	}
	leaf := certs[0]
	pub, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil || !bytes.Equal(pub, leaf.RawSubjectPublicKeyInfo) || leaf.IsCA || len(leaf.IPAddresses) > 0 || len(leaf.URIs) > 0 || len(leaf.EmailAddresses) > 0 ||
		(leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return Version{}, nil, ErrInvalid
	}
	domains, err := Domains(leaf.DNSNames)
	if err != nil {
		return Version{}, nil, ErrInvalid
	}
	if exact != nil {
		wanted, err := Domains(exact)
		if err != nil || len(wanted) != len(domains) {
			return Version{}, nil, ErrInvalid
		}
		for _, d := range wanted {
			if !slices.Contains(domains, d) {
				return Version{}, nil, ErrInvalid
			}
		}
	}
	chain, err := s.trusted(certs, s.Now())
	if err != nil {
		return Version{}, nil, ErrInvalid
	}
	private, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		return Version{}, nil, ErrInvalid
	}
	result := files{chainName: {}, keyName: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})}
	for i, c := range chain {
		name := chainName
		if i == 0 {
			name = leafName
		}
		result[name] = append(result[name], pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	result[fullName] = slices.Concat(result[leafName], result[chainName])
	loc := clock.Location()
	v := Version{Domains: domains, Serial: leaf.SerialNumber.Text(16), FingerprintSHA256: digest(leaf.Raw), Issuer: leaf.Issuer.String(), KeyAlgorithm: algorithm,
		NotBefore: leaf.NotBefore.In(loc), NotAfter: leaf.NotAfter.In(loc), Digest: digest(slices.Concat(result[fullName], result[keyName])), ProtectedReasons: []string{}}
	return v, result, nil
}

// Only accept a complete verified path in the submitted order. The trust
// anchor may be present in the input, but never belongs in chain.pem.
func (s *Store) trusted(certs []*x509.Certificate, now time.Time) ([]*x509.Certificate, error) {
	roots := s.Roots
	if roots == nil {
		roots = publicRoots()
	}
	intermediate := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediate.AddCert(c)
	}
	chains, err := certs[0].Verify(x509.VerifyOptions{CurrentTime: now, Roots: roots, Intermediates: intermediate, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if err != nil || !now.Before(certs[0].NotAfter) {
		return nil, ErrInvalid
	}
	for _, chain := range chains {
		if len(chain) < 2 || len(certs) < len(chain)-1 || len(certs) > len(chain) {
			continue
		}
		if slices.EqualFunc(certs, chain[:len(certs)], (*x509.Certificate).Equal) {
			return chain[:len(chain)-1], nil
		}
	}
	return nil, ErrInvalid
}
