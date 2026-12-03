package driver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Resolver-only tests consume the prepared namespace, not mount evidence.
func (d *DockerComposeDriver) candidateConfigYAML(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, raw string) (ComposeNamespace, error) {
	v, err := d.prepareCandidate(ctx, target, priv, ns, raw)
	return v.ns, err
}

// These are the normalized Linux Compose v2 service references, not the raw
// candidate YAML. Only an effective file-backed attachment can explain a bind.
func TestDeployFileResourceMounts(t *testing.T) {
	const model = `{"configs":{"cfg":{"file":"/persistent/config$$"},"unknown":{"file":"/unverified/path"}},"secrets":{"key":{"file":"/persistent/key"},"env":{"environment":"VALUE"}},"services":{"web":{"configs":[{"source":"cfg"},{"source":"cfg","target":"rel"},{"source":"unknown"}],"secrets":[{"source":"key"},{"source":"key","target":"sub/key"},{"source":"key","target":"/absolute"},{"source":"key","target":"/anonymous"},{"source":"env"}],"volumes":[{"type":"volume","target":"/anonymous"}]},"db":{"image":"db"}}}`
	var cfg composeConfig
	if err := json.Unmarshal([]byte(model), &cfg); err != nil {
		t.Fatal(err)
	}
	b, err := cfg.deployBindings(func(file string) bool { return file == "/persistent/config$" || file == "/persistent/key" })
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		svc, dst, path string
		rw, ok         bool
	}{
		{"web", "/cfg", "/persistent/config$", false, true},
		{"web", "/rel", "/persistent/config$", false, true},
		{"web", "/run/secrets/key", "/persistent/key", false, true},
		{"web", "/run/secrets/sub/key", "/persistent/key", false, true},
		{"web", "/absolute", "/persistent/key", false, true},
		{"web", "/cfg", "/other/config", false, false},
		{"web", "/unknown", "/unverified/path", false, false},
		{"web", "/cfg", "/persistent/config$", true, false},
		{"db", "/cfg", "/persistent/config$", false, false},
		{"web", "/run/secrets/env", "/persistent/key", false, false},
		{"web", "/anonymous", "/persistent/key", false, false},
	} {
		got := b[tc.svc][tc.dst] == (directBinding{"bind", tc.path, tc.rw})
		if got != tc.ok {
			t.Errorf("%s:%s binding=%+v, want match=%v", tc.svc, tc.dst, b[tc.svc][tc.dst], tc.ok)
		}
	}
	if len(b.namedVolumes()) != 0 {
		t.Fatal("file binds or anonymous declarations entered named-volume evidence")
	}
}
