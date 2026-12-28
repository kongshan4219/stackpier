package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/remote"
)

var reTestSingleQuoted = regexp.MustCompile(`'(?:[^']|'\\'')*'`)

func testUnquoteArgs(s string) []string {
	matches := reTestSingleQuoted.FindAllString(s, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		inner := m[1 : len(m)-1]
		out = append(out, strings.ReplaceAll(inner, `'\''`, `'`))
	}
	return out
}

func testExtractScript(cmd string) string {
	idx := strings.Index(cmd, "sh -c ")
	if idx < 0 {
		return cmd
	}
	rest := strings.TrimSpace(cmd[idx+len("sh -c "):])
	if len(rest) >= 2 && rest[0] == '\'' && rest[len(rest)-1] == '\'' {
		return strings.ReplaceAll(rest[1:len(rest)-1], `'\''`, `'`)
	}
	return rest
}

// composeTestHost intentionally implements ONLY remote.Executor and remote.Uploader
// (NOT remote.DuplexExecutor) to guarantee the pure-Go Compose driver never touches
// DuplexExecutor or Python.
type composeTestHost struct {
	files        map[string][]byte
	fileModes    map[string]uint32
	fileLinks    map[string]int
	dirs         map[string]uint32
	dirUID       map[string]int
	symlinks     map[string]bool
	cmds         []string
	dockerCmds   [][]string
	uidOut       string
	uidErr       string
	uidExit      int
	composeVer   string
	composeExit  int
	composeErr   string
	psOutput     string
	psExit       int
	logsOutput   string
	actionExit   int
	actionStderr string
	onDocker     func(args []string) (remote.CommandResult, bool)
	removalProbe func(script string) (remote.CommandResult, bool)
	mountinfo    string
}

func newComposeTestHost() *composeTestHost {
	return &composeTestHost{
		files:     map[string][]byte{},
		fileModes: map[string]uint32{},
		fileLinks: map[string]int{},
		dirs: map[string]uint32{
			"/":                        0o755,
			"/opt":                     0o755,
			"/opt/stackpier":           0o755,
			"/opt/stackpier/workloads": 0o755,
			"/tmp":                     0o755,
		},
		dirUID:     map[string]int{},
		symlinks:   map[string]bool{},
		uidOut:     "0\n",
		composeVer: "2.29.1\n",
		psOutput:   "[]\n",
		mountinfo:  "1 1 0:1 / / rw - ext4 /dev/root rw\n",
	}
}

func (h *composeTestHost) ensureParents(dir string) {
	dir = path.Clean(dir)
	if dir == "/" || dir == "." {
		return
	}
	if _, ok := h.dirs[dir]; ok {
		return
	}
	h.ensureParents(path.Dir(dir))
	h.dirs[dir] = 0o755
}

func (h *composeTestHost) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "", nil
}

func (h *composeTestHost) Upload(_ context.Context, _ remote.Target, remotePath string, src io.Reader) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	p := path.Clean(remotePath)
	h.ensureParents(path.Dir(p))
	h.files[p] = data
	return nil
}

