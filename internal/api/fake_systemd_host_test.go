package api_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// fakeLinuxFS is a pure in-memory POSIX + systemd simulator for API tests
// (including testing/synctest tests that cannot spawn OS processes).
type fakeLinuxFS struct {
	mu      sync.Mutex
	nextIno uint64
	dirs    map[string]uint32
	files   map[string]fakeFile
	inodes  map[string]uint64
	units   map[string]*fakeUnit
	onWrite func(path string, data []byte) error
	onExec  func(script string) (remote.CommandResult, bool, error)
}

type fakeFile struct {
	data []byte
	mode uint32
}

type fakeUnit struct {
	active  string
	enabled bool
}

func newFakeLinuxFS() *fakeLinuxFS {
	return &fakeLinuxFS{
		nextIno: 100,
		dirs: map[string]uint32{
			"/":                   0o755,
			"/tmp":                0o755,
			"/etc":                0o755,
			"/etc/systemd":        0o755,
			"/etc/systemd/system": 0o755,
			"/opt":                0o755,
			"/opt/stackpier":      0o755,
		},
		files:  map[string]fakeFile{},
		inodes: map[string]uint64{"/": 1},
		units:  map[string]*fakeUnit{},
	}
}

func (f *fakeLinuxFS) ino(p string) uint64 {
	if v, ok := f.inodes[p]; ok {
		return v
	}
	f.nextIno++
	f.inodes[p] = f.nextIno
	return f.nextIno
}

func (f *fakeLinuxFS) putFile(p string, data []byte, mode uint32) error {
	p = path.Clean(p)
	if f.onWrite != nil {
		if err := f.onWrite(p, data); err != nil {
			return err
		}
	}
	f.ensureParents(path.Dir(p))
	cp := append([]byte(nil), data...)
	f.files[p] = fakeFile{data: cp, mode: mode}
	f.ino(p)
	return nil
}

func (f *fakeLinuxFS) ensureParents(dir string) {
	dir = path.Clean(dir)
	if dir == "/" || dir == "." {
		return
	}
	if _, ok := f.dirs[dir]; ok {
		return
	}
	f.ensureParents(path.Dir(dir))
	f.dirs[dir] = 0o755
	f.ino(dir)
}

// extractShellScript unwraps LC_ALL=C ... sh -c '<script>' into <script>.
func extractShellScript(cmd string) string {
	idx := strings.Index(cmd, "sh -c ")
	if idx < 0 {
		return cmd
	}
	rest := strings.TrimSpace(cmd[idx+len("sh -c "):])
	return unquoteShellSingle(rest)
}

func unquoteShellSingle(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = s[1 : len(s)-1]
		return strings.ReplaceAll(s, `'\''`, `'`)
	}
	return s
}

var reSingleQuoted = regexp.MustCompile(`'(?:[^']|'\\'')*'`)

func extractQuotedArgs(s string) []string {
	matches := reSingleQuoted.FindAllString(s, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, unquoteShellSingle(m))
	}
	return out
}

