package certsync

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func makeTestCertFiles(tag string) (map[string][]byte, map[string]string) {
	files := map[string][]byte{
		"cert.pem":      []byte("-----BEGIN CERTIFICATE-----\nCERT-" + tag + "\n-----END CERTIFICATE-----\n"),
		"chain.pem":     []byte("-----BEGIN CERTIFICATE-----\nCHAIN-" + tag + "\n-----END CERTIFICATE-----\n"),
		"fullchain.pem": []byte("-----BEGIN CERTIFICATE-----\nCERT-" + tag + "\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nCHAIN-" + tag + "\n-----END CERTIFICATE-----\n"),
		"privkey.pem":   []byte("-----BEGIN PRIVATE KEY-----\nKEY-" + tag + "\n-----END PRIVATE KEY-----\n"),
	}
	hashes := make(map[string]string, len(files))
	for k, v := range files {
		hashes[k] = sha256Hex(v)
	}
	return files, hashes
}

// mockCertHost simulates a target Linux host over remote.Executor + remote.Uploader
// without any Python runtime, and validates POSIX sh syntax on every emitted script.
type mockCertHost struct {
	t *testing.T

	sudoAllowed       bool
	uid               int
	mountErr          bool
	extraMounts       []string
	createLockBusy    bool
	dirLockBusy       bool
	ancestorBad       string // optional ancestor path to mark as symlink
	failNextSwitch    bool
	dropSwitchReceipt bool
	failReadback      bool
	failRollback      bool
	stageRemoved      bool

	certBaseCreated bool
	dirExists       bool
	dirIno          uint64
	dev             uint64
	ownerRaw        []byte
	historyRaw      []byte
	intentRaw       []byte
	currentTarget   string
	publicLinks     map[string]string
	versions        map[string]map[string][]byte
	fileModes       map[string]map[string]int
	foreignVersions map[string]bool
	foreignDirEntry string

	sftpStages   map[string]map[string][]byte
	stageSeq     int
	execCommands []string
	uploadPaths  []string
	stageDirs    map[string]bool
	firstStages  map[string]*mockFirstStage
}

type mockFirstStage struct {
	ino         uint64
	ownerRaw    []byte
	historyRaw  []byte
	deliveryID  string
	files       map[string][]byte
	publicLinks map[string]string
}

func newMockCertHost(t *testing.T) *mockCertHost {
	t.Helper()
	return &mockCertHost{
		t:               t,
		sudoAllowed:     true,
		uid:             0,
		dev:             42,
		dirIno:          1001,
		publicLinks:     make(map[string]string),
		versions:        make(map[string]map[string][]byte),
		fileModes:       make(map[string]map[string]int),
		foreignVersions: make(map[string]bool),
		sftpStages:      make(map[string]map[string][]byte),
		stageDirs:       make(map[string]bool),
		firstStages:     make(map[string]*mockFirstStage),
	}
}

func (m *mockCertHost) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "trusted", nil
}

