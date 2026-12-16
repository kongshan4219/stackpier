package material

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Restrict production trust to enabled Mozilla roots. SystemCertPool may
// additionally include local authorities and SSL_CERT_FILE overrides.
var publicRoots = sync.OnceValue(func() *x509.CertPool {
	config, _ := os.ReadFile("/etc/ca-certificates.conf")
	return mozillaRoots("/usr/share/ca-certificates", config)
})

func mozillaRoots(dir string, config []byte) *x509.CertPool {
	roots := x509.NewCertPool()
	for line := range strings.Lines(string(config)) {
		name, ok := strings.CutPrefix(strings.TrimSpace(line), "mozilla/")
		if !ok || name != filepath.Base(name) || !strings.HasSuffix(name, ".crt") {
			continue
		}
		path := filepath.Join(dir, "mozilla", name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(path)
		if err == nil {
			roots.AppendCertsFromPEM(data)
		}
	}
	return roots
}
