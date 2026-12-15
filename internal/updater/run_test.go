package updater

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testVersion = "v1.2.3"
const testScript = `#!/bin/bash
release_version='v1.2.3'
set -eu
test "$1" = --apply-update && test "$2" = --version && test "$3" = "$release_version" || exit 11
test -z "${STACKPIER_TEST_SECRET:-}"
cat stackpier-linux-amd64 > ../stackpier
`

type assets map[string]string

func fixture(script string) assets {
	return assets{binaryName: "binary", scriptName: script,
		manifestName: fmt.Sprintf("%x *%s\n%x  %s\n", sha256.Sum256([]byte("binary")), binaryName, sha256.Sum256([]byte(script)), scriptName)}
}

func (a assets) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != "GET" || req.URL.String() != "https://github.com/kongshan4219/stackpier/releases/download/v1.2.3/"+filepath.Base(req.URL.Path) || req.Header.Get("Authorization") != "" {
		return nil, errors.New("unexpected request")
	}
	s, ok := a[filepath.Base(req.URL.Path)]
	if !ok {
		return nil, errors.New("missing asset")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s))}, nil
}

func TestReleaseGuards(t *testing.T) {
	for name, mutate := range map[string]func(assets){
		"script changed":     func(a assets) { a[scriptName] += "tampered" },
		"binary changed":     func(a assets) { a[binaryName] += "tampered" },
		"missing":            func(a assets) { delete(a, scriptName) },
		"duplicate checksum": func(a assets) { a[manifestName] += a[manifestName] },
		"oversize manifest":  func(a assets) { a[manifestName] += strings.Repeat("x", 65537) },
		"oversize script":    func(a assets) { a[scriptName] = strings.Repeat("x", 1<<20+1) },
		"wrong tag": func(a assets) {
			for k, v := range fixture(strings.Replace(testScript, testVersion, "v2.0.0", 1)) {
				a[k] = v
			}
		},
		"duplicate tag": func(a assets) {
			for k, v := range fixture(testScript + "release_version='v1.2.3'\n") {
				a[k] = v
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := fixture(testScript)
			mutate(a)
			ready := false
			root := t.TempDir()
			err := run(t.Context(), &http.Client{Transport: a}, root, testVersion, "", func(apply func() error) error { ready = true; return apply() }, "unused")
			if err == nil || ready {
				t.Fatal("invalid asset accepted", err)
			}
			empty(t, root)
		})
	}
	for _, bad := range []string{"../v1.2.3", "v1.2.3-pre", "v01.2.3", "v1.2.3;test"} {
		if validVersion.MatchString(bad) {
			t.Fatal(bad)
		}
	}
	for _, url := range []string{"http://github.com/path", "https://example.org/asset", "https://user@github.com/asset", "https://github.com:443/path"} {
		req, _ := http.NewRequest("GET", url, nil)
		if checkRedirect(req, nil) == nil {
			t.Fatal(url)
		}
	}
	release, _ := http.NewRequest("GET", "https://release-assets.githubusercontent.com/asset", nil)
	if checkRedirect(release, nil) != nil || checkRedirect(release, make([]*http.Request, 5)) == nil {
		t.Fatal("bad release redirect handling")
	}
}

func empty(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) > 0 {
		t.Fatalf("staging left behind: %v %v", files, err)
	}
}

func TestSupervisorAndScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash required for script subprocess")
	}
	t.Setenv("STACKPIER_TEST_SECRET", "not for the child")
	for _, tc := range []struct {
		name, script            string
		backupOK                bool
		ready, applied, success bool
	}{
		{"approved", testScript, true, true, true, true},
		{"backup failed", testScript, false, true, false, false},
		{"bad release digest", testScript, true, false, false, false},
		{"empty switch", testScript + "\n: > ../stackpier\n", true, true, false, false},
		{"script exited", testScript + "exit 12\n", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := fixture(tc.script)
			root := t.TempDir()
			p := filepath.Join(root, "stackpier")
			link := filepath.Join(root, "stackpier-update")
			if err := os.WriteFile(p, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(p, link); err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(a[manifestName])))
			if !tc.ready {
				digest += "0"
			}
			ready := false
			err := run(context.Background(), &http.Client{Transport: a}, root, testVersion, digest, func(apply func() error) error {
				ready = true
				if !tc.backupOK {
					return errors.New("backup unavailable")
				}
				return apply()
			}, bash)
			if (err == nil) != tc.success || ready != tc.ready {
				t.Fatal(ready, err)
			}
			b, err := os.ReadFile(p)
			if err != nil || (string(b) == "binary") != tc.applied {
				t.Fatal(string(b), err)
			}
			for _, name := range []string{p, link} {
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			}
			empty(t, root)
		})
	}
}

func TestLatestAndVersion(t *testing.T) {
	if !Newer("v0.9.0", "v0.10.0") || !Newer("v1.0.0-pre", "v1.0.0") {
		t.Fatal("version comparison")
	}
	for _, v := range []string{"v0.3.0", "v0.2.0", "v2.0.0-pre", "v2.0.0; exit", "../v2.0.0", "v02.0.0"} {
		if Newer("v0.3.0", v) {
			t.Fatal(v)
		}
	}
	release := `{"tag_name":"v1.2.3","published_at":"2026-12-01T00:00:00Z","draft":false,"prerelease":false,"assets":[{"name":"stackpier-linux-amd64"},{"name":"install.sh"},{"name":"SHA256SUMS","digest":"sha256:abcd"}]}`
	if got, err := manifestDigest([]byte(release), testVersion); err != nil || got != "sha256:abcd" {
		t.Fatal(got, err)
	}
	for _, change := range [][2]string{{"v1.2.3", "v1.2.4"}, {"draft\":false", "draft\":true"}, {"prerelease\":false", "prerelease\":true"}, {"install.sh", "missing"}, {"install.sh", "SHA256SUMS"}, {`{"name":"install.sh"}`, `{"name":"install.sh"},{"name":"install.sh"}`}} {
		if _, err := manifestDigest([]byte(strings.Replace(release, change[0], change[1], 1)), testVersion); err == nil {
			t.Fatal(change)
		}
	}
}

func TestCompatibleRestore(t *testing.T) {
	for version, want := range map[string]bool{"": false, "v0.5.0": false, "v0.5.99": false, "v0.6.0-pre": false, "v0.6.0": true, "v0.6.1": true, "v0.10.0": true, "v1.0.0": true, "unknown": false} {
		if CompatibleRestore(version) != want {
			t.Errorf("restore %q: want %v", version, want)
		}
	}
}

func TestBackupImpactIndependentOfMountedStorage(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	if err := os.WriteFile(path, []byte(`{"master_key":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if InspectBackupImpact(root).Restriction("v0.6.0") != "" {
		t.Fatal("blocked unused legacy config")
	}
	if err := os.WriteFile(path, []byte(`{"master_key":"test","backup_limits":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if InspectBackupImpact(root).Restriction("v0.6.0") == "" {
		t.Fatal("old config decoder cannot accept M7 settings")
	}
	if err := os.Mkdir(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", ".stackpier-backup-used"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	impact := InspectBackupImpact(root)
	if impact.Restriction("v0.6.99") != BackupGenerationUnsupported || impact.Restriction("v0.7.0") != "" || !impact.RequiresReconciliation {
		t.Fatalf("unsafe restore: %+v", impact)
	}
}