func (h *composeTestHost) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	h.cmds = append(h.cmds, cmd)
	script := strings.TrimSpace(testExtractScript(cmd))

	if h.removalProbe != nil {
		if result, ok := h.removalProbe(script); ok {
			return result, nil
		}
	}
	if script == "cat /proc/self/mountinfo" {
		return remote.CommandResult{Stdout: h.mountinfo}, nil
	}
	if script == removalLocalContext {
		return remote.CommandResult{Stdout: "unix:///var/run/docker.sock\n"}, nil
	}
	if script == removalEngineID {
		return remote.CommandResult{Stdout: `"fixture"` + "\n"}, nil
	}
	if strings.HasPrefix(script, removalContainers) || strings.HasPrefix(script, "docker network ls --quiet --filter ") || script == removalVolumes {
		return remote.CommandResult{}, nil
	}
	if script == "id -u" {
		return remote.CommandResult{Stdout: h.uidOut, Stderr: h.uidErr, ExitCode: h.uidExit}, nil
	}
	if script == "docker compose version --short" {
		return remote.CommandResult{Stdout: h.composeVer, Stderr: h.composeErr, ExitCode: h.composeExit}, nil
	}
	if strings.HasPrefix(script, "docker compose ") {
		args := testUnquoteArgs(strings.TrimPrefix(script, "docker compose "))
		h.dockerCmds = append(h.dockerCmds, args)
		if h.onDocker != nil {
			if res, ok := h.onDocker(args); ok {
				return res, nil
			}
		}
		for _, a := range args {
			if a == "ps" {
				return remote.CommandResult{Stdout: h.psOutput, ExitCode: h.psExit}, nil
			}
			if a == "logs" {
				return remote.CommandResult{Stdout: h.logsOutput, Stderr: h.actionStderr, ExitCode: h.actionExit}, nil
			}
		}
		return remote.CommandResult{Stderr: h.actionStderr, ExitCode: h.actionExit}, nil
	}
	if strings.HasPrefix(script, "for p in ") && strings.Contains(script, "SYMLINK|") {
		var out strings.Builder
		for _, p := range testUnquoteArgs(script) {
			if h.symlinks[p] {
				fmt.Fprintf(&out, "SYMLINK|%s\n", p)
				break
			}
			if _, ok := h.dirs[p]; ok {
				fmt.Fprintf(&out, "DIR|%s|%d|%o\n", p, h.dirUID[p], h.dirs[p])
				continue
			}
			if _, ok := h.files[p]; ok {
				fmt.Fprintf(&out, "NOTDIR|%s\n", p)
				break
			}
			fmt.Fprintf(&out, "ABSENT|%s\n", p)
		}
		return remote.CommandResult{Stdout: out.String()}, nil
	}
	if strings.HasPrefix(script, "proj=") && strings.Contains(script, "stat -c '%h|%a'") {
		args := testUnquoteArgs(script)
		proj := path.Clean(args[0])
		p := path.Clean(args[1])
		switch {
		case h.symlinks[proj]:
			return remote.CommandResult{Stdout: "LINK\n"}, nil
		case h.dirs[proj] == 0:
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		case h.symlinks[p]:
			return remote.CommandResult{Stdout: "LINK\n"}, nil
		case h.dirs[p] != 0:
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		case h.files[p] == nil:
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		case h.fileLinks[p] > 1:
			return remote.CommandResult{Stdout: "OTHER\n"}, nil
		default:
			mode := uint32(0o644)
			if m, ok := h.fileModes[p]; ok {
				mode = m
			}
			return remote.CommandResult{Stdout: fmt.Sprintf("FILE|%o|%s  %s\n", mode&0o777, sha256Hex(h.files[p]), p)}, nil
		}
	}
	if strings.Contains(script, "if [ -L \"$p\" ]; then echo LINK;") {
		args := testUnquoteArgs(script)
		p := path.Clean(args[0])
		switch {
		case h.symlinks[p]:
			return remote.CommandResult{Stdout: "LINK\n"}, nil
		case h.dirs[p] != 0:
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		case h.files[p] != nil:
			return remote.CommandResult{Stdout: "FILE\n"}, nil
		default:
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		}
	}
	if strings.HasPrefix(script, "sha256sum -- ") {
		args := testUnquoteArgs(script)
		data, ok := h.files[path.Clean(args[0])]
		if !ok {
			return remote.CommandResult{ExitCode: 1, Stderr: "no such file"}, nil
		}
		return remote.CommandResult{Stdout: sha256Hex(data) + "  " + args[0] + "\n"}, nil
	}
	if strings.HasPrefix(script, "cat -- ") {
		args := testUnquoteArgs(script)
		data, ok := h.files[path.Clean(args[0])]
		if !ok {
			return remote.CommandResult{ExitCode: 1, Stderr: "no such file"}, nil
		}
		return remote.CommandResult{Stdout: string(data)}, nil
	}
	if strings.HasPrefix(script, "mkdir -p -m ") {
		args := testUnquoteArgs(script)
		parent, root := path.Clean(args[0]), path.Clean(args[1])
		if h.dirs[root] != 0 {
			return remote.CommandResult{ExitCode: 1, Stderr: "File exists"}, nil
		}
		h.ensureParents(parent)
		h.dirs[root] = 0o755
		return remote.CommandResult{}, nil
	}
	if strings.HasPrefix(script, "mkdir -m ") && strings.Contains(script, "&& mkdir -m ") {
		for _, p := range testUnquoteArgs(script) {
			h.ensureParents(path.Dir(p))
			h.dirs[path.Clean(p)] = 0o755
		}
		return remote.CommandResult{}, nil
	}
	if strings.HasPrefix(script, "mkdir -m ") {
		args := testUnquoteArgs(script)
		p := path.Clean(args[0])
		h.ensureParents(path.Dir(p))
		h.dirs[p] = 0o755
		return remote.CommandResult{}, nil
	}
	if strings.HasPrefix(script, "install -m ") {
		clean := strings.ReplaceAll(script, `awk '{print $1}'`, "awk")
		args := testUnquoteArgs(clean)
		src, destTmp, expectedSHA := path.Clean(args[0]), path.Clean(args[1]), args[3]
		var dest string
		if strings.Contains(clean, "rm -f -- "+ShellQuote(src)+" && mv") {
			dest = path.Clean(args[6])
		} else {
			dest = path.Clean(args[5])
		}
		data, ok := h.files[src]
		if !ok || sha256Hex(data) != expectedSHA {
			delete(h.files, destTmp)
			return remote.CommandResult{ExitCode: 1, Stderr: "mismatch"}, nil
		}
		h.ensureParents(path.Dir(dest))
		h.files[dest] = append([]byte(nil), data...)
		mode := uint32(0o644)
		if fields := strings.Fields(script); len(fields) >= 3 {
			if m, err := strconv.ParseUint(fields[2], 8, 32); err == nil {
				mode = uint32(m & 0o777)
			}
		}
		h.fileModes[dest] = mode
		delete(h.files, destTmp)
		delete(h.fileModes, destTmp)
		if strings.Contains(clean, "rm -f -- "+ShellQuote(src)+" && ") {
			delete(h.files, src)
			delete(h.fileModes, src)
		}
		return remote.CommandResult{}, nil
	}
	if strings.HasPrefix(script, "rm -f -- ") {
		args := testUnquoteArgs(script)
		p := path.Clean(args[0])
		delete(h.files, p)
		delete(h.fileModes, p)
		delete(h.fileLinks, p)
		return remote.CommandResult{}, nil
	}
	if strings.HasPrefix(script, "rmdir -- ") {
		args := testUnquoteArgs(script)
		p := path.Clean(args[0])
		prefix := p + "/"
		for f := range h.files {
			if strings.HasPrefix(f, prefix) {
				return remote.CommandResult{}, nil // keep non-empty dir
			}
		}
		delete(h.dirs, p)
		return remote.CommandResult{}, nil
	}
	if strings.HasPrefix(script, "rm -rf -- ") || strings.HasPrefix(script, "rm -rf --one-file-system -- ") {
		args := testUnquoteArgs(script)
		p := path.Clean(args[0])
		prefix := p + "/"
		for f := range h.files {
			if f == p || strings.HasPrefix(f, prefix) {
				delete(h.files, f)
				delete(h.fileModes, f)
				delete(h.fileLinks, f)
			}
		}
		for d := range h.dirs {
			if d == p || strings.HasPrefix(d, prefix) {
				delete(h.dirs, d)
			}
		}
		return remote.CommandResult{}, nil
	}
	if strings.Contains(script, "marker=") && strings.Contains(script, "smode=") {
		return remote.CommandResult{}, nil
	}
	return remote.CommandResult{ExitCode: 1, Stderr: "unexpected script: " + script}, nil
}