func (f *fakeLinuxFS) exec(cmd string) (remote.CommandResult, error) {
	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT") {
		return remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, nil
	}
	script := extractShellScript(cmd)
	if f.onExec != nil {
		if res, handled, err := f.onExec(script); handled {
			return res, err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	// Stage creation from createOwnedStage in systemd.go:
	// mkdir -m 0700 -p ... && touch .../.owner-...
	if strings.Contains(script, ".owner-") && strings.Contains(script, "mkdir") {
		args := extractQuotedArgs(script)
		for _, a := range args {
			if strings.Contains(a, "/.owner-") {
				dir := path.Dir(a)
				f.ensureParents(path.Dir(dir))
				f.dirs[dir] = 0o700
				f.ino(dir)
				f.files[a] = fakeFile{data: nil, mode: 0o600}
				f.ino(a)
			} else if strings.Contains(a, "stackpier-stage-") {
				f.ensureParents(path.Dir(a))
				f.dirs[a] = 0o700
				f.ino(a)
			}
		}
		return remote.CommandResult{}, nil
	}
	if strings.Contains(cmd, "stackpier-stage-") && strings.Contains(cmd, "rm -rf") && !strings.Contains(script, "marker=") {
		for _, a := range extractQuotedArgs(cmd) {
			if strings.Contains(a, "stackpier-stage-") {
				f.removeSubtree(a)
			}
		}
		return remote.CommandResult{}, nil
	}

	trimmed := strings.TrimSpace(script)
	switch {
	case trimmed == "id -u":
		return remote.CommandResult{Stdout: "0\n"}, nil

	case strings.HasPrefix(trimmed, "printf '%s %s\\n' \"$(id -u "):
		return remote.CommandResult{Stdout: "0 0\n"}, nil

	case strings.HasPrefix(trimmed, "docker context inspect --format "):
		return remote.CommandResult{Stdout: "unix:///var/run/docker.sock\n"}, nil
	case strings.HasPrefix(trimmed, "docker info --format "):
		return remote.CommandResult{Stdout: `"fixture"` + "\n"}, nil
	case strings.HasPrefix(trimmed, "docker container ls --all --quiet --no-trunc"), strings.HasPrefix(trimmed, "docker network ls --quiet --filter "), trimmed == "docker volume ls --quiet --filter driver=local":
		return remote.CommandResult{}, nil

	case trimmed == "cat /proc/self/mountinfo":
		return remote.CommandResult{Stdout: "1 1 0:1 / / rw - ext4 /dev/root rw\n"}, nil

	case strings.HasPrefix(trimmed, "df -Pk"):
		return remote.CommandResult{Stdout: "1073741824\n"}, nil

	case strings.HasPrefix(trimmed, "for p in ") && strings.Contains(trimmed, "if [ -L"):
		// checkHost parent symlink check
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "proj=") && strings.Contains(trimmed, "stat -c '%h|%a'"):
		args := extractQuotedArgs(trimmed)
		if len(args) < 2 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		proj, p := path.Clean(args[0]), path.Clean(args[1])
		if _, ok := f.dirs[proj]; !ok {
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		}
		if _, ok := f.dirs[p]; ok {
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		}
		fl, ok := f.files[p]
		if !ok {
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		}
		sum := sha256.Sum256(fl.data)
		return remote.CommandResult{Stdout: fmt.Sprintf("FILE|%o|%s  %s\n", fl.mode&0o777, hex.EncodeToString(sum[:]), p)}, nil

	case strings.HasPrefix(trimmed, "p=") && strings.Contains(trimmed, "echo NONE"):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[0])
		if _, ok := f.dirs[p]; ok {
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		}
		if _, ok := f.files[p]; ok {
			return remote.CommandResult{Stdout: "FILE\n"}, nil
		}
		return remote.CommandResult{Stdout: "NONE\n"}, nil

	case strings.HasPrefix(trimmed, "cat -- "):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[0])
		if fl, ok := f.files[p]; ok {
			return remote.CommandResult{Stdout: string(fl.data)}, nil
		}
		return remote.CommandResult{ExitCode: 1, Stderr: "No such file or directory"}, nil

	case strings.HasPrefix(trimmed, "sha256sum -- "):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[0])
		fl, ok := f.files[p]
		if !ok {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		sum := sha256.Sum256(fl.data)
		return remote.CommandResult{Stdout: fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), p)}, nil

	case strings.HasPrefix(trimmed, "stat -c '%d %i' "):
		args := extractQuotedArgs(trimmed)
		if len(args) < 2 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[1])
		_, isDir := f.dirs[p]
		_, isFile := f.files[p]
		if !isDir && !isFile {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		return remote.CommandResult{Stdout: fmt.Sprintf("1 %d\n", f.ino(p))}, nil

	case strings.HasPrefix(trimmed, "stat -c '%s' "):
		args := extractQuotedArgs(trimmed)
		if len(args) < 2 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[1])
		fl, ok := f.files[p]
		if !ok {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		return remote.CommandResult{Stdout: fmt.Sprintf("%d\n", len(fl.data))}, nil

	case strings.HasPrefix(trimmed, "test -x "):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[0])
		fl, ok := f.files[p]
		if !ok || fl.mode&0o111 == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "stage=") && strings.Contains(trimmed, "marker="):
		// checkStage / discard_stage
		args := extractQuotedArgs(trimmed)
		if len(args) < 2 {
			return remote.CommandResult{ExitCode: 42}, nil
		}
		stage := path.Clean(args[0])
		marker := path.Clean(args[1])
		_, hasStage := f.dirs[stage]
		if !hasStage {
			return remote.CommandResult{}, nil
		}
		if _, hasMarker := f.files[marker]; !hasMarker {
			return remote.CommandResult{ExitCode: 42}, nil
		}
		if strings.Contains(trimmed, `if [ "1" = "1" ]`) {
			f.removeSubtree(stage)
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "dir=") && strings.Contains(trimmed, "printf 'DIR|"):
		// inventory directory scan
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		dir := path.Clean(args[0])
		var lines []string
		for d, mode := range f.dirs {
			if d != dir && path.Dir(d) == dir {
				lines = append(lines, fmt.Sprintf("DIR|%s|%o", path.Base(d), mode))
			}
		}
		for flPath, fl := range f.files {
			if path.Dir(flPath) == dir {
				lines = append(lines, fmt.Sprintf("FILE|%s|%o|1", path.Base(flPath), fl.mode))
			}
		}
		sort.Strings(lines)
		out := ""
		if len(lines) > 0 {
			out = strings.Join(lines, "\n") + "\n"
		}
		return remote.CommandResult{Stdout: out}, nil

	case strings.HasPrefix(trimmed, "dir=") && strings.Contains(trimmed, `basename "$p"`):
		// listDirNames
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		dir := path.Clean(args[0])
		var names []string
		for d := range f.dirs {
			if d != dir && path.Dir(d) == dir {
				names = append(names, path.Base(d))
			}
		}
		for flPath := range f.files {
			if path.Dir(flPath) == dir {
				names = append(names, path.Base(flPath))
			}
		}
		sort.Strings(names)
		out := ""
		if len(names) > 0 {
			out = strings.Join(names, "\n") + "\n"
		}
		return remote.CommandResult{Stdout: out}, nil

	case strings.HasPrefix(trimmed, "mkdir -p -m 0755 -- "):
		// establish: mkdir -p -m 0755 -- parent && mkdir -m 0755 -- root
		args := extractQuotedArgs(trimmed)
		if len(args) < 2 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		parent, root := path.Clean(args[0]), path.Clean(args[1])
		f.ensureParents(parent)
		if _, exists := f.dirs[root]; exists {
			return remote.CommandResult{ExitCode: 1, Stderr: "File exists"}, nil
		}
		f.dirs[root] = 0o755
		f.ino(root)
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "mkdir -m 0700 -- ") && strings.Contains(trimmed, " && mkdir -m 0755 -- "):
		args := extractQuotedArgs(trimmed)
		if len(args) < 2 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		f.dirs[path.Clean(args[0])] = 0o700
		f.ino(path.Clean(args[0]))
		f.dirs[path.Clean(args[1])] = 0o755
		f.ino(path.Clean(args[1]))
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "mkdir -m "):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		mode := uint32(0o755)
		if strings.Contains(trimmed, "0700") {
			mode = 0o700
		}
		p := path.Clean(args[0])
		if _, exists := f.dirs[p]; exists {
			return remote.CommandResult{ExitCode: 1, Stderr: "File exists"}, nil
		}
		f.ensureParents(path.Dir(p))
		f.dirs[p] = mode
		f.ino(p)
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "install -m "):
		// installFromStagedPath
		args := extractQuotedArgs(trimmed)
		if len(args) < 7 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		srcPath := path.Clean(args[0])
		expectedSHA := args[4]
		_, move, ok := strings.Cut(trimmed, "&& mv -Tf -- ")
		moveArgs := extractQuotedArgs(move)
		if !ok || len(moveArgs) < 2 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		dest := path.Clean(moveArgs[1])
		fl, ok := f.files[srcPath]
		if !ok {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		sum := sha256.Sum256(fl.data)
		if hex.EncodeToString(sum[:]) != expectedSHA {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		mode := parseModePrefix(trimmed, "install -m ")
		if strings.Contains(trimmed, "&& rm -f -- ") {
			delete(f.files, srcPath)
		}
		if err := f.putFile(dest, fl.data, mode); err != nil {
			return remote.CommandResult{}, err
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "umask 077 && printf '%s' "):
		// writeFileAtomic base64 fallback
		args := extractQuotedArgs(trimmed)
		if len(args) < 5 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		data, err := base64.StdEncoding.DecodeString(args[0])
		if err != nil {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		dest := path.Clean(args[4])
		mode := parseModeAfter(trimmed, "chmod ")
		if err := f.putFile(dest, data, mode); err != nil {
			return remote.CommandResult{}, err
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "chmod "):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		p := path.Clean(args[0])
		mode := parseModePrefix(trimmed, "chmod ")
		if fl, ok := f.files[p]; ok {
			fl.mode = mode
			f.files[p] = fl
		} else if _, ok := f.dirs[p]; ok {
			f.dirs[p] = mode
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "chown "):
		if strings.Contains(trimmed, " && chmod ") {
			args := extractQuotedArgs(trimmed)
			if len(args) >= 2 {
				p := path.Clean(args[1])
				mode := parseModeAfter(trimmed, " && chmod ")
				if _, ok := f.dirs[p]; ok {
					f.dirs[p] = mode
				}
			}
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "if [ -e ") && strings.Contains(trimmed, "; mv "):
		// restoreWrite move stage -> target
		args := extractQuotedArgs(trimmed)
		if len(args) < 4 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		src, dst := path.Clean(args[2]), path.Clean(args[3])
		if _, ok := f.dirs[dst]; ok {
			return remote.CommandResult{ExitCode: 42}, nil
		}
		if _, ok := f.files[dst]; ok {
			return remote.CommandResult{ExitCode: 42}, nil
		}
		f.moveSubtree(src, dst)
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "rm -rf -- "), strings.HasPrefix(trimmed, "rm -rf --one-file-system -- "):
		args := extractQuotedArgs(trimmed)
		for _, a := range args {
			f.removeSubtree(path.Clean(a))
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "rm -f -- "):
		args := extractQuotedArgs(trimmed)
		for _, a := range args {
			delete(f.files, path.Clean(a))
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "rmdir -- "):
		args := extractQuotedArgs(trimmed)
		for _, a := range args {
			delete(f.dirs, path.Clean(a))
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "systemctl show --all "):
		args := extractQuotedArgs(trimmed)
		if len(args) == 0 {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		name := args[0]
		unitPath := path.Join("/etc/systemd/system", name)
		if _, exists := f.files[unitPath]; !exists {
			return remote.CommandResult{Stdout: fmt.Sprintf("Id=%s\nLoadState=not-found\nActiveState=inactive\nFragmentPath=\nUnitFileState=\nDropInPaths=\nNeedDaemonReload=no\n", name)}, nil
		}
		u := f.units[name]
		if u == nil {
			u = &fakeUnit{active: "inactive"}
			f.units[name] = u
		}
		ufs := "disabled"
		if u.enabled {
			ufs = "enabled"
		}
		return remote.CommandResult{Stdout: fmt.Sprintf("Id=%s\nLoadState=loaded\nActiveState=%s\nFragmentPath=%s\nUnitFileState=%s\nDropInPaths=\nNeedDaemonReload=no\n", name, u.active, unitPath, ufs)}, nil

	case strings.HasPrefix(trimmed, "systemctl show -p NeedDaemonReload"):
		return remote.CommandResult{Stdout: "no\n"}, nil

	case trimmed == "systemctl daemon-reload":
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "systemctl "):
		parts := strings.Fields(trimmed)
		if len(parts) >= 3 {
			action := parts[1]
			args := extractQuotedArgs(trimmed)
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			u := f.units[name]
			if u == nil {
				u = &fakeUnit{active: "inactive"}
				f.units[name] = u
			}
			switch action {
			case "enable":
				u.enabled = true
			case "disable":
				u.enabled = false
			case "start", "restart":
				u.active = "active"
			case "stop":
				u.active = "inactive"
			}
		}
		return remote.CommandResult{}, nil

	case strings.HasPrefix(trimmed, "journalctl "):
		return remote.CommandResult{Stdout: ""}, nil

	case strings.HasPrefix(trimmed, "systemd-analyze calendar "):
		return remote.CommandResult{}, nil
	}

	return remote.CommandResult{ExitCode: 1, Stderr: "unhandled fake command: " + trimmed}, nil
}