func (m *mockCertHost) Upload(_ context.Context, _ remote.Target, remotePath string, src io.Reader) error {
	m.uploadPaths = append(m.uploadPaths, remotePath)
	dir := path.Dir(remotePath)
	name := path.Base(remotePath)
	stage, ok := m.sftpStages[dir]
	if !ok {
		return errors.New("sftp stage dir does not exist: " + dir)
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	stage[name] = data
	return nil
}

func extractShScript(t *testing.T, cmd string) string {
	idx := strings.Index(cmd, "sh -c '")
	if idx < 0 {
		return cmd
	}
	rest := cmd[idx+len("sh -c '"):]
	if !strings.HasSuffix(rest, "'") {
		t.Fatalf("unterminated sh -c quote in cmd: %s", cmd)
	}
	return strings.ReplaceAll(rest[:len(rest)-1], `'\''`, `'`)
}

func (m *mockCertHost) checkPOSIXSyntax(cmd string) string {
	script := extractShScript(m.t, cmd)
	if script == cmd {
		return cmd
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		return script
	}
	c := exec.Command(shPath, "-n")
	c.Stdin = strings.NewReader(script)
	if out, err := c.CombinedOutput(); err != nil {
		m.t.Fatalf("POSIX sh -n syntax error: %v\noutput: %s\nscript:\n%s", err, out, script)
	}
	return script
}

func (m *mockCertHost) Exec(_ context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	m.execCommands = append(m.execCommands, cmd)
	if strings.Contains(strings.ToLower(cmd), "python") {
		m.t.Fatalf("unexpected python invocation in Go cert sync: %s", cmd)
	}
	script := m.checkPOSIXSyntax(cmd)

	// Privilege probe
	if cmd == "LC_ALL=C sudo -n id -u" {
		if !m.sudoAllowed {
			return remote.CommandResult{ExitCode: 1, Stderr: "sudo: a password is required\n"}, nil
		}
		return remote.CommandResult{Stdout: fmt.Sprintf("%d\n", m.uid)}, nil
	}
	if cmd == "LC_ALL=C id -u" {
		return remote.CommandResult{Stdout: fmt.Sprintf("%d\n", m.uid)}, nil
	}

	// Non-root target must use sudo -n for privileged commands, and never sudo for SFTP stage creation/cleanup.
	if strings.Contains(cmd, "stackpier-cert-stage.XXXXXX") {
		if strings.Contains(cmd, "sudo -n") {
			m.t.Fatalf("SFTP stage dir must be created as login user, not sudo: %s", cmd)
		}
		if !strings.Contains(cmd, "chmod 0700") || !strings.Contains(cmd, "install -m 0600 /dev/null") {
			m.t.Fatalf("SFTP stage creation missing 0700 dir or 0600 privkey pre-create: %s", cmd)
		}
		m.stageSeq++
		dir := fmt.Sprintf("/tmp/stackpier-cert-stage.%06d", m.stageSeq)
		m.sftpStages[dir] = make(map[string][]byte)
		return remote.CommandResult{Stdout: dir + "\n"}, nil
	}
	if strings.HasPrefix(script, "rm -rf -- '/tmp/stackpier-cert-stage.") {
		for dir := range m.sftpStages {
			if strings.Contains(cmd, dir) {
				delete(m.sftpStages, dir)
			}
		}
		return remote.CommandResult{}, nil
	}

	if target.Username != "root" && !strings.Contains(cmd, "sudo -n -- sh -c ") {
		m.t.Fatalf("non-root privileged command missing sudo -n: %s", cmd)
	}

	switch {
	case strings.Contains(script, "MOUNT_BEGIN"):
		return m.handleInspect(script), nil
	case strings.Contains(script, "mv -T --"):
		return m.handleCommitFirst(script), nil
	case strings.Contains(script, "mv -Tf --"):
		return m.handleSwitchCurrent(script), nil
	case strings.Contains(script, ".stage-") && strings.Contains(script, "ln -s --"):
		return m.handleStageFirst(script), nil
	case strings.Contains(script, ".stage-") && strings.Contains(script, "rmdir --"):
		return m.handleRemoveFirstStage(script), nil
	case strings.Contains(script, certIntentFile) && strings.Contains(script, "install -o 0 -g 0"):
		return m.handlePrepareExisting(script), nil
	case strings.Contains(script, certIntentFile) && strings.Contains(script, "rm -f --"):
		return m.handleFinishIntent(script), nil
	default:
		m.t.Fatalf("unhandled mock script:\n%s", script)
		return remote.CommandResult{}, nil
	}
}

func (m *mockCertHost) handleInspect(cmd string) remote.CommandResult {
	var sb strings.Builder
	if m.mountErr {
		sb.WriteString("MOUNT_ERR\n")
	} else {
		sb.WriteString("MOUNT_BEGIN\n")
		sb.WriteString("1 0 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n")
		for _, mp := range m.extraMounts {
			sb.WriteString(fmt.Sprintf("2 1 8:2 / %s rw,relatime - ext4 /dev/sda2 rw\n", mp))
		}
		sb.WriteString("MOUNT_END\n")
	}

	createBase := strings.Contains(cmd, "mkdir -m 0700")
	if createBase {
		m.certBaseCreated = true
	}
	if !m.certBaseCreated {
		sb.WriteString("CERT_BASE_ABSENT\n")
		return remote.CommandResult{Stdout: sb.String()}
	}

	// Extract ancestors from ANCESTOR|...| statements in script.
	for _, line := range strings.Split(cmd, "\n") {
		if idx := strings.Index(line, "printf 'ANCESTOR|"); idx >= 0 {
			rest := line[idx+len("printf 'ANCESTOR|"):]
			end := strings.IndexByte(rest, '|')
			if end > 0 {
				anc := rest[:end]
				ftype := "directory"
				mode := "755"
				if strings.HasSuffix(anc, "/cert") {
					mode = "700"
				}
				if m.ancestorBad == anc {
					ftype = "symbolic link"
				}
				sb.WriteString(fmt.Sprintf("ANCESTOR|%s|%s|0|0|%s|%d|100|2|4096\n", anc, ftype, mode, m.dev))
			}
		}
	}

	if m.createLockBusy {
		sb.WriteString(fmt.Sprintf("CREATE_LOCK|regular empty file|0|0|600|%d|200|1|0\n", m.dev))
		sb.WriteString("CREATE_LOCK_BUSY\n")
	}

	for name := range m.firstStages {
		sb.WriteString("BASE_ENTRY|" + name + "\n")
	}

	if !m.dirExists {
		sb.WriteString("DIR_ABSENT\n")
		return remote.CommandResult{Stdout: sb.String()}
	}

	sb.WriteString(fmt.Sprintf("DIR_STAT|directory|0|0|700|%d|%d|3|4096\n", m.dev, m.dirIno))
	if m.dirLockBusy {
		sb.WriteString(fmt.Sprintf("DIR_LOCK|regular empty file|0|0|600|%d|201|1|0\n", m.dev))
		sb.WriteString("DIR_LOCK_BUSY\n")
	}

	entries := []string{".versions", ".current", certOwnerFile, certHistoryFile}
	entries = append(entries, publicFileNames...)
	if len(m.intentRaw) > 0 {
		entries = append(entries, certIntentFile)
	}
	if m.foreignDirEntry != "" {
		entries = append(entries, m.foreignDirEntry)
	}
	for _, e := range entries {
		sb.WriteString("DIR_ENTRY|" + e + "\n")
	}

	emitMeta := func(name string, raw []byte) {
		if len(raw) == 0 {
			return
		}
		sb.WriteString(fmt.Sprintf("META_STAT|%s|regular file|0|0|600|%d|300|1|%d\n", name, m.dev, len(raw)))
		sb.WriteString(fmt.Sprintf("META_B64|%s|%s\n", name, base64.StdEncoding.EncodeToString(raw)))
	}
	emitMeta(certOwnerFile, m.ownerRaw)
	emitMeta(certHistoryFile, m.historyRaw)
	emitMeta(certIntentFile, m.intentRaw)

	sb.WriteString(fmt.Sprintf("LINK|.current|symbolic link|0|0|777|%d|400|1|16|%s\n", m.dev, m.currentTarget))
	for _, name := range publicFileNames {
		tgt := m.publicLinks[name]
		if tgt == "" {
			tgt = ".current/" + name
		}
		sb.WriteString(fmt.Sprintf("LINK|%s|symbolic link|0|0|777|%d|401|1|16|%s\n", name, m.dev, tgt))
	}

	sb.WriteString(fmt.Sprintf("VERSIONS_STAT|directory|0|0|700|%d|500|3|4096\n", m.dev))
	for g := range m.versions {
		sb.WriteString("VER_ENTRY|" + g + "\n")
	}
	for g := range m.foreignVersions {
		sb.WriteString("VER_ENTRY|" + g + "\n")
	}

	if strings.HasPrefix(m.currentTarget, ".versions/") {
		del := strings.TrimPrefix(m.currentTarget, ".versions/")
		if files, ok := m.versions[del]; ok {
			sb.WriteString(fmt.Sprintf("GEN_STAT|directory|0|0|700|%d|600|2|4096\n", m.dev))
			for _, name := range publicFileNames {
				if data, ok := files[name]; ok {
					sb.WriteString("GEN_ENTRY|" + name + "\n")
					mode := publicFileModes[name]
					if m.fileModes[del] != nil && m.fileModes[del][name] != 0 {
						mode = m.fileModes[del][name]
					}
					hash := sha256Hex(data)
					if m.failReadback && del == "del-new" && name == "cert.pem" {
						hash = strings.Repeat("0", 64)
					}
					sb.WriteString(fmt.Sprintf("FILE|%s|regular file|0|0|%o|%d|700|1|%d|%s\n", name, mode, m.dev, len(data), hash))
				}
			}
		}
	}

	return remote.CommandResult{Stdout: sb.String()}
}

func extractQuotedAfter(s, marker string) string {
	idx := strings.Index(s, marker)
	if idx < 0 {
		return ""
	}
	rest := s[idx+len(marker):]
	start := strings.IndexByte(rest, '\'')
	if start < 0 {
		return ""
	}
	rest = rest[start+1:]
	end := strings.IndexByte(rest, '\'')
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func extractBase64ForFile(cmd, filename string) []byte {
	for _, line := range strings.Split(cmd, "\n") {
		if strings.Contains(line, "base64 -d") && strings.Contains(line, ".tmp-"+filename+"-") {
			b64 := extractQuotedAfter(line, "printf '%s' ")
			if b64 != "" {
				raw, _ := base64.StdEncoding.DecodeString(b64)
				return raw
			}
		}
	}
	return nil
}

func (m *mockCertHost) handleStageFirst(cmd string) remote.CommandResult {
	var stageDir string
	for dir := range m.sftpStages {
		if strings.Contains(cmd, dir) {
			stageDir = dir
			break
		}
	}
	if stageDir == "" {
		return remote.CommandResult{Stdout: "ERR|transfer_failed\n"}
	}
	ownerRaw := extractBase64ForFile(cmd, certOwnerFile)
	historyRaw := extractBase64ForFile(cmd, certHistoryFile)
	var hist proofRecord
	_ = json.Unmarshal(historyRaw, &hist)

	// Extract stage name from `.stage-<op>`
	stageName := ""
	for _, tok := range strings.Split(cmd, "'") {
		base := path.Base(tok)
		if strings.HasPrefix(base, ".stage-") {
			stageName = base
			break
		}
	}
	copied := make(map[string][]byte, len(m.sftpStages[stageDir]))
	for k, v := range m.sftpStages[stageDir] {
		copied[k] = append([]byte(nil), v...)
	}
	delete(m.sftpStages, stageDir)

	m.firstStages[stageName] = &mockFirstStage{
		ino:         m.dirIno,
		ownerRaw:    ownerRaw,
		historyRaw:  historyRaw,
		deliveryID:  hist.DeliveryID,
		files:       copied,
		publicLinks: map[string]string{},
	}
	return remote.CommandResult{Stdout: "OK\n"}
}

func (m *mockCertHost) handleCommitFirst(cmd string) remote.CommandResult {
	if m.dirExists {
		return remote.CommandResult{Stdout: "ERR|path_conflict\n"}
	}
	var stageName string
	var st *mockFirstStage
	for name, s := range m.firstStages {
		if strings.Contains(cmd, name) {
			stageName = name
			st = s
			break
		}
	}
	if st == nil {
		return remote.CommandResult{Stdout: "ERR|path_conflict\n"}
	}
	delete(m.firstStages, stageName)
	m.dirExists = true
	m.dirIno = st.ino
	m.ownerRaw = st.ownerRaw
	m.historyRaw = st.historyRaw
	m.currentTarget = ".versions/" + st.deliveryID
	m.versions[st.deliveryID] = st.files
	for _, name := range publicFileNames {
		m.publicLinks[name] = ".current/" + name
	}
	return remote.CommandResult{Stdout: fmt.Sprintf("COMMITTED|%d\n", st.ino)}
}

func (m *mockCertHost) handleRemoveFirstStage(cmd string) remote.CommandResult {
	for name := range m.firstStages {
		if strings.Contains(cmd, name) {
			delete(m.firstStages, name)
			m.stageRemoved = true
		}
	}
	return remote.CommandResult{Stdout: "OK\n"}
}

func (m *mockCertHost) handlePrepareExisting(cmd string) remote.CommandResult {
	var stageDir string
	for dir := range m.sftpStages {
		if strings.Contains(cmd, dir) {
			stageDir = dir
			break
		}
	}
	if stageDir == "" {
		return remote.CommandResult{Stdout: "ERR|transfer_failed\n"}
	}
	intentRaw := extractBase64ForFile(cmd, certIntentFile)
	var intent intentRecord
	_ = json.Unmarshal(intentRaw, &intent)

	m.intentRaw = intentRaw
	copied := make(map[string][]byte, len(m.sftpStages[stageDir]))
	for k, v := range m.sftpStages[stageDir] {
		copied[k] = append([]byte(nil), v...)
	}
	m.versions[intent.DeliveryID] = copied
	delete(m.sftpStages, stageDir)
	return remote.CommandResult{Stdout: "OK\n"}
}

func (m *mockCertHost) handleSwitchCurrent(cmd string) remote.CommandResult {
	target := extractQuotedAfter(cmd, "ln -s -- ")
	if !strings.HasPrefix(target, ".versions/") {
		return remote.CommandResult{Stdout: "ERR|switch_failed\n"}
	}
	del := strings.TrimPrefix(target, ".versions/")
	if m.failRollback && del == "del-1" {
		return remote.CommandResult{Stdout: "ERR|switch_failed\n"}
	}
	if m.failNextSwitch {
		m.failNextSwitch = false
		return remote.CommandResult{Stdout: "ERR|switch_failed\n"}
	}
	m.currentTarget = target
	if m.dropSwitchReceipt {
		m.dropSwitchReceipt = false
		return remote.CommandResult{ExitCode: 75}
	}
	return remote.CommandResult{Stdout: "OK\n"}
}

func (m *mockCertHost) handleFinishIntent(cmd string) remote.CommandResult {
	for g := range m.versions {
		if strings.Contains(cmd, "/.versions/"+g+"'") && strings.Contains(cmd, "rmdir --") {
			delete(m.versions, g)
		}
	}
	if raw := extractBase64ForFile(cmd, certHistoryFile); len(raw) > 0 {
		m.historyRaw = raw
	}
	m.intentRaw = nil
	return remote.CommandResult{Stdout: "OK\n"}
}

func baseSyncReq(op, del string, hashes map[string]string) RemoteSyncRequest {
	return RemoteSyncRequest{
		ManagerID:            "mgr-1",
		CertificateID:        "cert-1",
		ServerID:             "srv-1",
		ManagedRoot:          "/opt/stackpier",
		DirectoryName:        "example.com",
		Directory:            "/opt/stackpier/cert/example.com",
		NewDirectoryIdentity: "dir-id-1",
		OperationID:          op,
		DeliveryID:           del,
		ExpectedHashes:       hashes,
	}
}

func TestRemoteCommandPrivilegeAndHostKeyGuards(t *testing.T) {
	host := newMockCertHost(t)
	drv := newSSHRemoteDriver(host)

	// Empty host key fingerprint must be rejected before SSH.
	if _, err := drv.Sync(t.Context(), remote.Target{Username: "root", HostKeyFingerprint: ""}, RemoteSyncRequest{}); err == nil {
		t.Fatal("empty host key fingerprint accepted by driver.Sync")
	}
	if _, err := drv.Reconcile(t.Context(), remote.Target{Username: "root", HostKeyFingerprint: ""}, RemoteReconcileRequest{}); err == nil {
		t.Fatal("empty host key fingerprint accepted by driver.Reconcile")
	}

	// Non-root without sudo must be rejected before invoking SSH.
	res, err := drv.Sync(t.Context(), remote.Target{Username: "ops", UseSudo: false, HostKeyFingerprint: "trusted"}, RemoteSyncRequest{})
	if err != nil || res.Error != ReasonPermissionDenied || len(host.execCommands) != 0 {
		t.Fatalf("non-root without sudo: res=%+v err=%v cmds=%d", res, err, len(host.execCommands))
	}
	recRes, err := drv.Reconcile(t.Context(), remote.Target{Username: "ops", UseSudo: false, HostKeyFingerprint: "trusted"}, RemoteReconcileRequest{})
	if err != nil || recRes.Error != ReasonPermissionDenied || len(host.execCommands) != 0 {
		t.Fatalf("reconcile non-root without sudo: res=%+v err=%v cmds=%d", recRes, err, len(host.execCommands))
	}

	// Non-root with sudo when sudo -n fails returns permission_denied.
	host.sudoAllowed = false
	_, h1 := makeTestCertFiles("v1")
	res, err = drv.Sync(t.Context(), remote.Target{Username: "ops", UseSudo: true, HostKeyFingerprint: "trusted"}, baseSyncReq("op-1", "del-1", h1))
	if err != nil || res.Error != ReasonPermissionDenied {
		t.Fatalf("sudo denied: res=%+v err=%v", res, err)
	}
}

func TestGoCertSyncLifecycleAndRetention(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target remote.Target
	}{
		{"root", remote.Target{Username: "root", UseSudo: false, HostKeyFingerprint: "trusted"}},
		{"sudo_non_root", remote.Target{Username: "kongshan", UseSudo: true, HostKeyFingerprint: "trusted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newMockCertHost(t)
			drv := newSSHRemoteDriver(host)
			f1, h1 := makeTestCertFiles("v1")
			f2, h2 := makeTestCertFiles("v2")
			f3, h3 := makeTestCertFiles("v3")

			// 1. First delivery canceled at AuthorizeSwitch -> superseded, stage cleaned up, dir absent.
			reqCancel := baseSyncReq("op-0", "del-0", h1)
			reqCancel.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) {
				return f1, true, nil
			}
			reqCancel.AuthorizeSwitch = func(context.Context) (bool, error) {
				if len(host.uploadPaths) != 4 {
					t.Fatalf("AuthorizeSwitch called before all 4 files uploaded: %d", len(host.uploadPaths))
				}
				return false, nil
			}
			res, err := drv.Sync(t.Context(), tc.target, reqCancel)
			if err != nil || res.Status != ResultSuperseded || !res.UploadSent || host.dirExists || !host.stageRemoved {
				t.Fatalf("first cancel: res=%+v err=%v dirExists=%v stageRemoved=%v", res, err, host.dirExists, host.stageRemoved)
			}

			// 2. First delivery succeeds.
			req1 := baseSyncReq("op-1", "del-1", h1)
			req1.PrepareUpload = func(_ context.Context, first bool, prev, dirID string) (map[string][]byte, bool, error) {
				if !first || prev != "" || dirID != "dir-id-1" {
					t.Fatalf("unexpected PrepareUpload args: first=%v prev=%q dirID=%q", first, prev, dirID)
				}
				return f1, true, nil
			}
			req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
			res, err = drv.Sync(t.Context(), tc.target, req1)
			if err != nil || res.Status != ResultSynced || res.DeliveryID != "del-1" || res.DirectoryIdentity != "dir-id-1" || !res.UploadSent {
				t.Fatalf("first delivery failed: res=%+v err=%v", res, err)
			}
			if len(host.sftpStages) != 0 {
				t.Fatalf("SFTP stage not cleaned up: %v", host.sftpStages)
			}

			// 3. Same hashes re-sync -> unchanged with ZERO SFTP uploads.
			uploadsBefore := len(host.uploadPaths)
			reqSame := baseSyncReq("op-2", "del-same", h1)
			reqSame.DirectoryIdentity = "dir-id-1"
			reqSame.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) {
				t.Fatal("PrepareUpload must not be called on unchanged")
				return nil, false, nil
			}
			res, err = drv.Sync(t.Context(), tc.target, reqSame)
			if err != nil || res.Status != ResultUnchanged || res.UploadSent || len(host.uploadPaths) != uploadsBefore {
				t.Fatalf("unchanged: res=%+v err=%v uploads=%d->%d", res, err, uploadsBefore, len(host.uploadPaths))
			}

			// 4. Existing update canceled at AuthorizeSwitch -> superseded, candidate pruned, stays on del-1.
			req2Cancel := baseSyncReq("op-2c", "del-2c", h2)
			req2Cancel.DirectoryIdentity = "dir-id-1"
			req2Cancel.PrepareUpload = func(_ context.Context, first bool, prev, dirID string) (map[string][]byte, bool, error) {
				if first || prev != "del-1" || dirID != "dir-id-1" {
					t.Fatalf("unexpected existing PrepareUpload: first=%v prev=%q dirID=%q", first, prev, dirID)
				}
				return f2, true, nil
			}
			req2Cancel.AuthorizeSwitch = func(context.Context) (bool, error) { return false, nil }
			res, err = drv.Sync(t.Context(), tc.target, req2Cancel)
			if err != nil || res.Status != ResultSuperseded || host.currentTarget != ".versions/del-1" || len(host.versions) != 1 {
				t.Fatalf("existing cancel: res=%+v err=%v cur=%s vers=%v", res, err, host.currentTarget, host.versions)
			}

			// 5. Update to v2 then v3 -> retains del-2 and del-3, prunes del-1.
			req2 := baseSyncReq("op-3", "del-2", h2)
			req2.DirectoryIdentity = "dir-id-1"
			req2.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f2, true, nil }
			req2.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
			if res, err = drv.Sync(t.Context(), tc.target, req2); err != nil || res.Status != ResultSynced {
				t.Fatalf("v2 sync: res=%+v err=%v", res, err)
			}

			req3 := baseSyncReq("op-4", "del-3", h3)
			req3.DirectoryIdentity = "dir-id-1"
			req3.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f3, true, nil }
			req3.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
			if res, err = drv.Sync(t.Context(), tc.target, req3); err != nil || res.Status != ResultSynced {
				t.Fatalf("v3 sync: res=%+v err=%v", res, err)
			}
			var gens []string
			for g := range host.versions {
				gens = append(gens, g)
			}
			sort.Strings(gens)
			if strings.Join(gens, ",") != "del-2,del-3" {
				t.Fatalf("expected retained generations [del-2 del-3], got %v", gens)
			}

			// 6. Reconcile confirms matched_expected, and rejects hash-only match with wrong operation_id.
			recReq := RemoteReconcileRequest{
				OperationID:        "op-4",
				DeliveryID:         "del-3",
				PreviousDeliveryID: "del-2",
				ManagerID:          "mgr-1",
				CertificateID:      "cert-1",
				ServerID:           "srv-1",
				ManagedRoot:        "/opt/stackpier",
				DirectoryName:      "example.com",
				Directory:          "/opt/stackpier/cert/example.com",
				DirectoryIdentity:  "dir-id-1",
				ExpectedHashes:     h3,
				PreviousHashes:     h2,
			}
			recRes, err := drv.Reconcile(t.Context(), tc.target, recReq)
			if err != nil || recRes.Status != "matched_expected" || recRes.DeliveryID != "del-3" {
				t.Fatalf("reconcile expected: res=%+v err=%v", recRes, err)
			}
			recReqWrongOp := recReq
			recReqWrongOp.OperationID = "different"
			recRes, err = drv.Reconcile(t.Context(), tc.target, recReqWrongOp)
			if err != nil || recRes.Status != "unknown" {
				t.Fatalf("reconcile wrong op must be unknown: res=%+v err=%v", recRes, err)
			}
		})
	}
}

