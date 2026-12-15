package driver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Execute the production source check, replacing only mountinfo with an
// unprivileged fixture. Instrument the open, not just the eventual return code.
func TestCandidateSourceIdentityBeforeOpen(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	for _, tc := range []struct {
		name, mode, mount, link string
		reject                  bool
	}{
		{"copy-regular", "copy", "", "", false}, {"live-persistent", "live", "", "", false},
		{"workload-mount", "copy", "ROOT", "", true}, {"parent-mount", "copy", "ROOT/private space", "", true},
		{"input-mount", "copy", "PATH", "", true}, {"unrelated-mount", "copy", "ROOT/private space/prefix-other", "", false},
		{"live-mounted", "live", "PATH", "", true}, {"unknown-mountinfo", "copy", "MALFORMED", "", true},
		{"hardlink-compose", "copy", "", "hard", true}, {"live-hardlink-compose", "live", "", "hard", true},
		{"softlink-env", "copy", "", "soft", true}, {"live-dir-alias", "live", "", "dir", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			volume := filepath.VolumeName(dir)
			drive := len(volume) == 2 && volume[1] == ':' && filepath.IsAbs(dir)
			var root string
			if drive {
				// MSYS pwd -P may shorten the Windows temp directory to /tmp.
				// That mount belongs to a shell session, so use the drive path.
				root = "/" + strings.ToLower(volume[:1]) + filepath.ToSlash(dir[2:]) + "/pub"
			} else {
				cmd := exec.Command(sh, "-c", "pwd -P")
				cmd.Dir = dir
				b, err := cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				root = strings.TrimSpace(string(b)) + "/pub"
			}
			local := func(p string) string { return filepath.ToSlash(filepath.Join(dir, p)) }
			for _, p := range []string{"pub/private space", "stage"} {
				if err := os.MkdirAll(local(p), 0700); err != nil {
					t.Fatal(err)
				}
			}
			const sentinel = "private-file-sentinel"
			p := root + "/private space/" + sentinel
			f := local("pub/private space/" + sentinel)
			for _, s := range []string{".env", "compose.yaml"} {
				if err := os.WriteFile(local("pub/"+s), []byte("old bytes"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch tc.link {
			case "hard":
				err = os.Link(local("pub/compose.yaml"), f)
			case "soft":
				err = os.Symlink(local("pub/.env"), f)
			case "dir":
				err = os.Symlink(local("pub"), local("pub/alias"))
				p = root + "/alias/.env"
			default:
				err = os.WriteFile(f, []byte("allowed bytes"), 0600)
			}
			if err != nil {
				if tc.link != "" {
					t.Skip("host cannot create fixture link")
				}
				t.Fatal(err)
			}
			mi := "21 20 8:1 / / rw - ext4 /dev/root rw\n"
			if tc.mount == "MALFORMED" {
				mi = "bad\n"
			} else if tc.mount != "" {
				mp := strings.NewReplacer("ROOT", root, "PATH", p).Replace(tc.mount)
				mi += "22 21 8:1 /elsewhere " + strings.ReplaceAll(mp, " ", `\040`) + " rw - ext4 /dev/root rw\n"
			}
			if err := os.WriteFile(local("stage/candidate-path.mountinfo"), []byte(mi), 0600); err != nil {
				t.Fatal(err)
			}
			sourceStatus := "unknown"
			d := NewDockerComposeDriver(&stubPreflightExec{fn: func(s string) (remote.CommandResult, error) {
				if strings.Contains(s, sentinel) {
					t.Fatal("interpolated filename in remote argv")
				}
				s = strings.ReplaceAll(s, "/proc/self/mountinfo", `"$manifest.mountinfo"`)
				s = strings.ReplaceAll(s, `exec 3< "$p"`, `echo opened > "$dest.open"; exec 3< "$p"`)
				c := exec.Command(sh, "-c", s)
				out, err := c.Output()
				switch status := strings.TrimSpace(string(out)); status {
				case "MISSING", "COPIED", "LIVE":
					sourceStatus = status
				}
				var x *exec.ExitError
				if errors.As(err, &x) {
					return remote.CommandResult{ExitCode: x.ExitCode()}, nil
				}
				return remote.CommandResult{Stdout: string(out)}, err
			}}, localUpload{})
			v := candidateView{ctx: t.Context(), ns: ComposeNamespace{WorkloadDir: root}, stage: local("stage"), d: d, sources: map[[2]string]string{}}
			got, err := v.sourceFile(p, tc.mode)
			if (err != nil) != tc.reject {
				t.Fatalf("rejected=%t: %v", tc.reject, err)
			}
			if err != nil && strings.Contains(err.Error(), sentinel) {
				t.Fatal("private filename in error")
			}
			_, openErr := os.Stat(local("stage/input-0.open"))
			if tc.reject || tc.mode == "live" {
				if !os.IsNotExist(openErr) {
					t.Fatal("source opened instead of metadata-only check")
				}
				if _, e := os.Stat(local("stage/input-0")); !os.IsNotExist(e) {
					t.Fatal("unexpected snapshot")
				}
				if err == nil && got != p {
					t.Fatal("live resource was redirected")
				}
			} else {
				b, e := os.ReadFile(got)
				if e != nil || string(b) != "allowed bytes" || openErr != nil {
					// Do not print local paths, script output or file contents.
					var readCode, markerCode syscall.Errno
					errors.As(e, &readCode)
					errors.As(openErr, &markerCode)
					t.Fatalf("ordinary file not snapshotted: status=%s bytes=%d read-errno=%d marker-errno=%d pwd-control=%t",
						sourceStatus, len(b), readCode, markerCode, strings.ContainsAny(root, "\n\r\x1b"))
				}
			}
		})
	}
}
