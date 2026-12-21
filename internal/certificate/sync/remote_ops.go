package certsync

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

type certRunner struct {
	exec     remote.Executor
	uploader remote.Uploader
	target   remote.Target
	needSudo bool
}

type fileStat struct {
	Type  string
	UID   int
	GID   int
	Mode  int
	Dev   uint64
	Ino   uint64
	Nlink int
	Size  int64
}

type linkInfo struct {
	present bool
	stat    fileStat
	target  string
}

type fileInfo struct {
	present bool
	stat    fileStat
	sha256  string
}

type metaInfo struct {
	present bool
	stat    fileStat
	raw     []byte
}

type remoteSnapshot struct {
	mountErr        bool
	mountLines      []string
	certBaseAbsent  bool
	ancestors       map[string]fileStat
	ancestorOrder   []string
	createLockStat  *fileStat
	createLockBusy  bool
	dirAbsent       bool
	baseEntries     map[string]bool
	dirStat         fileStat
	dirLockStat     *fileStat
	dirLockBusy     bool
	dirEntries      map[string]bool
	metas           map[string]metaInfo
	links           map[string]linkInfo
	versionsPresent bool
	versionsStat    fileStat
	versionEntries  map[string]bool
	genPresent      bool
	genStat         fileStat
	genEntries      map[string]bool
	genFiles        map[string]fileInfo
}

type ownerRecord struct {
	ManagerID         string `json:"manager_id"`
	CertificateID     string `json:"certificate_id"`
	ServerID          string `json:"server_id"`
	DirectoryName     string `json:"directory_name"`
	Directory         string `json:"directory"`
	DirectoryIdentity string `json:"directory_identity"`
}

type ownerExpectation struct {
	ManagerID         string
	CertificateID     string
	ServerID          string
	DirectoryName     string
	Directory         string
	DirectoryIdentity string
}

type proofRecord struct {
	DeliveryID  string   `json:"delivery_id"`
	OperationID string   `json:"operation_id"`
	Deliveries  []string `json:"deliveries"`
}

type intentRecord struct {
	OperationID        string            `json:"operation_id"`
	DeliveryID         string            `json:"delivery_id"`
	PreviousDeliveryID string            `json:"previous_delivery_id"`
	ExpectedHashes     map[string]string `json:"expected_hashes"`
	PreviousHashes     map[string]string `json:"previous_hashes"`
	DirectoryIdentity  string            `json:"directory_identity"`
}

func (r *certRunner) execPrivSh(ctx context.Context, script string) (remote.CommandResult, error) {
	cmd := "sh -c " + shellQuote(script)
	if r.needSudo {
		cmd = "sudo -n -- " + cmd
	}
	return r.exec.Exec(ctx, r.target, "LC_ALL=C "+cmd)
}

func (r *certRunner) execLoginSh(ctx context.Context, script string) (remote.CommandResult, error) {
	return r.exec.Exec(ctx, r.target, "LC_ALL=C sh -c "+shellQuote(script))
}

func (r *certRunner) checkPrivilege(ctx context.Context) error {
	if r.needSudo {
		res, err := r.exec.Exec(ctx, r.target, "LC_ALL=C sudo -n id -u")
		if err != nil {
			return err
		}
		if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "0" {
			return syncErr(ReasonPermissionDenied)
		}
		return nil
	}
	res, err := r.exec.Exec(ctx, r.target, "LC_ALL=C id -u")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "0" {
		return syncErr(ReasonPermissionDenied)
	}
	return nil
}

func ancestorPaths(absPath string) []string {
	clean := path.Clean(absPath)
	out := []string{"/"}
	if clean == "/" {
		return out
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	cur := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		cur += "/" + p
		out = append(out, cur)
	}
	return out
}