func (f *fakeLinuxFS) removeSubtree(root string) {
	prefix := root + "/"
	delete(f.dirs, root)
	delete(f.files, root)
	for d := range f.dirs {
		if strings.HasPrefix(d, prefix) {
			delete(f.dirs, d)
		}
	}
	for fl := range f.files {
		if strings.HasPrefix(fl, prefix) {
			delete(f.files, fl)
		}
	}
}

func (f *fakeLinuxFS) moveSubtree(src, dst string) {
	srcPrefix := src + "/"
	newDirs := map[string]uint32{}
	newFiles := map[string]fakeFile{}
	for d, mode := range f.dirs {
		if d == src {
			newDirs[dst] = mode
			f.inodes[dst] = f.ino(src)
			delete(f.dirs, d)
		} else if strings.HasPrefix(d, srcPrefix) {
			nd := dst + d[len(src):]
			newDirs[nd] = mode
			f.inodes[nd] = f.ino(d)
			delete(f.dirs, d)
		}
	}
	for flPath, fl := range f.files {
		if strings.HasPrefix(flPath, srcPrefix) {
			nf := dst + flPath[len(src):]
			newFiles[nf] = fl
			f.inodes[nf] = f.ino(flPath)
			delete(f.files, flPath)
		}
	}
	for d, mode := range newDirs {
		f.dirs[d] = mode
	}
	for flPath, fl := range newFiles {
		f.files[flPath] = fl
	}
}

func parseModePrefix(s, prefix string) uint32 {
	rest := strings.TrimPrefix(s, prefix)
	tok := strings.Fields(rest)[0]
	v, err := strconv.ParseUint(strings.TrimPrefix(tok, "0"), 8, 32)
	if err != nil {
		return uint32(os.FileMode(0o644))
	}
	return uint32(v)
}

func parseModeAfter(s, marker string) uint32 {
	idx := strings.Index(s, marker)
	if idx < 0 {
		return 0o644
	}
	rest := strings.TrimSpace(s[idx+len(marker):])
	tok := strings.Fields(rest)[0]
	v, err := strconv.ParseUint(strings.TrimPrefix(tok, "0"), 8, 32)
	if err != nil {
		return 0o644
	}
	return uint32(v)
}
