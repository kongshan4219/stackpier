package material

import (
	"os"
	"testing"
)

func TestLeafWithDirectTrustAnchorPublishesEmptyChain(t *testing.T) {
	s, ca, id := publisher(t)
	ca.inter = ca.ca
	ca.interKey = ca.caKey
	input := ca.input(t, 1, nil, nil)
	input.FullchainPEM = input.CertPEM + input.ChainPEM
	input.CertPEM = ""
	input.ChainPEM = ""
	vid, err := s.Publish(t.Context(), operation(t, s, id), "import", input)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(s.Paths("example.com").Chain)
	if err != nil || len(body) != 0 {
		t.Fatalf("expected empty chain.pem: %v", err)
	}
	fullchain, err := s.Fullchain(t.Context(), id, vid)
	if err != nil || string(fullchain)+pemCert(ca.ca) != input.FullchainPEM {
		t.Fatal("download included root or missed leaf")
	}
}
