package material

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDomainsAndDirectory(t *testing.T) {
	if paths := New(nil, t.TempDir()).Paths("../../foreign"); paths != (Paths{}) {
		t.Fatal("returned paths outside the managed directory")
	}
	got, err := Domains([]string{"Site.Example.COM.", "*.Example.com", "example.com", "example.COM"})
	if err != nil || !slices.Equal(got, []string{"site.example.com", "*.example.com", "example.com"}) {
		t.Fatalf("domains %v %v", got, err)
	}
	for _, value := range []string{"*", "127.0.0.1", "*.127.0.0.1", "localhost", " *.example.com", "foo.*.com", "foo..com", "foo-.com", "*.example.com..", "foo:80", "https://example.com", "è.com", "_a.com"} {
		if _, err := Domains([]string{value}); err == nil {
			t.Errorf("invalid DNS %q", value)
		}
	}
	for _, value := range []string{".accounts", "..", "foo/../bar", "/tmp", `a\b`, "CON", "a\x00", "*.example.com", "x."} {
		if _, err := Directory(value, "example.com"); err == nil {
			t.Errorf("invalid directory %q", value)
		}
	}
	if d, err := Directory("", "*.Example.COM."); d != "example.com" || err != nil {
		t.Fatalf("directory %q %v", d, err)
	}
}

func key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

type authority struct {
	ca, inter       *x509.Certificate
	caKey, interKey *ecdsa.PrivateKey
	now             time.Time
}

func issue(t *testing.T, c, p *x509.Certificate, signer, subject crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, c, p, subject.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func testCA(t *testing.T, s *Store) authority {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	ca := authority{caKey: key(t), interKey: key(t), now: now}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Root"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour)}
	ca.ca = issue(t, template, template, ca.caKey, ca.caKey)
	template.Subject.CommonName = "Intermediate"
	ca.inter = issue(t, template, ca.ca, ca.caKey, ca.interKey)
	s.Roots = x509.NewCertPool()
	s.Roots.AddCert(ca.ca)
	s.Now = func() time.Time { return now }
	return ca
}

func pemCert(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}
func (c authority) input(t *testing.T, n int, change func(*x509.Certificate), signer crypto.Signer) Input {
	t.Helper()
	if signer == nil {
		signer = key(t)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(int64(n)), DNSNames: []string{"*.example.com", "example.com"}, NotBefore: c.now.Add(-time.Hour), NotAfter: c.now.Add(30 * 24 * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if change != nil {
		change(cert)
	}
	leaf := issue(t, cert, c.inter, c.interKey, signer)
	der, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		t.Fatal(err)
	}
	return Input{CertPEM: pemCert(leaf), ChainPEM: pemCert(c.inter), PrivateKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
}

func TestValidateChainPairAndExactSAN(t *testing.T) {
	s := New(nil, t.TempDir())
	ca := testCA(t, s)
	in := ca.input(t, 1, nil, nil)
	v, err := s.Validate(in, []string{"example.com", "*.example.com"})
	if err != nil || v.KeyAlgorithm != "ec_p256" || len(v.FingerprintSHA256) != 64 || v.Digest == "" {
		t.Fatalf("valid chain %v %v", v, err)
	}
	full := Input{FullchainPEM: in.CertPEM + in.ChainPEM + pemCert(ca.ca), PrivateKeyPEM: in.PrivateKeyPEM}
	if other, err := s.Validate(full, nil); err != nil || v.Digest != other.Digest {
		t.Fatalf("normalized full chain: %v %v", other, err)
	}
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Validate(ca.input(t, 2, nil, k), nil); err != nil || got.KeyAlgorithm != "rsa_2048" {
		t.Fatalf("RSA: %v %v", got, err)
	}
	if _, err := s.Validate(in, []string{"example.com", "sub.example.com"}); err == nil {
		t.Fatal("accepted wildcard as literal")
	}
	for name, change := range map[string]func(*x509.Certificate){
		"expired": func(c *x509.Certificate) { c.NotAfter = ca.now },
		"future":  func(c *x509.Certificate) { c.NotBefore = ca.now.Add(time.Minute) },
		"client":  func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		"ip":      func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)} },
	} {
		if _, err := s.Validate(ca.input(t, 2, change, nil), nil); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for name, change := range map[string]func(*Input){
		"mismatch": func(x *Input) { x.PrivateKeyPEM = ca.input(t, 3, nil, nil).PrivateKeyPEM },
		"encrypted": func(x *Input) {
			x.PrivateKeyPEM = strings.ReplaceAll(x.PrivateKeyPEM, "PRIVATE KEY", "ENCRYPTED PRIVATE KEY")
		},
		"missing": func(x *Input) { x.ChainPEM = "" }, "wrong": func(x *Input) { x.ChainPEM = pemCert(ca.ca) },
		"repeated": func(x *Input) { x.ChainPEM += x.ChainPEM }, "wrong order": func(x *Input) { x.ChainPEM = pemCert(ca.ca) + x.ChainPEM },
		"mixed": func(x *Input) { x.FullchainPEM = full.FullchainPEM }, "leading": func(x *Input) { x.CertPEM = "stray" + x.CertPEM },
		"excess": func(x *Input) { x.ChainPEM += strings.Repeat(" ", 1<<20) }, "trailing": func(x *Input) { x.PrivateKeyPEM += "stray" },
	} {
		bad := in
		change(&bad)
		if _, err := s.Validate(bad, nil); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	s.Roots = nil
	if _, err := s.Validate(in, nil); err == nil {
		t.Fatal("trusted isolated root in production")
	}
}