func composeTestFixture() (*DockerComposeDriver, *composeTestHost, WorkloadRef, ProjectIdentity) {
	host := newComposeTestHost()
	drv := NewDockerComposeDriver(host, host)
	ref := WorkloadRef{
		Target:      remote.Target{ServerID: "srv-1", Host: "127.0.0.1", Port: 22, Username: "root"},
		ManagedRoot: "/opt/stackpier",
		Slug:        "demo",
		WorkloadDir: "/opt/stackpier/workloads/demo",
	}
	ident := ProjectIdentity{
		Server:     "srv-1",
		ID:         "wl-1",
		Slug:       "demo",
		Type:       "docker_compose",
		TemplateID: "tpl-1",
	}
	return drv, host, ref, ident
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestComposeGoLifecycleAndNoOverlay(t *testing.T) {
	drv, host, ref, ident := composeTestFixture()
	ctx := context.Background()

	// 1. Inspect absent project.
	site, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect absent failed: %v", err)
	}
	if site.Exists || site.Unit != "absent" {
		t.Fatalf("unexpected absent site: %+v", site)
	}

	// 2. Stage and sync v1.
	stage := "/tmp/stackpier-stage-t1"
	host.dirs[stage] = 0o700
	composeBytes := []byte("services:\n  api:\n    image: example:v1\n")
	oldExtra := []byte("old-config")
	composeSHA, oldSHA := sha256Hex(composeBytes), sha256Hex(oldExtra)
	_ = host.Upload(ctx, ref.Target, path.Join(stage, composeSHA), bytes.NewReader(composeBytes))
	_ = host.Upload(ctx, ref.Target, path.Join(stage, oldSHA), bytes.NewReader(oldExtra))

	entriesV1 := []artifact.Entry{
		{Path: "compose.yaml", Type: "file", SHA: composeSHA, Mode: 0o644},
		{Path: "old.conf", Type: "file", SHA: oldSHA, Mode: 0o644},
	}
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "sync",
		Identity: ident,
		Stage:    stage,
		Manifest: &RemoteVersion{ID: ident.ID, Task: "t1", TemplateID: ident.TemplateID, Version: 1, Entries: entriesV1},
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("sync v1 failed: %v", err)
	}
	if !site.Exists || site.Manifest == nil || site.Manifest.Version != 1 {
		t.Fatalf("unexpected synced site: %+v", site)
	}
	// Simulate independent runtime data created by container.
	host.files["/opt/stackpier/workloads/demo/project/data/app.db"] = []byte("keep-me")
	host.ensureParents("/opt/stackpier/workloads/demo/project/data")

	// 3. Sync v2 removes old.conf while preserving independent data/.
	entriesV2 := []artifact.Entry{
		{Path: "compose.yaml", Type: "file", SHA: composeSHA, Mode: 0o644},
	}
	_, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "sync",
		Identity: ident,
		Stage:    stage,
		Manifest: &RemoteVersion{ID: ident.ID, Task: "t2", TemplateID: ident.TemplateID, Version: 2, Entries: entriesV2},
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("sync v2 failed: %v", err)
	}
	if _, exists := host.files["/opt/stackpier/workloads/demo/project/old.conf"]; exists {
		t.Fatal("obsolete managed file old.conf was not removed")
	}
	if string(host.files["/opt/stackpier/workloads/demo/project/data/app.db"]) != "keep-me" {
		t.Fatal("independent runtime data was touched during sync")
	}

	// 4. Publish running: direct `docker compose ... up -d --build --remove-orphans --wait --wait-timeout 45`
	// with NO labels.json and NO $$.
	host.psOutput = `[{"ID":"c1","Name":"demo-api-1","Service":"api","Image":"example:v1","State":"running","Health":"","ExitCode":0,"Labels":""},{"ID":"oneoff","Name":"demo-run","Service":"api","Image":"example:v1","State":"exited","ExitCode":0,"Labels":"com.docker.compose.oneoff=True"}]`
	host.dockerCmds = nil
	rel := &Release{ID: ident.ID, Task: "t2", Version: 2, Revision: 1, At: "2026-12-23T15:00:00+08:00"}
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "publish",
		Identity: ident,
		Env:      "TOKEN='secret'\n",
		Desired:  "running",
		Release:  rel,
		Compose:  &ComposeCommand{File: "compose.yaml", Wait: 45},
	})
	if err != nil {
		t.Fatalf("publish running failed: %v", err)
	}
	if site.Unit != "running" || len(site.Compose.Proof.IDs) != 1 || site.Compose.Proof.IDs[0] != "c1" {
		t.Fatalf("unexpected running site: %+v", site)
	}
	if site.Compose.Services[0].Containers[0].Health == nil || *site.Compose.Services[0].Containers[0].Health != "none" {
		t.Fatalf("expected running container without healthcheck to report 'none': %+v", site.Compose.Services)
	}
	var sawUp bool
	for _, args := range host.dockerCmds {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "labels.json") || strings.Contains(joined, "$$") {
			t.Fatalf("forbidden overlay/escaping in compose args: %v", args)
		}
		if hasArg(args, "up") {
			sawUp = true
			for _, want := range []string{"-p", "stackpier-demo", "-f", "/opt/stackpier/workloads/demo/project/compose.yaml", "-d", "--build", "--remove-orphans", "--wait", "--wait-timeout", "45"} {
				if !hasArg(args, want) {
					t.Fatalf("missing arg %q in %v", want, args)
				}
			}
		}
	}
	if !sawUp {
		t.Fatal("expected docker compose up command")
	}

	// 5. Publish stopped: stops running project first, then up --no-start --build --remove-orphans.
	host.dockerCmds = nil
	host.onDocker = func(args []string) (remote.CommandResult, bool) {
		if hasArg(args, "ps") {
			return remote.CommandResult{Stdout: `{"ID":"c1","Name":"demo-api-1","Service":"api","State":"running","ExitCode":0}` + "\n"}, true
		}
		return remote.CommandResult{}, false
	}
	_, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "publish",
		Identity: ident,
		Env:      "TOKEN='secret'\n",
		Desired:  "stopped",
		Release:  rel,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("publish stopped failed: %v", err)
	}
	var sawStop, sawNoStart bool
	for _, args := range host.dockerCmds {
		if hasArg(args, "stop") {
			sawStop = true
		}
		if hasArg(args, "up") && hasArg(args, "--no-start") && hasArg(args, "--build") {
			sawNoStart = true
		}
	}
	if !sawStop || !sawNoStart {
		t.Fatalf("expected stop then up --no-start, got cmds: %v", host.dockerCmds)
	}
	host.onDocker = nil

	// 6. Control start / restart / stop + NDJSON ps state aggregation.
	for _, tc := range []struct {
		op, ps, wantState string
	}{
		{"start", `{"ID":"c1","Name":"demo-api-1","Service":"api","State":"running","Health":"healthy","ExitCode":0}`, "running"},
		{"restart", `{"ID":"c1","Name":"demo-api-1","Service":"api","State":"restarting","ExitCode":0}`, "failed"},
		{"stop", `{"ID":"c1","Name":"demo-api-1","Service":"api","State":"exited","ExitCode":0}`, "stopped"},
	} {
		host.psOutput = tc.ps + "\n"
		s, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       tc.op,
			Identity: ident,
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err != nil {
			t.Fatalf("%s failed: %v", tc.op, err)
		}
		if s.Unit != tc.wantState {
			t.Fatalf("%s state = %q, want %q", tc.op, s.Unit, tc.wantState)
		}
	}

	// 7. Logs: full, filtered, invalid service, and 512 KiB tail truncation.
	host.psOutput = `[{"ID":"c1","Name":"demo-api-1","Service":"api","State":"running"}]`
	host.logsOutput = strings.Repeat("a", composeLogsMaxBytes) + "TAIL"
	ls, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "logs",
		Identity: ident,
		Lines:    100,
		Compose:  &ComposeCommand{File: "compose.yaml", Filter: "api"},
	})
	if err != nil {
		t.Fatalf("logs failed: %v", err)
	}
	if len(ls.Logs) != composeLogsMaxBytes || !strings.HasSuffix(ls.Logs, "TAIL") {
		t.Fatalf("unexpected truncated logs len=%d suffix=%q", len(ls.Logs), ls.Logs[len(ls.Logs)-4:])
	}
	if _, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "logs",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml", Filter: "unknown"},
	}); err == nil {
		t.Fatal("expected unknown service logs to fail")
	}

	// 8. Remove keep_data: no -v, preserves identity.json and runtime data/.
	host.dockerCmds = nil
	host.psOutput = "[]\n"
	kept, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "remove",
		Mode:     "keep_data",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("remove keep_data failed: %v", err)
	}
	if !kept.Exists {
		t.Fatal("keep_data must keep managed dir and identity.json")
	}
	for _, args := range host.dockerCmds {
		if hasArg(args, "down") && hasArg(args, "-v") {
			t.Fatalf("keep_data must not pass -v: %v", args)
		}
	}
	if _, ok := host.files["/opt/stackpier/workloads/demo/state/identity.json"]; !ok {
		t.Fatal("keep_data deleted identity.json")
	}
	if _, ok := host.files["/opt/stackpier/workloads/demo/project/data/app.db"]; !ok {
		t.Fatal("keep_data deleted independent runtime data")
	}

	// 9. Remove full: preserves all Docker volumes, deletes workload dir.
	host.dockerCmds = nil
	gone, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "remove",
		Mode:     "full",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("remove full failed: %v", err)
	}
	if gone.Exists {
		t.Fatal("full remove must delete workload dir")
	}
	var sawDown bool
	for _, args := range host.dockerCmds {
		if hasArg(args, "down") {
			if hasArg(args, "-v") || hasArg(args, "--volumes") {
				t.Fatalf("full remove must preserve Docker volumes: %v", args)
			}
			sawDown = true
		}
	}
	if !sawDown {
		t.Fatalf("full remove must call down: %v", host.dockerCmds)
	}
	if len(host.files) > 2 {
		for p := range host.files {
			if strings.HasPrefix(p, "/opt/stackpier/workloads/demo") {
				t.Fatalf("full remove left file behind: %s", p)
			}
		}
	}
}

func TestComposeGoDualIdentityAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("non-root sudo prefix", func(t *testing.T) {
		drv, host, ref, ident := composeTestFixture()
		ref.Target.Username = "ops"
		ref.Target.UseSudo = true
		_, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "inspect",
			Identity: ident,
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err == nil || len(host.cmds) != 0 {
			t.Fatalf("ordinary SSH login was not rejected before remote execution: %v", err)
		}
	})

	t.Run("root no sudo", func(t *testing.T) {
		drv, host, ref, ident := composeTestFixture()
		_, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "inspect",
			Identity: ident,
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err != nil {
			t.Fatalf("root inspect failed: %v", err)
		}
		for _, cmd := range host.cmds {
			if strings.Contains(cmd, "sudo -n") {
				t.Fatalf("root command must not use sudo: %s", cmd)
			}
		}
	})

	for _, tc := range []struct {
		name       string
		setup      func(*composeTestHost)
		wantStatus int
		wantCode   string
	}{
		{
			name:       "sudo password required",
			setup:      func(h *composeTestHost) { h.uidExit = 1; h.uidErr = "sudo: a password is required" },
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apperr.CodeRemotePermissionDenied,
		},
		{
			name: "docker socket permission denied",
			setup: func(h *composeTestHost) {
				h.composeExit = 1
				h.composeErr = "permission denied while trying to connect to the docker daemon socket"
			},
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apperr.CodeRemotePermissionDenied,
		},
		{
			name:       "docker unavailable",
			setup:      func(h *composeTestHost) { h.composeExit = 127; h.composeErr = "docker: command not found" },
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apperr.CodeDockerUnavailable,
		},
		{
			name:       "compose v1 rejected",
			setup:      func(h *composeTestHost) { h.composeVer = "1.29.2\n" },
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   apperr.CodeDockerUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drv, host, ref, ident := composeTestFixture()
			tc.setup(host)
			_, err := drv.Project(ctx, ref, ProjectCommand{
				Op:       "inspect",
				Identity: ident,
				Compose:  &ComposeCommand{File: "compose.yaml"},
			})
			var ae *apperr.AppError
			if !errors.As(err, &ae) || ae.Status != tc.wantStatus || ae.Code != tc.wantCode {
				t.Fatalf("got err=%v, want status=%d code=%s", err, tc.wantStatus, tc.wantCode)
			}
		})
	}
}

