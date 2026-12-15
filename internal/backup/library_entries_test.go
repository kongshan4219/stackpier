package backup

import (
	"strings"
	"testing"
)

func TestValidatedManifestBoundaries(t *testing.T) {
	good := Entry{Path: "all_databases.sql", Type: "file", Size: 4, SHA256: libraryDigest([]byte("SQL;"))}
	if n, err := validateEntries([]Entry{good}, 4, 1, false); err != nil || n != 4 {
		t.Fatalf("valid manifest size=%d err=%v", n, err)
	}
	for _, path := range []string{"../x", "/tmp", "C:/tmp", "con", "a\\b", "a:stream", "./x", "x/", "x//y", "\n", strings.Repeat("d/", 65) + "f"} {
		bad := good
		bad.Path = path
		if _, err := validateEntries([]Entry{bad}, 4, 1, false); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	bad := good
	bad.Path += ".more"
	for _, pair := range [][]Entry{{good, good}, {good, bad}, {good, {Type: "directory", Path: good.Path + "/child"}}} {
		if _, err := validateEntries(pair, 7, 2, false); err == nil {
			t.Errorf("accepted bad pair: %v", pair)
		}
	}
	good.SHA256 = ""
	if _, err := validateEntries([]Entry{good}, 4, 1, false); err == nil {
		t.Fatal("accepted missing digest from remote")
	}
	if _, err := validateEntries([]Entry{good}, 4, 1, true); err != nil {
		t.Fatal("import digest should be optional")
	}
}
