package material

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIdenticalLeafDistinctChain(t *testing.T) {
	s, ca, id := publisher(t)
	old := ca.input(t, 1, nil, nil)
	sameLeaf := old
	alt := *ca.inter
	alt.SubjectKeyId = nil
	alt.NotBefore = alt.NotBefore.Add(1e9)
	ca.inter = issue(t, &alt, ca.ca, ca.caKey, ca.interKey)
	sameLeaf.ChainPEM = pemCert(ca.inter)
	first, e := s.Publish(t.Context(), operation(t, s, id), "import", old)
	if e != nil {
		t.Fatal(e)
	}
	second, e := s.Publish(t.Context(), operation(t, s, id), "import", sameLeaf)
	if e != nil || second == first {
		t.Fatalf("chain change lost: %v", e)
	}
	all, e := s.Versions(t.Context(), id, nil)
	if e != nil || len(all) != 2 || all[0].FingerprintSHA256 != all[1].FingerprintSHA256 {
		t.Fatalf("versions %v %v", all, e)
	}
}

func TestSnapshotRejectsUntrackedMaterial(t *testing.T) {
	s, ca, id := publisher(t)
	_, e := s.Publish(t.Context(), operation(t, s, id), "import", ca.input(t, 1, nil, nil))
	if e != nil {
		t.Fatal(e)
	}
	for _, area := range []string{staging, accounts, history, filepath.Join(history, id)} {
		p := filepath.Join(s.data, "cert", area, "unexpected")
		if e = os.WriteFile(p, []byte("untracked"), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e = Verify(t.Context(), s.db, s.data); e == nil {
			t.Errorf("accepted untracked file in %s", area)
		}
		if e = os.Remove(p); e != nil {
			t.Fatal(e)
		}
	}
}

func TestUnsupportedRenameLeavesCurrent(t *testing.T) {
	s, ca, id := publisher(t)
	in := ca.input(t, 1, nil, nil)
	vid, err := s.Publish(t.Context(), operation(t, s, id), "import", in)
	if err != nil {
		t.Fatal(err)
	}
	second := New(s.db, s.data)
	second.Roots = s.Roots
	seen := 0
	second.switchDir = func(*directory, string, *directory, string, bool) error { seen++; return ErrUnsupported }
	if err = second.Initialize(); err != nil {
		t.Fatal(err)
	}
	if err = second.Supported(); !errors.Is(err, ErrUnsupported) || seen == 0 {
		t.Fatalf("filesystem probe: %d %v", seen, err)
	}
	if _, err = second.Publish(t.Context(), operation(t, second, id), "acme", ca.input(t, 2, nil, nil)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("publication accepted: %v", err)
	}
	assertPublished(t, second, id, vid, in)
}