func TestComposeGoPathSafetyAndRestoreReceipt(t *testing.T) {
	ctx := context.Background()

	t.Run("reject traversal in compose file and entries", func(t *testing.T) {
		drv, host, ref, ident := composeTestFixture()
		host.dirs["/opt/stackpier/workloads/demo/state"] = 0o700
		host.dirs["/opt/stackpier/workloads/demo/project"] = 0o755
		idBytes, _ := json.Marshal(ident)
		host.files["/opt/stackpier/workloads/demo/state/identity.json"] = idBytes

		if _, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "sync",
			Identity: ident,
			Manifest: &RemoteVersion{ID: ident.ID, Task: "t1", TemplateID: ident.TemplateID, Version: 1, Entries: []artifact.Entry{{Path: "../escape", Type: "file", SHA: sha256Hex([]byte("x"))}}},
			Compose:  &ComposeCommand{File: "compose.yaml"},
		}); err == nil {
			t.Fatal("expected traversal entry to be rejected")
		}

		if _, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "publish",
			Identity: ident,
			Desired:  "running",
			Release:  &Release{ID: ident.ID, Task: "t1", Version: 1, Revision: 1},
			Compose:  &ComposeCommand{File: "../../etc/compose.yaml"},
		}); err == nil {
			t.Fatal("expected traversal compose_file to be rejected")
		}
	})

	t.Run("reject symlink and writable ancestor", func(t *testing.T) {
		drv, host, ref, ident := composeTestFixture()
		host.symlinks["/opt/stackpier/workloads/demo"] = true
		if _, err := drv.Project(ctx, ref, ProjectCommand{Op: "inspect", Identity: ident, Compose: &ComposeCommand{File: "compose.yaml"}}); err == nil {
			t.Fatal("expected symlink workload dir to be rejected")
		}
		delete(host.symlinks, "/opt/stackpier/workloads/demo")
		host.dirs["/opt/stackpier"] = 0o777
		if _, err := drv.Project(ctx, ref, ProjectCommand{Op: "inspect", Identity: ident, Compose: &ComposeCommand{File: "compose.yaml"}}); err == nil {
			t.Fatal("expected group/other writable ancestor to be rejected")
		}
	})

	t.Run("M7 restore receipt transitions", func(t *testing.T) {
		drv, host, ref, ident := composeTestFixture()
		stage := "/tmp/stackpier-stage-r1"
		host.dirs[stage] = 0o700
		composeBytes := []byte("services:\n  api:\n    image: example:v1\n")
		composeSHA := sha256Hex(composeBytes)
		_ = host.Upload(ctx, ref.Target, path.Join(stage, composeSHA), bytes.NewReader(composeBytes))

		_, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "sync",
			Identity: ident,
			Stage:    stage,
			Manifest: &RemoteVersion{ID: ident.ID, Task: "tr1", TemplateID: ident.TemplateID, Version: 1, Entries: []artifact.Entry{{Path: "compose.yaml", Type: "file", SHA: composeSHA, Mode: 0o644}}},
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err != nil {
			t.Fatalf("sync failed: %v", err)
		}

		binding := RestoreBinding{ID: "11111111-1111-1111-1111-111111111111", BackupID: "bk-1", Version: 1, Revision: 1, Task: "tr1", ManifestDigest: strings.Repeat("a", 64), RestoreMode: "script"}
		receiptBytes, _ := json.Marshal(RestoreReceipt{RestoreBinding: binding, Identity: ident, Phase: "restored"})
		host.files["/opt/stackpier/workloads/demo/state/restore.json"] = receiptBytes

		host.psOutput = `[{"ID":"c1","Name":"demo-api-1","Service":"api","State":"exited","ExitCode":0}]`
		pub, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "publish",
			Identity: ident,
			Env:      "",
			Desired:  "stopped",
			Release:  &Release{ID: ident.ID, Task: "tr1", Version: 1, Revision: 1},
			Restore:  &RestoreCommand{RestoreBinding: binding},
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err != nil {
			t.Fatalf("restore publish failed: %v", err)
		}
		if pub.Restore == nil || pub.Restore.Phase != "consumed" || !pub.Restore.AwaitingStart {
			t.Fatalf("unexpected restore receipt after stopped publish: %+v", pub.Restore)
		}

		host.psOutput = `[{"ID":"c1","Name":"demo-api-1","Service":"api","State":"running","ExitCode":0}]`
		started, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "start",
			Identity: ident,
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err != nil {
			t.Fatalf("restore start failed: %v", err)
		}
		if started.Restore == nil || started.Restore.AwaitingStart {
			t.Fatalf("expected AwaitingStart cleared after start: %+v", started.Restore)
		}

		// restore_reconcile finishes publish_intent when release matches and state is running.
		intentBytes, _ := json.Marshal(RestoreReceipt{RestoreBinding: binding, Identity: ident, Phase: "publish_intent"})
		host.files["/opt/stackpier/workloads/demo/state/restore.json"] = intentBytes
		reconciled, err := drv.Project(ctx, ref, ProjectCommand{
			Op:       "restore_reconcile",
			Identity: ident,
			Compose:  &ComposeCommand{File: "compose.yaml"},
		})
		if err != nil {
			t.Fatalf("restore_reconcile failed: %v", err)
		}
		if reconciled.Restore == nil || reconciled.Restore.Phase != "consumed" {
			t.Fatalf("expected publish_intent reconciled to consumed: %+v", reconciled.Restore)
		}
	})
}