func (r *certRunner) inspectCertState(ctx context.Context, managedRoot, dirName string, createBase bool) (*remoteSnapshot, error) {
	certBase := path.Join(managedRoot, "cert")
	certDir := path.Join(certBase, dirName)
	createLock := path.Join(certBase, createLockName(dirName))
	ancestors := ancestorPaths(certBase)

	var sb strings.Builder
	sb.WriteString("set -u\n")
	sb.WriteString("umask 022\n")
	sb.WriteString("if [ -r /proc/self/mountinfo ]; then\n")
	sb.WriteString("  printf 'MOUNT_BEGIN\\n'\n")
	sb.WriteString("  cat /proc/self/mountinfo || printf 'MOUNT_ERR\\n'\n")
	sb.WriteString("  printf 'MOUNT_END\\n'\n")
	sb.WriteString("else\n")
	sb.WriteString("  printf 'MOUNT_ERR\\n'\n")
	sb.WriteString("fi\n")

	// Walk ancestors from / down to <managedRoot>/cert.
	total := len(ancestors)
	for idx, anc := range ancestors {
		remaining := total - idx
		q := shellQuote(anc)
		sb.WriteString(fmt.Sprintf("if [ ! -e %s ] && [ ! -L %s ]; then\n", q, q))
		if createBase && remaining <= 2 {
			mode := "0755"
			if remaining == 1 {
				mode = "0700"
			}
			sb.WriteString(fmt.Sprintf("  (mkdir -m %s -- %s && chown 0:0 -- %s) 2>/dev/null || true\n", mode, q, q))
		} else {
			sb.WriteString("  printf 'CERT_BASE_ABSENT\\n'\n  exit 0\n")
		}
		sb.WriteString("fi\n")
		sb.WriteString(fmt.Sprintf("st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", q))
		sb.WriteString(fmt.Sprintf("printf 'ANCESTOR|%s|%%s\\n' \"$st\"\n", anc))
	}

	// Check creation lock if present.
	qCreateLock := shellQuote(createLock)
	sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then\n", qCreateLock, qCreateLock))
	sb.WriteString(fmt.Sprintf("  st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qCreateLock))
	sb.WriteString("  printf 'CREATE_LOCK|%s\\n' \"$st\"\n")
	sb.WriteString(fmt.Sprintf("  if command -v flock >/dev/null 2>&1; then flock -n %s true 2>/dev/null || printf 'CREATE_LOCK_BUSY\\n'; fi\n", qCreateLock))
	sb.WriteString("fi\n")

	// List cert base entries (used for .stage-<op> collision check).
	qBase := shellQuote(certBase)
	sb.WriteString(fmt.Sprintf("for p in %s/* %s/.[!.]* %s/..?*; do\n", qBase, qBase, qBase))
	sb.WriteString("  [ -e \"$p\" ] || [ -L \"$p\" ] || continue\n")
	sb.WriteString("  printf 'BASE_ENTRY|%s\\n' \"${p##*/}\"\n")
	sb.WriteString("done\n")

	// Check cert directory.
	qDir := shellQuote(certDir)
	sb.WriteString(fmt.Sprintf("if [ ! -e %s ] && [ ! -L %s ]; then\n", qDir, qDir))
	sb.WriteString("  printf 'DIR_ABSENT\\n'\n  exit 0\n")
	sb.WriteString("fi\n")
	sb.WriteString(fmt.Sprintf("st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qDir))
	sb.WriteString("printf 'DIR_STAT|%s\\n' \"$st\"\n")

	// Check dir lock if present.
	qDirLock := shellQuote(path.Join(certDir, certLockFile))
	sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then\n", qDirLock, qDirLock))
	sb.WriteString(fmt.Sprintf("  st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qDirLock))
	sb.WriteString("  printf 'DIR_LOCK|%s\\n' \"$st\"\n")
	sb.WriteString(fmt.Sprintf("  if command -v flock >/dev/null 2>&1; then flock -n %s true 2>/dev/null || printf 'DIR_LOCK_BUSY\\n'; fi\n", qDirLock))
	sb.WriteString("fi\n")

	// List directory entries.
	sb.WriteString(fmt.Sprintf("for p in %s/* %s/.[!.]* %s/..?*; do\n", qDir, qDir, qDir))
	sb.WriteString("  [ -e \"$p\" ] || [ -L \"$p\" ] || continue\n")
	sb.WriteString("  printf 'DIR_ENTRY|%s\\n' \"${p##*/}\"\n")
	sb.WriteString("done\n")

	// Read metadata files (owner, history, intent).
	for _, meta := range []string{certOwnerFile, certHistoryFile, certIntentFile} {
		qm := shellQuote(path.Join(certDir, meta))
		sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then\n", qm, qm))
		sb.WriteString(fmt.Sprintf("  st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || st=''\n", qm))
		sb.WriteString(fmt.Sprintf("  printf 'META_STAT|%s|%%s\\n' \"$st\"\n", meta))
		sb.WriteString(fmt.Sprintf("  if [ -f %s ] && [ ! -L %s ]; then\n", qm, qm))
		sb.WriteString(fmt.Sprintf("    b64=$(base64 < %s 2>/dev/null | tr -d '\\r\\n') || b64=''\n", qm))
		sb.WriteString(fmt.Sprintf("    printf 'META_B64|%s|%%s\\n' \"$b64\"\n", meta))
		sb.WriteString("  fi\n")
		sb.WriteString("fi\n")
	}

	// Read symlinks (.current and 4 public files).
	for _, linkName := range append([]string{".current"}, publicFileNames...) {
		ql := shellQuote(path.Join(certDir, linkName))
		sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then\n", ql, ql))
		sb.WriteString(fmt.Sprintf("  st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || st=''\n", ql))
		sb.WriteString(fmt.Sprintf("  tgt=$(readlink -- %s 2>/dev/null) || tgt=''\n", ql))
		sb.WriteString(fmt.Sprintf("  printf 'LINK|%s|%%s|%%s\\n' \"$st\" \"$tgt\"\n", linkName))
		sb.WriteString("fi\n")
	}

	// Inspect .versions and current generation.
	qVers := shellQuote(path.Join(certDir, ".versions"))
	sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then\n", qVers, qVers))
	sb.WriteString(fmt.Sprintf("  st=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%i|%%h|%%s' -- %s 2>/dev/null) || st=''\n", qVers))
	sb.WriteString("  printf 'VERSIONS_STAT|%s\\n' \"$st\"\n")
	sb.WriteString(fmt.Sprintf("  if [ -d %s ] && [ ! -L %s ]; then\n", qVers, qVers))
	sb.WriteString(fmt.Sprintf("    for p in %s/* %s/.[!.]* %s/..?*; do\n", qVers, qVers, qVers))
	sb.WriteString("      [ -e \"$p\" ] || [ -L \"$p\" ] || continue\n")
	sb.WriteString("      printf 'VER_ENTRY|%s\\n' \"${p##*/}\"\n")
	sb.WriteString("    done\n")
	sb.WriteString("  fi\n")
	sb.WriteString("fi\n")

	qCur := shellQuote(path.Join(certDir, ".current"))
	sb.WriteString(fmt.Sprintf("cur=$(readlink -- %s 2>/dev/null) || cur=''\n", qCur))
	sb.WriteString("case \"$cur\" in\n")
	sb.WriteString("  .versions/*)\n")
	sb.WriteString("    del=${cur#.versions/}\n")
	sb.WriteString("    case \"$del\" in\n")
	sb.WriteString("      */*|''|.|..) ;;\n")
	sb.WriteString("      *)\n")
	sb.WriteString(fmt.Sprintf("        gdir=%s\"/$del\"\n", qVers))
	sb.WriteString("        if [ -e \"$gdir\" ] || [ -L \"$gdir\" ]; then\n")
	sb.WriteString("          st=$(stat -c '%F|%u|%g|%a|%d|%i|%h|%s' -- \"$gdir\" 2>/dev/null) || st=''\n")
	sb.WriteString("          printf 'GEN_STAT|%s\\n' \"$st\"\n")
	sb.WriteString("          if [ -d \"$gdir\" ] && [ ! -L \"$gdir\" ]; then\n")
	sb.WriteString("            for p in \"$gdir\"/* \"$gdir\"/.[!.]* \"$gdir\"/..?*; do\n")
	sb.WriteString("              [ -e \"$p\" ] || [ -L \"$p\" ] || continue\n")
	sb.WriteString("              printf 'GEN_ENTRY|%s\\n' \"${p##*/}\"\n")
	sb.WriteString("            done\n")
	for _, fn := range publicFileNames {
		sb.WriteString(fmt.Sprintf("            fp=\"$gdir/%s\"\n", fn))
		sb.WriteString("            if [ -e \"$fp\" ] || [ -L \"$fp\" ]; then\n")
		sb.WriteString("              fst=$(stat -c '%F|%u|%g|%a|%d|%i|%h|%s' -- \"$fp\" 2>/dev/null) || fst=''\n")
		sb.WriteString("              fhash=''\n")
		sb.WriteString("              if [ -f \"$fp\" ] && [ ! -L \"$fp\" ]; then\n")
		sb.WriteString("                set -- $(sha256sum -- \"$fp\" 2>/dev/null) || true\n")
		sb.WriteString("                fhash=${1:-}\n")
		sb.WriteString("              fi\n")
		sb.WriteString(fmt.Sprintf("              printf 'FILE|%s|%%s|%%s\\n' \"$fst\" \"$fhash\"\n", fn))
		sb.WriteString("            fi\n")
	}
	sb.WriteString("          fi\n")
	sb.WriteString("        fi\n")
	sb.WriteString("        ;;\n")
	sb.WriteString("    esac\n")
	sb.WriteString("    ;;\n")
	sb.WriteString("esac\n")

	res, err := r.execPrivSh(ctx, sb.String())
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		if isPermissionStderr(res.Stderr) {
			return nil, syncErr(ReasonPermissionDenied)
		}
		return nil, syncErr(ReasonTransferFailed)
	}
	return parseSnapshot(res.Stdout)
}

func isPermissionStderr(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "permission denied") ||
		strings.Contains(low, "operation not permitted") ||
		strings.Contains(low, "password is required") ||
		strings.Contains(low, "not in the sudoers")
}

func parseStatFields(parts []string) (fileStat, error) {
	if len(parts) < 8 {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	uid, err := strconv.Atoi(parts[1])
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	gid, err := strconv.Atoi(parts[2])
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	mode64, err := strconv.ParseInt(parts[3], 8, 32)
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	dev, err := strconv.ParseUint(parts[4], 10, 64)
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	ino, err := strconv.ParseUint(parts[5], 10, 64)
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	nlink, err := strconv.Atoi(parts[6])
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	size, err := strconv.ParseInt(parts[7], 10, 64)
	if err != nil {
		return fileStat{}, syncErr(ReasonPathConflict)
	}
	return fileStat{
		Type:  parts[0],
		UID:   uid,
		GID:   gid,
		Mode:  int(mode64),
		Dev:   dev,
		Ino:   ino,
		Nlink: nlink,
		Size:  size,
	}, nil
}

func parseSnapshot(stdout string) (*remoteSnapshot, error) {
	snap := &remoteSnapshot{
		ancestors:      make(map[string]fileStat),
		baseEntries:    make(map[string]bool),
		dirEntries:     make(map[string]bool),
		metas:          make(map[string]metaInfo),
		links:          make(map[string]linkInfo),
		versionEntries: make(map[string]bool),
		genEntries:     make(map[string]bool),
		genFiles:       make(map[string]fileInfo),
	}
	inMount := false
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" {
			continue
		}
		if line == "MOUNT_BEGIN" {
			inMount = true
			continue
		}
		if line == "MOUNT_END" {
			inMount = false
			continue
		}
		if line == "MOUNT_ERR" {
			snap.mountErr = true
			continue
		}
		if inMount {
			snap.mountLines = append(snap.mountLines, line)
			continue
		}
		switch {
		case strings.HasPrefix(line, "ERR|"):
			return nil, syncErr(strings.TrimPrefix(line, "ERR|"))
		case line == "CERT_BASE_ABSENT":
			snap.certBaseAbsent = true
		case line == "CREATE_LOCK_BUSY":
			snap.createLockBusy = true
		case line == "DIR_ABSENT":
			snap.dirAbsent = true
		case line == "DIR_LOCK_BUSY":
			snap.dirLockBusy = true
		case strings.HasPrefix(line, "ANCESTOR|"):
			parts := strings.Split(line, "|")
			if len(parts) < 10 {
				return nil, syncErr(ReasonPathConflict)
			}
			st, err := parseStatFields(parts[2:10])
			if err != nil {
				return nil, err
			}
			snap.ancestors[parts[1]] = st
			snap.ancestorOrder = append(snap.ancestorOrder, parts[1])
		case strings.HasPrefix(line, "CREATE_LOCK|"):
			parts := strings.Split(line, "|")
			st, err := parseStatFields(parts[1:])
			if err != nil {
				return nil, err
			}
			snap.createLockStat = &st
		case strings.HasPrefix(line, "BASE_ENTRY|"):
			snap.baseEntries[strings.TrimPrefix(line, "BASE_ENTRY|")] = true
		case strings.HasPrefix(line, "DIR_STAT|"):
			parts := strings.Split(line, "|")
			st, err := parseStatFields(parts[1:])
			if err != nil {
				return nil, err
			}
			snap.dirStat = st
		case strings.HasPrefix(line, "DIR_LOCK|"):
			parts := strings.Split(line, "|")
			st, err := parseStatFields(parts[1:])
			if err != nil {
				return nil, err
			}
			snap.dirLockStat = &st
		case strings.HasPrefix(line, "DIR_ENTRY|"):
			snap.dirEntries[strings.TrimPrefix(line, "DIR_ENTRY|")] = true
		case strings.HasPrefix(line, "META_STAT|"):
			parts := strings.Split(line, "|")
			if len(parts) < 10 {
				return nil, syncErr(ReasonPathConflict)
			}
			st, err := parseStatFields(parts[2:10])
			if err != nil {
				return nil, err
			}
			m := snap.metas[parts[1]]
			m.present = true
			m.stat = st
			snap.metas[parts[1]] = m
		case strings.HasPrefix(line, "META_B64|"):
			rest := strings.TrimPrefix(line, "META_B64|")
			idx := strings.IndexByte(rest, '|')
			if idx <= 0 {
				return nil, syncErr(ReasonPathConflict)
			}
			name := rest[:idx]
			raw, err := base64.StdEncoding.DecodeString(rest[idx+1:])
			if err != nil {
				return nil, syncErr(ReasonPathConflict)
			}
			m := snap.metas[name]
			m.raw = raw
			snap.metas[name] = m
		case strings.HasPrefix(line, "LINK|"):
			parts := strings.SplitN(line, "|", 11)
			if len(parts) < 11 {
				return nil, syncErr(ReasonPathConflict)
			}
			st, err := parseStatFields(parts[2:10])
			if err != nil {
				return nil, err
			}
			snap.links[parts[1]] = linkInfo{
				present: true,
				stat:    st,
				target:  parts[10],
			}
		case strings.HasPrefix(line, "VERSIONS_STAT|"):
			parts := strings.Split(line, "|")
			st, err := parseStatFields(parts[1:])
			if err != nil {
				return nil, err
			}
			snap.versionsPresent = true
			snap.versionsStat = st
		case strings.HasPrefix(line, "VER_ENTRY|"):
			snap.versionEntries[strings.TrimPrefix(line, "VER_ENTRY|")] = true
		case strings.HasPrefix(line, "GEN_STAT|"):
			parts := strings.Split(line, "|")
			st, err := parseStatFields(parts[1:])
			if err != nil {
				return nil, err
			}
			snap.genPresent = true
			snap.genStat = st
		case strings.HasPrefix(line, "GEN_ENTRY|"):
			snap.genEntries[strings.TrimPrefix(line, "GEN_ENTRY|")] = true
		case strings.HasPrefix(line, "FILE|"):
			parts := strings.Split(line, "|")
			if len(parts) < 11 {
				return nil, syncErr(ReasonPathConflict)
			}
			st, err := parseStatFields(parts[2:10])
			if err != nil {
				return nil, err
			}
			snap.genFiles[parts[1]] = fileInfo{
				present: true,
				stat:    st,
				sha256:  strings.ToLower(strings.TrimSpace(parts[10])),
			}
		}
	}
	return snap, nil
}

func decodeMountPath(raw string) string {
	return reMountOctal.ReplaceAllStringFunc(raw, func(seq string) string {
		v, err := strconv.ParseUint(seq[1:], 8, 8)
		if err != nil {
			return seq
		}
		return string([]byte{byte(v)})
	})
}

func validateMountinfo(snap *remoteSnapshot, targetPath string) error {
	if snap.mountErr || len(snap.mountLines) == 0 {
		return syncErr(ReasonPathConflict)
	}
	mounts := make(map[string]bool, len(snap.mountLines))
	for _, line := range snap.mountLines {
		parts := strings.Split(line, " ")
		if len(parts) > 4 {
			mp := path.Clean(decodeMountPath(parts[4]))
			mounts[mp] = true
		}
	}
	if !mounts["/"] {
		return syncErr(ReasonPathConflict)
	}
	norm := path.Clean(targetPath)
	parent := path.Dir(norm)
	grandparent := path.Dir(parent)
	prefix := norm + "/"
	for mp := range mounts {
		if mp == norm || mp == parent || mp == grandparent || strings.HasPrefix(mp, prefix) {
			return syncErr(ReasonPathConflict)
		}
	}
	return nil
}

func checkAncestorStat(st fileStat) error {
	if st.Type != "directory" {
		return syncErr(ReasonPathConflict)
	}
	if st.UID != 0 {
		return syncErr(ReasonPathConflict)
	}
	if (st.Mode & 0o022) != 0 {
		return syncErr(ReasonPathConflict)
	}
	return nil
}

func checkPrivateDirStat(st fileStat, expectedDev uint64) error {
	if st.Type != "directory" || st.Dev != expectedDev || st.UID != 0 || st.GID != 0 || st.Mode != 0o700 {
		return syncErr(ReasonPathConflict)
	}
	return nil
}

func isRegularFileType(t string) bool {
	return t == "regular file" || t == "regular empty file"
}

func checkLockStat(st fileStat, expectedDev uint64) error {
	if !isRegularFileType(st.Type) || st.Dev != expectedDev || st.UID != 0 || st.GID != 0 || st.Nlink != 1 || st.Mode != 0o600 {
		return syncErr(ReasonPathConflict)
	}
	return nil
}

func checkRegularFileStat(st fileStat, expectedMode int, expectedDev uint64, maxBytes int64) error {
	if !isRegularFileType(st.Type) {
		return syncErr(ReasonPathConflict)
	}
	if st.Dev != expectedDev || st.UID != 0 || st.GID != 0 || st.Nlink != 1 {
		return syncErr(ReasonPathConflict)
	}
	if st.Mode != expectedMode {
		return syncErr(ReasonVerificationFailed)
	}
	if st.Size > maxBytes {
		return syncErr(ReasonVerificationFailed)
	}
	return nil
}

func validateAncestorsAndBase(snap *remoteSnapshot, managedRoot string) (uint64, error) {
	certBase := path.Join(managedRoot, "cert")
	expected := ancestorPaths(certBase)
	for _, anc := range expected {
		st, ok := snap.ancestors[anc]
		if !ok {
			return 0, syncErr(ReasonPathConflict)
		}
		if err := checkAncestorStat(st); err != nil {
			return 0, err
		}
	}
	baseStat := snap.ancestors[certBase]
	if err := checkPrivateDirStat(baseStat, baseStat.Dev); err != nil {
		return 0, err
	}
	return baseStat.Dev, nil
}

func validateOwnerRecord(snap *remoteSnapshot, expectedDev uint64, want ownerExpectation) (string, error) {
	m, ok := snap.metas[certOwnerFile]
	if !ok || !m.present {
		return "", syncErr(ReasonPathConflict)
	}
	if err := checkRegularFileStat(m.stat, 0o600, expectedDev, maxOwnerBytes); err != nil {
		return "", syncErr(ReasonPathConflict)
	}
	var rec ownerRecord
	if err := json.Unmarshal(m.raw, &rec); err != nil {
		return "", syncErr(ReasonPathConflict)
	}
	if rec.ManagerID != want.ManagerID ||
		rec.CertificateID != want.CertificateID ||
		rec.ServerID != want.ServerID ||
		rec.DirectoryName != want.DirectoryName ||
		rec.Directory != want.Directory {
		return "", syncErr(ReasonPathConflict)
	}
	if !safeSegment(rec.DirectoryIdentity) {
		return "", syncErr(ReasonPathConflict)
	}
	if want.DirectoryIdentity != "" && rec.DirectoryIdentity != want.DirectoryIdentity {
		return "", syncErr(ReasonPathConflict)
	}
	return rec.DirectoryIdentity, nil
}

func validatePublicLayout(snap *remoteSnapshot, expectedDev uint64) (string, map[string]string, error) {
	for _, name := range publicFileNames {
		li, ok := snap.links[name]
		if !ok || !li.present || li.stat.Type != "symbolic link" || li.target != ".current/"+name {
			return "", nil, syncErr(ReasonPathConflict)
		}
	}
	cur, ok := snap.links[".current"]
	if !ok || !cur.present || cur.stat.Type != "symbolic link" || !strings.HasPrefix(cur.target, ".versions/") {
		return "", nil, syncErr(ReasonPathConflict)
	}
	deliveryID := strings.TrimPrefix(cur.target, ".versions/")
	if strings.ContainsRune(deliveryID, '/') || !safeSegment(deliveryID) {
		return "", nil, syncErr(ReasonPathConflict)
	}
	if !snap.versionsPresent {
		return "", nil, syncErr(ReasonPathConflict)
	}
	if err := checkPrivateDirStat(snap.versionsStat, expectedDev); err != nil {
		return "", nil, err
	}
	if !snap.genPresent {
		return "", nil, syncErr(ReasonPathConflict)
	}
	if err := checkPrivateDirStat(snap.genStat, expectedDev); err != nil {
		return "", nil, err
	}
	hashes := make(map[string]string, len(publicFileNames))
	for _, name := range publicFileNames {
		fi, ok := snap.genFiles[name]
		if !ok || !fi.present {
			return "", nil, syncErr(ReasonPathConflict)
		}
		if err := checkRegularFileStat(fi.stat, publicFileModes[name], expectedDev, maxCertFileBytes); err != nil {
			return "", nil, err
		}
		if !reHexSHA256.MatchString(fi.sha256) {
			return "", nil, syncErr(ReasonVerificationFailed)
		}
		hashes[name] = fi.sha256
	}
	return deliveryID, hashes, nil
}

func readProofRecord(snap *remoteSnapshot, expectedDev uint64, name string) (*proofRecord, error) {
	m, ok := snap.metas[name]
	if !ok || !m.present {
		return nil, nil
	}
	if err := checkRegularFileStat(m.stat, 0o600, expectedDev, maxMetaFileBytes); err != nil {
		return nil, syncErr(ReasonPathConflict)
	}
	var rec proofRecord
	if err := json.Unmarshal(m.raw, &rec); err != nil {
		return nil, syncErr(ReasonPathConflict)
	}
	return &rec, nil
}

func readIntentRecord(snap *remoteSnapshot, expectedDev uint64) (*intentRecord, error) {
	m, ok := snap.metas[certIntentFile]
	if !ok || !m.present {
		return nil, nil
	}
	if err := checkRegularFileStat(m.stat, 0o600, expectedDev, maxMetaFileBytes); err != nil {
		return nil, syncErr(ReasonPathConflict)
	}
	var rec intentRecord
	if err := json.Unmarshal(m.raw, &rec); err != nil {
		return nil, syncErr(ReasonPathConflict)
	}
	return &rec, nil
}

func validateHistoryFor(snap *remoteSnapshot, expectedDev uint64, current string) ([]string, error) {
	rec, err := readProofRecord(snap, expectedDev, certHistoryFile)
	if err != nil || rec == nil {
		return nil, syncErr(ReasonPathConflict)
	}
	if len(rec.Deliveries) < 1 || len(rec.Deliveries) > 2 {
		return nil, syncErr(ReasonPathConflict)
	}
	for _, g := range rec.Deliveries {
		if !safeSegment(g) {
			return nil, syncErr(ReasonPathConflict)
		}
	}
	if rec.Deliveries[len(rec.Deliveries)-1] != current {
		return nil, syncErr(ReasonPathConflict)
	}
	return rec.Deliveries, nil
}

func checkAllowedDirEntries(entries map[string]bool) error {
	allowed := map[string]bool{
		certLockFile:    true,
		certHistoryFile: true,
		certOwnerFile:   true,
		certIntentFile:  true,
		".versions":     true,
		".current":      true,
	}
	for _, name := range publicFileNames {
		allowed[name] = true
	}
	for name := range entries {
		if !allowed[name] {
			return syncErr(ReasonPathConflict)
		}
	}
	return nil
}

func hashesEqual(a, b map[string]string) bool {
	if len(a) != len(publicFileNames) || len(b) != len(publicFileNames) {
		return false
	}
	for _, name := range publicFileNames {
		if a[name] == "" || a[name] != b[name] {
			return false
		}
	}
	return true
}

func stringSetEqual(set map[string]bool, list []string) bool {
	if len(set) != len(list) {
		return false
	}
	for _, item := range list {
		if !set[item] {
			return false
		}
	}
	return true
}

func (r *certRunner) verifyFreshFromRoot(ctx context.Context, req RemoteSyncRequest, expectedDev, expectedIno uint64, expectedID string, expectedHashes map[string]string) (*remoteSnapshot, error) {
	snap, err := r.inspectCertState(ctx, req.ManagedRoot, req.DirectoryName, false)
	if err != nil {
		return nil, err
	}
	if err := validateMountinfo(snap, req.Directory); err != nil {
		return nil, err
	}
	if snap.certBaseAbsent || snap.dirAbsent {
		return nil, syncErr(ReasonPathConflict)
	}
	baseDev, err := validateAncestorsAndBase(snap, req.ManagedRoot)
	if err != nil {
		return nil, err
	}
	if baseDev != expectedDev {
		return nil, syncErr(ReasonPathConflict)
	}
	if err := checkPrivateDirStat(snap.dirStat, expectedDev); err != nil {
		return nil, err
	}
	if expectedIno != 0 && snap.dirStat.Ino != expectedIno {
		return nil, syncErr(ReasonPathConflict)
	}
	if _, err := validateOwnerRecord(snap, expectedDev, ownerExpectation{
		ManagerID:         req.ManagerID,
		CertificateID:     req.CertificateID,
		ServerID:          req.ServerID,
		DirectoryName:     req.DirectoryName,
		Directory:         req.Directory,
		DirectoryIdentity: req.DirectoryIdentity,
	}); err != nil {
		return nil, err
	}
	delivery, hashes, err := validatePublicLayout(snap, expectedDev)
	if err != nil {
		return nil, err
	}
	if delivery != expectedID || !hashesEqual(hashes, expectedHashes) {
		return nil, syncErr(ReasonVerificationFailed)
	}
	return snap, nil
}

func (r *certRunner) createSFTPStage(ctx context.Context) (string, error) {
	script := `set -eu
umask 077
d=$(mktemp -d "${TMPDIR:-/tmp}/stackpier-cert-stage.XXXXXX")
chmod 0700 -- "$d"
install -m 0600 /dev/null "$d/privkey.pem"
printf '%s\n' "$d"
`
	res, err := r.execLoginSh(ctx, script)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", syncErr(ReasonTransferFailed)
	}
	dir := strings.TrimSpace(res.Stdout)
	if !strings.HasPrefix(dir, "/") || !strings.Contains(dir, "stackpier-cert-stage.") {
		return "", syncErr(ReasonTransferFailed)
	}
	return dir, nil
}

func (r *certRunner) cleanupSFTPStage(ctx context.Context, stageDir string) {
	if stageDir == "" || !strings.Contains(stageDir, "stackpier-cert-stage.") {
		return
	}
	_, _ = r.execLoginSh(ctx, "rm -rf -- "+shellQuote(stageDir))
}

func appendLockAcquire(sb *strings.Builder, lockPath string) {
	qLock := shellQuote(lockPath)
	sb.WriteString("if command -v flock >/dev/null 2>&1; then\n")
	sb.WriteString(fmt.Sprintf("  [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qLock))
	sb.WriteString(fmt.Sprintf("  (umask 077; touch -- %s) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qLock))
	sb.WriteString(fmt.Sprintf("  chown 0:0 -- %s && chmod 0600 -- %s || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qLock, qLock))
	sb.WriteString(fmt.Sprintf("  exec 9<%s\n", qLock))
	sb.WriteString("  flock -n 9 || { printf 'ERR|busy\\n'; exit 0; }\n")
	sb.WriteString("fi\n")
}

func appendInstallAndVerifyFiles(sb *strings.Builder, srcDir, dstDir string, expectedHashes map[string]string) {
	for _, name := range publicFileNames {
		mode := fmt.Sprintf("0%o", publicFileModes[name])
		qSrc := shellQuote(path.Join(srcDir, name))
		qDst := shellQuote(path.Join(dstDir, name))
		qHash := shellQuote(expectedHashes[name])
		sb.WriteString(fmt.Sprintf("[ ! -e %s ] && [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qDst, qDst))
		sb.WriteString(fmt.Sprintf("install -o 0 -g 0 -m %s -- %s %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n", mode, qSrc, qDst))
		sb.WriteString(fmt.Sprintf("set -- $(sha256sum -- %s 2>/dev/null) || { printf 'ERR|verification_failed\\n'; exit 0; }\n", qDst))
		sb.WriteString(fmt.Sprintf("[ \"${1:-}\" = %s ] || { printf 'ERR|verification_failed\\n'; exit 0; }\n", qHash))
	}
}

func appendAtomicWriteJSON(sb *strings.Builder, dir, name, opID string, rawJSON []byte) {
	qTmp := shellQuote(path.Join(dir, ".tmp-"+name+"-"+opID))
	qDst := shellQuote(path.Join(dir, name))
	b64 := base64.StdEncoding.EncodeToString(rawJSON)
	sb.WriteString(fmt.Sprintf("[ ! -e %s ] && [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qTmp, qTmp))
	sb.WriteString(fmt.Sprintf("(umask 077; printf '%%s' %s | base64 -d > %s) || { printf 'ERR|transfer_failed\\n'; exit 0; }\n", shellQuote(b64), qTmp))
	sb.WriteString(fmt.Sprintf("chown 0:0 -- %s && chmod 0600 -- %s && mv -f -- %s %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n", qTmp, qTmp, qTmp, qDst))
}

func checkScriptResult(res remote.CommandResult, err error) error {
	if err != nil {
		return err
	}
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.HasPrefix(line, "ERR|") {
			return syncErr(strings.TrimPrefix(line, "ERR|"))
		}
	}
	if res.ExitCode != 0 {
		if isPermissionStderr(res.Stderr) {
			return syncErr(ReasonPermissionDenied)
		}
		return syncErr(ReasonTransferFailed)
	}
	return nil
}

func (r *certRunner) stageFirstDelivery(ctx context.Context, req RemoteSyncRequest, sftpStageDir, stageName string, certDev uint64, ownerJSON, historyJSON []byte) error {
	certBase := path.Join(req.ManagedRoot, "cert")
	stagePath := path.Join(certBase, stageName)
	versionsPath := path.Join(stagePath, ".versions")
	genPath := path.Join(versionsPath, req.DeliveryID)

	var sb strings.Builder
	sb.WriteString("set -u\numask 022\n")
	appendLockAcquire(&sb, path.Join(certBase, createLockName(req.DirectoryName)))
	sb.WriteString(fmt.Sprintf("[ ! -e %s ] && [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(stagePath), shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("[ ! -e %s ] && [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(req.Directory), shellQuote(req.Directory)))
	sb.WriteString(fmt.Sprintf("mkdir -m 0700 -- %s && chown 0:0 -- %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n", shellQuote(stagePath), shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("sdev=$(stat -c '%%d' -- %s 2>/dev/null) || sdev=''\n", shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("[ \"$sdev\" = %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(strconv.FormatUint(certDev, 10))))

	appendAtomicWriteJSON(&sb, stagePath, certOwnerFile, req.OperationID, ownerJSON)
	sb.WriteString(fmt.Sprintf("mkdir -m 0700 -- %s && chown 0:0 -- %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n", shellQuote(versionsPath), shellQuote(versionsPath)))
	sb.WriteString(fmt.Sprintf("mkdir -m 0700 -- %s && chown 0:0 -- %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n", shellQuote(genPath), shellQuote(genPath)))
	appendInstallAndVerifyFiles(&sb, sftpStageDir, genPath, req.ExpectedHashes)
	// Wipe SFTP temp dir immediately after moving into root:root 0700 candidate.
	sb.WriteString(fmt.Sprintf("rm -rf -- %s || true\n", shellQuote(sftpStageDir)))

	sb.WriteString(fmt.Sprintf("ln -s -- %s %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n",
		shellQuote(".versions/"+req.DeliveryID), shellQuote(path.Join(stagePath, ".current"))))
	for _, name := range publicFileNames {
		sb.WriteString(fmt.Sprintf("ln -s -- %s %s || { printf 'ERR|transfer_failed\\n'; exit 0; }\n",
			shellQuote(".current/"+name), shellQuote(path.Join(stagePath, name))))
	}
	appendAtomicWriteJSON(&sb, stagePath, certHistoryFile, req.OperationID, historyJSON)
	sb.WriteString("printf 'OK\\n'\n")

	res, err := r.execPrivSh(ctx, sb.String())
	return checkScriptResult(res, err)
}

func (r *certRunner) commitFirstDelivery(ctx context.Context, req RemoteSyncRequest, stageName string, certDev uint64) (uint64, error) {
	certBase := path.Join(req.ManagedRoot, "cert")
	stagePath := path.Join(certBase, stageName)

	var sb strings.Builder
	sb.WriteString("set -u\numask 022\n")
	appendLockAcquire(&sb, path.Join(certBase, createLockName(req.DirectoryName)))
	sb.WriteString(fmt.Sprintf("[ -d %s ] && [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(stagePath), shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("st=$(stat -c '%%u|%%g|%%a|%%d|%%i' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("case \"$st\" in 0\\|0\\|700\\|%d\\|*) ino=${st##*|} ;; *) printf 'ERR|path_conflict\\n'; exit 0 ;; esac\n", certDev))
	sb.WriteString(fmt.Sprintf("[ ! -e %s ] && [ ! -L %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(req.Directory), shellQuote(req.Directory)))
	sb.WriteString(fmt.Sprintf("mv -T -- %s %s || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(stagePath), shellQuote(req.Directory)))
	sb.WriteString("printf 'COMMITTED|%s\\n' \"$ino\"\n")

	res, err := r.execPrivSh(ctx, sb.String())
	if err := checkScriptResult(res, err); err != nil {
		return 0, err
	}
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.HasPrefix(line, "COMMITTED|") {
			ino, err := strconv.ParseUint(strings.TrimPrefix(line, "COMMITTED|"), 10, 64)
			if err == nil {
				return ino, nil
			}
		}
	}
	return 0, syncErr(ReasonTransferFailed)
}

func (r *certRunner) removeFirstStage(ctx context.Context, req RemoteSyncRequest, stageName string, certDev uint64) error {
	certBase := path.Join(req.ManagedRoot, "cert")
	stagePath := path.Join(certBase, stageName)

	var sb strings.Builder
	sb.WriteString("set -u\n")
	sb.WriteString(fmt.Sprintf("if [ ! -e %s ] && [ ! -L %s ]; then exit 0; fi\n", shellQuote(stagePath), shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("st=$(stat -c '%%F|%%u|%%g|%%a|%%d' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(stagePath)))
	sb.WriteString(fmt.Sprintf("[ \"$st\" = %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(fmt.Sprintf("directory|0|0|700|%d", certDev))))
	// Remove only expected stage layout (never blind rm -rf on unknown entries).
	genPath := path.Join(stagePath, ".versions", req.DeliveryID)
	for _, name := range publicFileNames {
		fp := path.Join(genPath, name)
		sb.WriteString(fmt.Sprintf("[ -f %s ] && [ ! -L %s ] && rm -f -- %s\n", shellQuote(fp), shellQuote(fp), shellQuote(fp)))
	}
	sb.WriteString(fmt.Sprintf("[ -d %s ] && [ ! -L %s ] && rmdir -- %s\n", shellQuote(genPath), shellQuote(genPath), shellQuote(genPath)))
	vPath := path.Join(stagePath, ".versions")
	sb.WriteString(fmt.Sprintf("[ -d %s ] && [ ! -L %s ] && rmdir -- %s\n", shellQuote(vPath), shellQuote(vPath), shellQuote(vPath)))
	for _, name := range append([]string{".current", certOwnerFile, certHistoryFile}, publicFileNames...) {
		p := path.Join(stagePath, name)
		sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then rm -f -- %s; fi\n", shellQuote(p), shellQuote(p), shellQuote(p)))
	}
	sb.WriteString(fmt.Sprintf("rmdir -- %s || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(stagePath)))
	sb.WriteString("printf 'OK\\n'\n")

	res, err := r.execPrivSh(ctx, sb.String())
	return checkScriptResult(res, err)
}

func (r *certRunner) prepareExistingCandidate(ctx context.Context, req RemoteSyncRequest, sftpStageDir string, certDev uint64, intentJSON []byte) error {
	versionsPath := path.Join(req.Directory, ".versions")
	genPath := path.Join(versionsPath, req.DeliveryID)

	var sb strings.Builder
	sb.WriteString("set -u\numask 022\n")
	appendLockAcquire(&sb, path.Join(req.Directory, certLockFile))
	appendAtomicWriteJSON(&sb, req.Directory, certIntentFile, req.OperationID, intentJSON)
	sb.WriteString(fmt.Sprintf("vst=$(stat -c '%%F|%%u|%%g|%%a|%%d' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(versionsPath)))
	sb.WriteString(fmt.Sprintf("[ \"$vst\" = %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(fmt.Sprintf("directory|0|0|700|%d", certDev))))
	sb.WriteString(fmt.Sprintf("mkdir -m 0700 -- %s && chown 0:0 -- %s || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(genPath), shellQuote(genPath)))
	appendInstallAndVerifyFiles(&sb, sftpStageDir, genPath, req.ExpectedHashes)
	sb.WriteString(fmt.Sprintf("rm -rf -- %s || true\n", shellQuote(sftpStageDir)))
	sb.WriteString("printf 'OK\\n'\n")

	res, err := r.execPrivSh(ctx, sb.String())
	return checkScriptResult(res, err)
}

func (r *certRunner) switchCurrent(ctx context.Context, req RemoteSyncRequest, targetDeliveryID string, expectedHashes map[string]string, certDev uint64) error {
	versionsPath := path.Join(req.Directory, ".versions")
	genPath := path.Join(versionsPath, targetDeliveryID)
	tmpLink := path.Join(req.Directory, ".current.next-"+req.OperationID)
	curLink := path.Join(req.Directory, ".current")

	var sb strings.Builder
	sb.WriteString("set -u\numask 022\n")
	appendLockAcquire(&sb, path.Join(req.Directory, certLockFile))
	sb.WriteString(fmt.Sprintf("gst=$(stat -c '%%F|%%u|%%g|%%a|%%d' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(genPath)))
	sb.WriteString(fmt.Sprintf("[ \"$gst\" = %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(fmt.Sprintf("directory|0|0|700|%d", certDev))))
	for _, name := range publicFileNames {
		fp := path.Join(genPath, name)
		mode := fmt.Sprintf("%o", publicFileModes[name])
		sb.WriteString(fmt.Sprintf("fst=$(stat -c '%%F|%%u|%%g|%%a|%%d|%%h' -- %s 2>/dev/null) || { printf 'ERR|verification_failed\\n'; exit 0; }\n", shellQuote(fp)))
		sb.WriteString(fmt.Sprintf("case \"$fst\" in 'regular file|0|0|%s|%d|1'|'regular empty file|0|0|%s|%d|1') ;; *) printf 'ERR|verification_failed\\n'; exit 0 ;; esac\n", mode, certDev, mode, certDev))
		sb.WriteString(fmt.Sprintf("set -- $(sha256sum -- %s 2>/dev/null) || { printf 'ERR|verification_failed\\n'; exit 0; }\n", shellQuote(fp)))
		sb.WriteString(fmt.Sprintf("[ \"${1:-}\" = %s ] || { printf 'ERR|verification_failed\\n'; exit 0; }\n", shellQuote(expectedHashes[name])))
	}
	sb.WriteString(fmt.Sprintf("rm -f -- %s || true\n", shellQuote(tmpLink)))
	sb.WriteString(fmt.Sprintf("ln -s -- %s %s || { printf 'ERR|switch_failed\\n'; exit 0; }\n", shellQuote(".versions/"+targetDeliveryID), shellQuote(tmpLink)))
	sb.WriteString(fmt.Sprintf("mv -Tf -- %s %s || { rm -f -- %s || true; printf 'ERR|switch_failed\\n'; exit 0; }\n", shellQuote(tmpLink), shellQuote(curLink), shellQuote(tmpLink)))
	sb.WriteString("printf 'OK\\n'\n")

	res, err := r.execPrivSh(ctx, sb.String())
	return checkScriptResult(res, err)
}

func (r *certRunner) finishIntent(ctx context.Context, req RemoteSyncRequest, snap *remoteSnapshot, certDev uint64, current string, intent intentRecord) error {
	if !safeSegment(intent.DeliveryID) || !safeSegment(intent.PreviousDeliveryID) || !safeSegment(intent.OperationID) {
		return syncErr(ReasonPathConflict)
	}
	if current != intent.DeliveryID && current != intent.PreviousDeliveryID {
		return syncErr(ReasonPathConflict)
	}

	histRec, err := readProofRecord(snap, certDev, certHistoryFile)
	if err != nil || histRec == nil {
		return syncErr(ReasonPathConflict)
	}
	var history []string
	if current == intent.DeliveryID && len(histRec.Deliveries) == 2 &&
		histRec.Deliveries[0] == intent.PreviousDeliveryID && histRec.Deliveries[1] == intent.DeliveryID {
		history, err = validateHistoryFor(snap, certDev, intent.DeliveryID)
	} else {
		history, err = validateHistoryFor(snap, certDev, intent.PreviousDeliveryID)
	}
	if err != nil {
		return err
	}

	keepList := history
	if current == intent.DeliveryID {
		keepList = []string{intent.PreviousDeliveryID, intent.DeliveryID}
	}
	keepSet := make(map[string]bool, len(keepList))
	for _, g := range keepList {
		keepSet[g] = true
	}
	allowedSet := make(map[string]bool, len(history)+2)
	for _, g := range history {
		allowedSet[g] = true
	}
	allowedSet[intent.DeliveryID] = true
	for g := range keepSet {
		allowedSet[g] = true
	}

	// Refuse if any unknown/foreign directory exists in .versions/.
	var toRemove []string
	for name := range snap.versionEntries {
		if !allowedSet[name] {
			return syncErr(ReasonPathConflict)
		}
		if !keepSet[name] {
			if !safeSegment(name) {
				return syncErr(ReasonPathConflict)
			}
			toRemove = append(toRemove, name)
		}
	}
	sort.Strings(toRemove)

	var historyJSON []byte
	if current == intent.DeliveryID {
		historyJSON, err = json.Marshal(proofRecord{
			DeliveryID:  intent.DeliveryID,
			OperationID: intent.OperationID,
			Deliveries:  keepList,
		})
		if err != nil {
			return err
		}
	}

	versionsPath := path.Join(req.Directory, ".versions")
	var sb strings.Builder
	sb.WriteString("set -u\numask 022\n")
	appendLockAcquire(&sb, path.Join(req.Directory, certLockFile))
	for _, gen := range toRemove {
		gdir := path.Join(versionsPath, gen)
		qGdir := shellQuote(gdir)
		sb.WriteString(fmt.Sprintf("gst=$(stat -c '%%F|%%u|%%g|%%a|%%d' -- %s 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qGdir))
		sb.WriteString(fmt.Sprintf("[ \"$gst\" = %s ] || { printf 'ERR|path_conflict\\n'; exit 0; }\n", shellQuote(fmt.Sprintf("directory|0|0|700|%d", certDev))))
		// Verify no foreign files exist inside generation before removing.
		sb.WriteString(fmt.Sprintf("for p in %s/* %s/.[!.]* %s/..?*; do\n", qGdir, qGdir, qGdir))
		sb.WriteString("  [ -e \"$p\" ] || [ -L \"$p\" ] || continue\n")
		sb.WriteString("  b=${p##*/}\n")
		sb.WriteString("  case \"$b\" in\n")
		sb.WriteString("    fullchain.pem|cert.pem|chain.pem) want=644 ;;\n")
		sb.WriteString("    privkey.pem) want=600 ;;\n")
		sb.WriteString("    *) printf 'ERR|path_conflict\\n'; exit 0 ;;\n")
		sb.WriteString("  esac\n")
		sb.WriteString("  fst=$(stat -c '%F|%u|%g|%a|%d|%h' -- \"$p\" 2>/dev/null) || { printf 'ERR|path_conflict\\n'; exit 0; }\n")
		sb.WriteString(fmt.Sprintf("  case \"$fst\" in \"regular file|0|0|$want|%d|1\"|\"regular empty file|0|0|$want|%d|1\") ;; *) printf 'ERR|path_conflict\\n'; exit 0 ;; esac\n", certDev, certDev))
		sb.WriteString("done\n")
		for _, fn := range publicFileNames {
			fp := path.Join(gdir, fn)
			sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then rm -f -- %s || { printf 'ERR|transfer_failed\\n'; exit 0; }; fi\n", shellQuote(fp), shellQuote(fp), shellQuote(fp)))
		}
		sb.WriteString(fmt.Sprintf("rmdir -- %s || { printf 'ERR|path_conflict\\n'; exit 0; }\n", qGdir))
	}
	if len(historyJSON) > 0 {
		appendAtomicWriteJSON(&sb, req.Directory, certHistoryFile, intent.OperationID, historyJSON)
	}
	qIntent := shellQuote(path.Join(req.Directory, certIntentFile))
	sb.WriteString(fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then rm -f -- %s || { printf 'ERR|transfer_failed\\n'; exit 0; }; fi\n", qIntent, qIntent, qIntent))
	sb.WriteString("printf 'OK\\n'\n")

	res, err := r.execPrivSh(ctx, sb.String())
	return checkScriptResult(res, err)
}
