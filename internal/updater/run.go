// Package updater manages local installation and systemd updates. It never
// accepts a URL, installation path or shell command from the web application.
package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	rootDir      = "/opt/stackpier-server"
	releaseBase  = "https://github.com/kongshan4219/stackpier/releases/download/"
	binaryName   = "stackpier-linux-amd64"
	scriptName   = "install.sh"
	manifestName = "SHA256SUMS"
)

var validVersion = regexp.MustCompile("^v(0|[1-9][0-9]{0,8})([.](0|[1-9][0-9]{0,8})){2}$")
var stamp = regexp.MustCompile("(?m)^release_version='([^'\\n]*)'$")

var versionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-pre)?$`)

const RollbackRestriction = "v0.6.0 跨版本升级已变更模板存储格式，不能回滚到 v0.6.0 之前的版本。"

// CompatibleRestore excludes versions that interpret a directory name as a template identity.
func CompatibleRestore(version string) bool {
	return versionPattern.MatchString(version) && !Newer(version, "v0.6.0")
}

// Newer applies the same stable-release policy at the HTTP and privileged boundaries.
func Newer(current, target string) bool {
	a, b := versionPattern.FindStringSubmatch(current), versionPattern.FindStringSubmatch(target)
	if a == nil || b == nil || b[4] != "" {
		return false
	}
	for i := 1; i <= 3; i++ {
		l, _ := strconv.Atoi(a[i])
		r, _ := strconv.Atoi(b[i])
		if l != r {
			return l < r
		}
	}
	return a[4] == "-pre"
}

func manifestDigest(raw []byte, version string) (string, error) {
	var meta struct {
		Tag               string `json:"tag_name"`
		Published         string `json:"published_at"`
		Draft, Prerelease *bool
		Assets            []struct{ Name, Digest string }
	}
	invalid := errors.New("官方正式版或资产已变化")
	if json.Unmarshal(raw, &meta) != nil || meta.Tag != version || meta.Published == "" || meta.Draft == nil || *meta.Draft || meta.Prerelease == nil || *meta.Prerelease {
		return "", invalid
	}
	counts := map[string]int{}
	var digest string
	for _, a := range meta.Assets {
		counts[a.Name]++
		if a.Name == manifestName {
			digest = a.Digest
		}
	}
	if counts[binaryName] != 1 || counts[scriptName] != 1 || counts[manifestName] != 1 {
		return "", invalid
	}
	return digest, nil
}

func officialRelease(version string, prepare func(func() error) error) error {
	var meta bytes.Buffer
	client := &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx := context.Background()
	if err := fetch(ctx, client, "https://api.github.com/repos/kongshan4219/stackpier/releases/latest", 2<<20, &meta); err != nil {
		return err
	}
	digest, err := manifestDigest(meta.Bytes(), version)
	if err != nil {
		return err
	}
	return run(ctx, &http.Client{Timeout: 180 * time.Second, CheckRedirect: checkRedirect}, rootDir, version, digest, prepare, "/bin/bash")
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) < 5 && req.URL.Scheme == "https" && req.URL.User == nil {
		switch req.URL.Host {
		case "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com":
			return nil
		}
	}
	return errors.New("untrusted release redirect")
}

func fetch(ctx context.Context, client *http.Client, url string, limit int64, dst io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength > limit {
		return errors.New("invalid release response")
	}
	n, err := io.Copy(dst, io.LimitReader(res.Body, limit+1))
	if err != nil {
		return err
	}
	if n == 0 || n > limit {
		return errors.New("invalid release size")
	}
	return nil
}

func matches(manifest, name string, digest []byte) bool {
	count := 0
	for _, line := range strings.Split(manifest, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if len(line) > 65 && (line[64:] == " *"+name || line[64:] == "  "+name) {
			if line[:64] != hex.EncodeToString(digest) {
				return false
			}
			count++
		}
	}
	return count == 1
}

func run(ctx context.Context, client *http.Client, root, version, digest string, prepare func(func() error) error, bash string) error {
	if !validVersion.MatchString(version) {
		return errors.New("invalid release version")
	}
	base := releaseBase + version + "/"
	var sums, script bytes.Buffer
	if err := fetch(ctx, client, base+manifestName, 64<<10, &sums); err != nil {
		return err
	}
	if digest != "" && digest != fmt.Sprintf("sha256:%x", sha256.Sum256(sums.Bytes())) {
		return errors.New("release manifest changed")
	}
	if err := fetch(ctx, client, base+scriptName, 1<<20, &script); err != nil {
		return err
	}
	hash := sha256.Sum256(script.Bytes())
	tags := stamp.FindAllStringSubmatch(script.String(), 2)
	if !matches(sums.String(), scriptName, hash[:]) || len(tags) != 1 || tags[0][1] != version {
		return errors.New("invalid release installer")
	}

	dir, err := os.MkdirTemp(root, ".download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	f, err := os.OpenFile(filepath.Join(dir, binaryName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	err = fetch(ctx, client, base+binaryName, 256<<20, io.MultiWriter(f, h))
	closeErr := f.Close()
	if err != nil || closeErr != nil || !matches(sums.String(), binaryName, h.Sum(nil)) {
		return errors.New("binary download or checksum failed")
	}

	// The supervisor calls apply only after the backup and recovery marker
	// are durable. The script on stdin is exactly the content we hashed.
	return prepare(func() error {
		ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bash, "--noprofile", "--norc", "-s", "--", "--apply-update", "--version", version)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
		cmd.Stdin = &script
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := runInstaller(cmd); err != nil {
			return err
		}
		hash, err := hashFile(filepath.Join(root, "stackpier"))
		if err != nil || hash != hex.EncodeToString(h.Sum(nil)) || !sameFile(filepath.Join(root, "stackpier"), filepath.Join(root, "stackpier-update")) {
			return errors.New("升级后程序与发行版不一致")
		}
		return nil
	})
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sameFile(a, b string) bool {
	x, e1 := os.Stat(a)
	y, e2 := os.Stat(b)
	return e1 == nil && e2 == nil && os.SameFile(x, y)
}