func TestComposeGoInspectBackupScriptEntries(t *testing.T) {
	drv, host, ref, ident := composeTestFixture()
	ctx := context.Background()

	stage := "/tmp/stackpier-stage-bk1"
	host.dirs[stage] = 0o700
	composeBytes := []byte("services:\n  api:\n    image: example:v1\n")
	backupBytes := []byte("#!/bin/sh\necho ok > \"$STACKPIER_BACKUP_DIR/data.txt\"\n")
	composeSHA, backupSHA := sha256Hex(composeBytes), sha256Hex(backupBytes)
	_ = host.Upload(ctx, ref.Target, path.Join(stage, composeSHA), bytes.NewReader(composeBytes))
	_ = host.Upload(ctx, ref.Target, path.Join(stage, backupSHA), bytes.NewReader(backupBytes))

	_, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "sync",
		Identity: ident,
		Stage:    stage,
		Manifest: &RemoteVersion{
			ID: ident.ID, Task: "t1", TemplateID: ident.TemplateID, Version: 1,
			Entries: []artifact.Entry{
				{Path: "compose.yaml", Type: "file", SHA: composeSHA, Mode: 0o644},
				{Path: backupScriptFilename, Type: "file", SHA: backupSHA, Mode: 0o755},
			},
		},
		Compose: &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("sync failed: %v", err)
	}

	projectDir := "/opt/stackpier/workloads/demo/project"
	backupPath := path.Join(projectDir, backupScriptFilename)

	// 1. Normal file under root.
	site, err := drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect normal file failed: %v", err)
	}
	if len(site.Entries) != 1 {
		t.Fatalf("got %d entries, want 1: %+v", len(site.Entries), site.Entries)
	}
	got := site.Entries[0]
	want := artifact.Entry{Path: backupScriptFilename, Type: "file", Mode: 0o755, SHA: backupSHA}
	if got != want {
		t.Fatalf("got entry %+v, want %+v", got, want)
	}

	// 2. A non-root SSH login must not expose the managed backup script.
	host.cmds = nil
	legacy := ref
	legacy.Target.Username = "ops"
	legacy.Target.UseSudo = true
	if _, err := drv.Project(ctx, legacy, ProjectCommand{Op: "inspect", Identity: ident, Compose: &ComposeCommand{File: "compose.yaml"}}); err == nil || len(host.cmds) != 0 {
		t.Fatal("non-root inspect accepted")
	}

	// 3. Over-permissive mode (0664): inspect succeeds and surfaces mode so M7 rejects with method_changed.
	host.fileModes[backupPath] = 0o664
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect writable backup.sh failed: %v", err)
	}
	if len(site.Entries) != 1 || site.Entries[0].Type != "file" || site.Entries[0].Mode != 0o664 || site.Entries[0].SHA != backupSHA {
		t.Fatalf("unexpected writable entry: %+v", site.Entries)
	}
	if site.Entries[0].Mode&0o022 == 0 {
		t.Fatalf("expected group/other writable bit set: %o", site.Entries[0].Mode)
	}
	host.fileModes[backupPath] = 0o755

	// 4. Symlinked backup.sh.
	host.symlinks[backupPath] = true
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect symlink backup.sh failed: %v", err)
	}
	if len(site.Entries) != 1 || site.Entries[0].Type != "symlink" || site.Entries[0].SHA != "" {
		t.Fatalf("unexpected symlink entry: %+v", site.Entries)
	}
	delete(host.symlinks, backupPath)

	// 5. Symlinked project directory.
	host.symlinks[projectDir] = true
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect symlink project dir failed: %v", err)
	}
	if len(site.Entries) != 1 || site.Entries[0].Type != "symlink" || site.Entries[0].SHA != "" {
		t.Fatalf("unexpected symlink project dir entry: %+v", site.Entries)
	}
	delete(host.symlinks, projectDir)

	// 6. Hardlinked backup.sh (nlink > 1).
	host.fileLinks[backupPath] = 2
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect hardlinked backup.sh failed: %v", err)
	}
	if len(site.Entries) != 1 || site.Entries[0].Type != "other" {
		t.Fatalf("unexpected hardlink entry: %+v", site.Entries)
	}
	delete(host.fileLinks, backupPath)

	// 7. Directory at backup.sh path.
	origBackup := host.files[backupPath]
	delete(host.files, backupPath)
	host.dirs[backupPath] = 0o755
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect directory backup.sh failed: %v", err)
	}
	if len(site.Entries) != 1 || site.Entries[0].Type != "directory" {
		t.Fatalf("unexpected directory entry: %+v", site.Entries)
	}
	delete(host.dirs, backupPath)

	// 8. Missing backup.sh.
	site, err = drv.Project(ctx, ref, ProjectCommand{
		Op:       "inspect",
		Identity: ident,
		Compose:  &ComposeCommand{File: "compose.yaml"},
	})
	if err != nil {
		t.Fatalf("inspect missing backup.sh failed: %v", err)
	}
	if len(site.Entries) != 0 {
		t.Fatalf("expected empty entries for missing backup.sh, got %+v", site.Entries)
	}
	host.files[backupPath] = origBackup
}