func TestGoCertSyncFaultsAndSecurityBoundaries(t *testing.T) {
	target := remote.Target{Username: "root", HostKeyFingerprint: "trusted"}
	f1, h1 := makeTestCertFiles("v1")
	f2, h2 := makeTestCertFiles("v2")

	t.Run("mountinfo_fails_closed", func(t *testing.T) {
		host := newMockCertHost(t)
		host.mountErr = true
		drv := newSSHRemoteDriver(host)
		res, err := drv.Sync(t.Context(), target, baseSyncReq("op-1", "del-1", h1))
		if err != nil || res.Error != ReasonPathConflict {
			t.Fatalf("mount error should fail closed: res=%+v err=%v", res, err)
		}
	})

	t.Run("submount_rejected", func(t *testing.T) {
		host := newMockCertHost(t)
		host.extraMounts = []string{"/opt/stackpier/cert/example.com"}
		drv := newSSHRemoteDriver(host)
		res, err := drv.Sync(t.Context(), target, baseSyncReq("op-1", "del-1", h1))
		if err != nil || res.Error != ReasonPathConflict {
			t.Fatalf("submount should be rejected: res=%+v err=%v", res, err)
		}
	})

	t.Run("symlink_ancestor_rejected", func(t *testing.T) {
		host := newMockCertHost(t)
		host.ancestorBad = "/opt/stackpier"
		drv := newSSHRemoteDriver(host)
		res, err := drv.Sync(t.Context(), target, baseSyncReq("op-1", "del-1", h1))
		if err != nil || res.Error != ReasonPathConflict {
			t.Fatalf("symlink ancestor should be rejected: res=%+v err=%v", res, err)
		}
	})

	t.Run("reconcile_busy_while_creating", func(t *testing.T) {
		host := newMockCertHost(t)
		host.certBaseCreated = true
		host.createLockBusy = true
		drv := newSSHRemoteDriver(host)
		res, err := drv.Reconcile(t.Context(), target, RemoteReconcileRequest{
			ManagerID: "mgr-1", CertificateID: "cert-1", ServerID: "srv-1",
			ManagedRoot: "/opt/stackpier", DirectoryName: "example.com",
			Directory: "/opt/stackpier/cert/example.com",
		})
		if err != nil || res.Error != "busy" {
			t.Fatalf("expected busy: res=%+v err=%v", res, err)
		}
	})

	t.Run("unknown_version_entry_never_removed", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		if res, err := drv.Sync(t.Context(), target, req1); err != nil || res.Status != ResultSynced {
			t.Fatalf("seed failed: res=%+v err=%v", res, err)
		}
		host.foreignVersions[".stage-foreign"] = true
		req2 := baseSyncReq("op-2", "del-2", h2)
		req2.DirectoryIdentity = "dir-id-1"
		res, err := drv.Sync(t.Context(), target, req2)
		if err != nil || res.Error != ReasonPathConflict || !host.foreignVersions[".stage-foreign"] {
			t.Fatalf("foreign entry must fail path_conflict without removal: res=%+v err=%v", res, err)
		}
	})

	t.Run("tampered_privkey_mode_detected", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		if res, err := drv.Sync(t.Context(), target, req1); err != nil || res.Status != ResultSynced {
			t.Fatalf("seed failed: res=%+v err=%v", res, err)
		}
		host.fileModes["del-1"] = map[string]int{"privkey.pem": 0o644}
		reqSame := baseSyncReq("op-2", "del-2", h1)
		reqSame.DirectoryIdentity = "dir-id-1"
		res, err := drv.Sync(t.Context(), target, reqSame)
		if err != nil || res.Error != ReasonVerificationFailed {
			t.Fatalf("tampered mode must return verification_failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("different_certificate_owner_conflict", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		if res, err := drv.Sync(t.Context(), target, req1); err != nil || res.Status != ResultSynced {
			t.Fatalf("seed failed: res=%+v err=%v", res, err)
		}
		other := baseSyncReq("op-2", "del-2", h1)
		other.CertificateID = "cert-other"
		res, err := drv.Sync(t.Context(), target, other)
		if err != nil || res.Error != ReasonPathConflict {
			t.Fatalf("owner mismatch must fail path_conflict: res=%+v err=%v", res, err)
		}
	})

	t.Run("readback_failure_rolls_back_on_update", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		if res, err := drv.Sync(t.Context(), target, req1); err != nil || res.Status != ResultSynced {
			t.Fatalf("seed failed: res=%+v err=%v", res, err)
		}
		host.failReadback = true
		req2 := baseSyncReq("op-2", "del-new", h2)
		req2.DirectoryIdentity = "dir-id-1"
		req2.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f2, true, nil }
		req2.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		res, err := drv.Sync(t.Context(), target, req2)
		if err != nil || res.Status != ResultRolledBack || res.DeliveryID != "del-1" || host.currentTarget != ".versions/del-1" {
			t.Fatalf("expected rollback to del-1: res=%+v err=%v cur=%s", res, err, host.currentTarget)
		}
	})

	t.Run("rollback_failure_marks_needs_review", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		if res, err := drv.Sync(t.Context(), target, req1); err != nil || res.Status != ResultSynced {
			t.Fatalf("seed failed: res=%+v err=%v", res, err)
		}
		host.failReadback = true
		host.failRollback = true
		req2 := baseSyncReq("op-2", "del-new", h2)
		req2.DirectoryIdentity = "dir-id-1"
		req2.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f2, true, nil }
		req2.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		res, err := drv.Sync(t.Context(), target, req2)
		if err != nil || res.Status != ResultNeedsReview || res.Error != ReasonRollbackFailed {
			t.Fatalf("expected needs_review/rollback_failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("first_delivery_readback_failure_is_needs_review_not_rolled_back", func(t *testing.T) {
		host := newMockCertHost(t)
		host.failReadback = true
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-new", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		res, err := drv.Sync(t.Context(), target, req1)
		if err != nil || res.Status != ResultNeedsReview || res.Error != ReasonVerificationFailed {
			t.Fatalf("first delivery readback failure must be needs_review: res=%+v err=%v", res, err)
		}
	})

	t.Run("dropped_switch_receipt_marks_needs_review_and_reconciles", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h1)
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		if res, err := drv.Sync(t.Context(), target, req1); err != nil || res.Status != ResultSynced {
			t.Fatalf("seed failed: res=%+v err=%v", res, err)
		}

		host.dropSwitchReceipt = true
		req2 := baseSyncReq("op-2", "del-2", h2)
		req2.DirectoryIdentity = "dir-id-1"
		req2.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f2, true, nil }
		req2.AuthorizeSwitch = func(context.Context) (bool, error) { return true, nil }
		res, err := drv.Sync(t.Context(), target, req2)
		if err != nil || res.Status != ResultNeedsReview || res.Error != ReasonOutcomeUnknown || res.DeliveryID != "del-2" || res.PreviousDeliveryID != "del-1" {
			t.Fatalf("expected needs_review/outcome_unknown: res=%+v err=%v", res, err)
		}
		if host.currentTarget != ".versions/del-2" || len(host.intentRaw) != 0 {
			t.Fatalf("expected switched target and finished intent: cur=%s intent=%d", host.currentTarget, len(host.intentRaw))
		}

		recRes, err := drv.Reconcile(t.Context(), target, RemoteReconcileRequest{
			OperationID:        "op-2",
			DeliveryID:         "del-2",
			PreviousDeliveryID: "del-1",
			ManagerID:          "mgr-1",
			CertificateID:      "cert-1",
			ServerID:           "srv-1",
			ManagedRoot:        "/opt/stackpier",
			DirectoryName:      "example.com",
			Directory:          "/opt/stackpier/cert/example.com",
			DirectoryIdentity:  "dir-id-1",
			ExpectedHashes:     h2,
			PreviousHashes:     h1,
		})
		if err != nil || recRes.Status != "matched_expected" || recRes.DeliveryID != "del-2" {
			t.Fatalf("reconcile after dropped switch receipt: res=%+v err=%v", recRes, err)
		}
	})

	t.Run("local_digest_mismatch_fails_before_upload", func(t *testing.T) {
		host := newMockCertHost(t)
		drv := newSSHRemoteDriver(host)
		req1 := baseSyncReq("op-1", "del-1", h2) // expects h2 but PrepareUpload returns f1
		req1.PrepareUpload = func(context.Context, bool, string, string) (map[string][]byte, bool, error) { return f1, true, nil }
		req1.AuthorizeSwitch = func(context.Context) (bool, error) {
			t.Fatal("AuthorizeSwitch must not run on digest mismatch")
			return false, nil
		}
		res, err := drv.Sync(t.Context(), target, req1)
		if err != nil || res.Status != ResultFailed || res.Error != ReasonVerificationFailed || len(host.uploadPaths) != 0 {
			t.Fatalf("digest mismatch: res=%+v err=%v uploads=%d", res, err, len(host.uploadPaths))
		}
	})
}

func TestPublicationExcludesFinalSwitch(t *testing.T) {
	vault := material.New(nil, t.TempDir())
	release, err := vault.AcquireSwitch(t.Context(), "A")
	if err != nil {
		t.Fatal(err)
	}
	other, err := vault.AcquireSwitch(t.Context(), "B")
	if err != nil {
		t.Fatal(err)
	}
	other()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := vault.AcquireSwitch(ctx, "A"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overlapping switch: %v", err)
	}
	release()
	again, err := vault.AcquireSwitch(t.Context(), "A")
	if err != nil {
		t.Fatal(err)
	}
	again()
}
