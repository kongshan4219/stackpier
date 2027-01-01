package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyFileVerifiedReturnsSyncAndCloseErrors(t *testing.T) {
	dir := t.TempDir()
	syncErr := errors.New("injected fsync failure")
	closeErr := errors.New("injected close failure")

	cases := []struct {
		name      string
		copyErr   error
		syncErr   error
		closeErr  error
		wantMatch error
	}{
		{name: "sync error only", syncErr: syncErr, wantMatch: syncErr},
		{name: "close error only", closeErr: closeErr, wantMatch: closeErr},
		{name: "both sync and close errors", syncErr: syncErr, closeErr: closeErr, wantMatch: syncErr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(dir, tc.name+".bin")
			if err := os.WriteFile(dst, []byte("partial"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := finalizeVerifiedWrite(dst, tc.copyErr, tc.syncErr, tc.closeErr)
			if err == nil {
				t.Fatalf("expected non-nil error for %s, got nil", tc.name)
			}
			if !errors.Is(err, tc.wantMatch) {
				t.Fatalf("expected error matching %v, got %v", tc.wantMatch, err)
			}
			if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
				t.Fatalf("expected failed copy destination %s to be removed, statErr=%v", dst, statErr)
			}
		})
	}

	okDst := filepath.Join(dir, "ok.bin")
	if err := os.WriteFile(okDst, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := finalizeVerifiedWrite(okDst, nil, nil, nil); err != nil {
		t.Fatalf("expected nil on clean write, got %v", err)
	}
	if _, err := os.Stat(okDst); err != nil {
		t.Fatalf("expected clean destination kept: %v", err)
	}
}