func TestComposeGoFullRemovalRefusesMountedOrReferencedDirectory(t *testing.T) {
	root := "/opt/stackpier/workloads/demo"
	for _, tc := range []struct {
		name, table, reason string
		probe               func(string) (remote.CommandResult, bool)
	}{
		{name: "root mount", table: "2 1 0:1 /external " + root + " rw - ext4 /dev/root rw\n", reason: "mount_boundary"},
		{name: "nested bind", table: "2 1 0:1 /external " + root + "/data rw - ext4 /dev/root rw\n", reason: "mount_boundary"},
		{name: "malformed mount table", table: "malformed\n", reason: "mount_check_failed"},
		{name: "container bind", reason: "directory_referenced", probe: func(cmd string) (remote.CommandResult, bool) {
			if cmd == "docker container ls --all --quiet --no-trunc" {
				return remote.CommandResult{Stdout: strings.Repeat("a", 64) + "\n"}, true
			}
			if strings.HasPrefix(cmd, "docker container inspect --format ") {
				return remote.CommandResult{Stdout: `[{"Type":"bind","Source":"` + root + `/data"}]` + "\n"}, true
			}
			return remote.CommandResult{}, false
		}},
		{name: "volume device", reason: "directory_referenced", probe: func(cmd string) (remote.CommandResult, bool) {
			if cmd == "docker volume ls --quiet --filter driver=local" {
				return remote.CommandResult{Stdout: "shared\n"}, true
			}
			if strings.HasPrefix(cmd, "docker volume inspect --format ") {
				return remote.CommandResult{Stdout: `{"Name":"shared","Driver":"local","Mountpoint":"/var/lib/docker/volumes/shared/_data","Options":{"device":"` + root + `/data","o":"bind","type":"none"}}` + "\n"}, true
			}
			return remote.CommandResult{}, false
		}},
		{name: "inventory refused", reason: "directory_references_unconfirmed", probe: func(cmd string) (remote.CommandResult, bool) {
			if cmd == "docker container ls --all --quiet --no-trunc" {
				return remote.CommandResult{ExitCode: 1}, true
			}
			return remote.CommandResult{}, false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drv, h, ref, id := composeTestFixture()
			h.ensureParents(root + "/state")
			b, _ := json.Marshal(id)
			h.files[root+"/state/identity.json"] = b
			h.ensureParents(root + "/data")
			h.files[root+"/data/business"] = []byte("protected")
			h.mountinfo += tc.table
			h.removalProbe = tc.probe
			site, err := drv.Project(t.Context(), ref, ProjectCommand{Op: "remove", Mode: "full", Identity: id, Compose: &ComposeCommand{File: "compose.yaml"}})
			if err == nil || site.Error != tc.reason {
				t.Fatalf("expected %s, got %+v %v", tc.reason, site, err)
			}
			if string(h.files[root+"/data/business"]) != "protected" {
				t.Fatal("business data was removed")
			}
			for _, cmd := range h.cmds {
				if strings.Contains(testExtractScript(cmd), "rm -rf") {
					t.Fatal("destructive command issued despite refusal")
				}
			}
		})
	}
}

func TestComposeGoRemoveRefusesAutoRemoveAndLateMount(t *testing.T) {
	for _, mode := range []string{"keep_data", "full"} {
		t.Run(mode+"/auto_remove", func(t *testing.T) {
			drv, h, ref, id := composeTestFixture()
			root := ref.WorkloadDir
			h.ensureParents(root + "/state")
			b, _ := json.Marshal(id)
			h.files[root+"/state/identity.json"] = b
			h.removalProbe = func(cmd string) (remote.CommandResult, bool) {
				if strings.HasPrefix(cmd, removalContainers+" --filter ") {
					return remote.CommandResult{Stdout: strings.Repeat("b", 64) + "\n"}, true
				}
				if strings.Contains(cmd, ".HostConfig.AutoRemove") {
					return remote.CommandResult{Stdout: "true\n"}, true
				}
				return remote.CommandResult{}, false
			}
			site, err := drv.Project(t.Context(), ref, ProjectCommand{Op: "remove", Mode: mode, Identity: id})
			if err == nil || site.Error != "auto_remove_volume_risk" || len(h.dockerCmds) != 0 {
				t.Fatalf("auto-remove not blocked before down: %+v %v %v", site, err, h.dockerCmds)
			}
		})
	}
	t.Run("mount appears after down", func(t *testing.T) {
		drv, h, ref, id := composeTestFixture()
		root := ref.WorkloadDir
		h.ensureParents(root + "/state")
		b, _ := json.Marshal(id)
		h.files[root+"/state/identity.json"] = b
		h.onDocker = func(args []string) (remote.CommandResult, bool) {
			if hasArg(args, "down") {
				h.mountinfo += "2 1 0:1 /outside " + root + "/child rw - ext4 /dev/root rw\n"
			}
			return remote.CommandResult{}, false
		}
		site, err := drv.Project(t.Context(), ref, ProjectCommand{Op: "remove", Mode: "full", Identity: id})
		if err == nil || site.Error != "mount_boundary" || h.files[root+"/state/identity.json"] == nil {
			t.Fatalf("late mount not blocked: %+v %v", site, err)
		}
	})
}
