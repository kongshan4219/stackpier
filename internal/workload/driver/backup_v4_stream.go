package driver

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/remote"
)

const BackupProtocolV4Stream = "v4_stream"

// BackupManifestFilename is the deterministic TSV manifest emitted on the
// target host in v4_stream mode instead of creating a full archive.tar.gz.
const BackupManifestFilename = "export-manifest.tsv"

const manifestEntryScriptV4 = `for p in "$@"; do
  rel=${p#./}
  if [ -d "$p" ]; then
    mode=$(stat -c '%a' -- "$p") || exit 255
    printf 'directory\t%s\t0\t-\t%s\n' "$mode" "$rel"
  elif [ -f "$p" ]; then
    mode=$(stat -c '%a' -- "$p") || exit 255
    sz=$(stat -c '%s' -- "$p") || exit 255
    sha_out=$(sha256sum -- "$p") || exit 255
    sha=${sha_out%% *}
    [ "${#sha}" -eq 64 ] || exit 255
    printf 'file\t%s\t%s\t%s\t%s\n' "$mode" "$sz" "$sha" "$rel"
  else
    exit 255
  fi
done`

// buildBackupRunnerScriptV4 runs backup.sh, selects either the non-empty
// per-run EXPORT_DIR or the persistent CACHE_DATA_DIR (holding .archive-lock
// until AckBackupCleanup), validates every entry, and emits export-manifest.tsv
// + receipt.json without creating an archive.tar.gz on the target host.
// All shell constructs are strictly POSIX /bin/sh (Debian dash) compatible.
func buildBackupRunnerScriptV4(projectDir, workDir, exportDir, receiptPath, attemptID string, maxBytes int64, maxEntries int, cacheDirs ...string) string {
	cacheDataDir := ""
	cacheLockFile := ""
	if len(cacheDirs) > 0 {
		cacheDataDir = cacheDirs[0]
	}
	if len(cacheDirs) > 1 {
		cacheLockFile = cacheDirs[1]
	}
	manifestPath := path.Join(workDir, BackupManifestFilename)
	return fmt.Sprintf(`#!/bin/sh
set -u
export LC_ALL=C

PROJECT_DIR=%s
WORK_DIR=%s
EXPORT_DIR=%s
CACHE_DATA_DIR=%s
CACHE_LOCK_FILE=%s
MANIFEST_PATH=%s
RECEIPT_PATH=%s
ATTEMPT_ID=%s
SCRIPT_PATH="$PROJECT_DIR/%s"
MAX_BYTES=%d
MAX_ENTRIES=%d
SRC_DIR="$EXPORT_DIR"
SOURCE_KIND="export"
USING_CACHE=0

release_cache_lock() {
  if [ -n "$CACHE_LOCK_FILE" ] && [ "$USING_CACHE" -eq 1 ]; then
    cur=$(cat -- "$CACHE_LOCK_FILE" 2>/dev/null || echo "")
    if [ "$cur" = "$ATTEMPT_ID" ]; then
      rm -f -- "$CACHE_LOCK_FILE"
    fi
  fi
}

mark_phase() {
  marker=$(mktemp "$WORK_DIR/.phase.XXXXXXXX") || return 0
  chmod 600 "$marker" && mv -Tf -- "$marker" "$WORK_DIR/progress.$1" || rm -f -- "$marker"
}

write_fail() {
  reason="$1"
  release_cache_lock
  tmp="$RECEIPT_PATH.tmp.$$"
  umask 077
  printf '{"status":"failed","protocol":"v4_stream","reason":"%%s"}\n' "$reason" > "$tmp" && mv -Tf -- "$tmp" "$RECEIPT_PATH"
  exit 1
}

mark_phase script
if [ ! -f "$SCRIPT_PATH" ] || [ -L "$SCRIPT_PATH" ]; then
  write_fail "unsafe_script"
fi

if [ -x "$SCRIPT_PATH" ] && [ "$(head -c 2 -- "$SCRIPT_PATH" 2>/dev/null)" = "#!" ]; then
  "$SCRIPT_PATH" >/dev/null 2>&1
  rc=$?
else
  /bin/sh "$SCRIPT_PATH" >/dev/null 2>&1
  rc=$?
fi

if [ "$rc" -ne 0 ]; then
  write_fail "export_failed"
fi

mark_phase validate
if [ ! -d "$EXPORT_DIR" ] || [ -L "$EXPORT_DIR" ]; then
  write_fail "unsafe_entry"
fi
export_count=$(find "$EXPORT_DIR" -mindepth 1 2>/dev/null | wc -l | tr -d ' ')
if [ -z "$export_count" ] || [ "$export_count" -eq 0 ]; then
  if [ -n "$CACHE_DATA_DIR" ]; then
    if [ ! -d "$CACHE_DATA_DIR" ] || [ -L "$CACHE_DATA_DIR" ]; then
      write_fail "unsafe_entry"
    fi
    SRC_DIR="$CACHE_DATA_DIR"
    SOURCE_KIND="cache"
    USING_CACHE=1
    if [ -n "$CACHE_LOCK_FILE" ]; then
      umask 077
      if ! (set -C; printf '%%s\n' "$ATTEMPT_ID" > "$CACHE_LOCK_FILE") 2>/dev/null; then
        write_fail "cache_busy"
      fi
    fi
  else
    write_fail "empty_backup"
  fi
fi

# Reject symlinks, device nodes, FIFOs, sockets, and hard-linked files.
if find "$SRC_DIR" -mindepth 1 \( -type l -o -type b -o -type c -o -type p -o -type s \) -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi
if find "$SRC_DIR" -mindepth 1 -type f -links +1 -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi
if find "$SRC_DIR" -mindepth 1 ! -type f ! -type d -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi

entry_count=$(find "$SRC_DIR" -mindepth 1 2>/dev/null | wc -l | tr -d ' ')
if [ -z "$entry_count" ] || [ "$entry_count" -eq 0 ]; then
  write_fail "empty_backup"
fi
if [ "$entry_count" -gt "$MAX_ENTRIES" ]; then
  write_fail "entry_limit"
fi

# Reject filenames containing tab, CR, LF, or backslash (pure POSIX /bin/sh).
TAB=$(printf '\t')
CR=$(printf '\r')
NL='
'
if find "$SRC_DIR" -mindepth 1 \( -name "*$TAB*" -o -name "*$CR*" -o -name "*$NL*" -o -name '*\\*' \) -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi

uncompressed_size=$(find "$SRC_DIR" -mindepth 1 -type f -exec stat -c '%%s' {} + 2>/dev/null | awk '{s+=$1} END {print s+0}')
if [ -z "$uncompressed_size" ] || [ "$uncompressed_size" -gt "$MAX_BYTES" ]; then
  write_fail "size_limit"
fi

mark_phase digest
tmp_manifest="$MANIFEST_PATH.tmp.$$"
tmp_list="$MANIFEST_PATH.list.$$"
umask 077
: > "$tmp_manifest" || write_fail "export_failed"
if ! (cd -- "$SRC_DIR" && find . -mindepth 1 -print0) > "$tmp_list.raw"; then
  rm -f -- "$tmp_list.raw" "$tmp_manifest"
  write_fail "export_failed"
fi
if ! LC_ALL=C sort -z < "$tmp_list.raw" > "$tmp_list"; then
  rm -f -- "$tmp_list.raw" "$tmp_list" "$tmp_manifest"
  write_fail "export_failed"
fi
rm -f -- "$tmp_list.raw"
(cd -- "$SRC_DIR" && xargs -0 -r /bin/sh -c %s _ < "$tmp_list") > "$tmp_manifest"
mrc=$?
rm -f -- "$tmp_list"
if [ "$mrc" -ne 0 ]; then
  rm -f -- "$tmp_manifest"
  write_fail "export_failed"
fi

manifest_size=$(stat -c '%%s' -- "$tmp_manifest" 2>/dev/null || echo "")
manifest_sha=$(sha256sum -- "$tmp_manifest" 2>/dev/null | awk '{print $1}')
if [ -z "$manifest_size" ] || [ "$manifest_size" -le 0 ] || [ "${#manifest_sha}" -ne 64 ]; then
  rm -f -- "$tmp_manifest"
  write_fail "export_failed"
fi

if ! mv -Tf -- "$tmp_manifest" "$MANIFEST_PATH"; then
  rm -f -- "$tmp_manifest"
  write_fail "export_failed"
fi

# Note: when USING_CACHE=1 we deliberately KEEP CACHE_DATA_DIR and KEEP
# CACHE_LOCK_FILE held until the control plane completes streaming and calls
# AckBackupCleanup.
tmp_receipt="$RECEIPT_PATH.tmp.$$"
printf '{"status":"sealed","protocol":"v4_stream","source_kind":"%%s","source_dir":"%%s","manifest_sha256":"%%s","manifest_size":%%s,"uncompressed_size":%%s,"entry_count":%%s}\n' \
  "$SOURCE_KIND" "$SRC_DIR" "$manifest_sha" "$manifest_size" "$uncompressed_size" "$entry_count" > "$tmp_receipt" && mv -Tf -- "$tmp_receipt" "$RECEIPT_PATH" || {
  rm -f -- "$tmp_receipt"
  release_cache_lock
  exit 1
}
`, ShellQuote(projectDir), ShellQuote(workDir), ShellQuote(exportDir), ShellQuote(cacheDataDir), ShellQuote(cacheLockFile), ShellQuote(manifestPath), ShellQuote(receiptPath), ShellQuote(attemptID), backupScriptFilename, maxBytes, maxEntries, ShellQuote(manifestEntryScriptV4))
}

func parseExportManifestV4(raw []byte, maxBytes int64, maxEntries int) ([]backup.Entry, int64, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var entries []backup.Entry
	var total int64
	seen := map[string]bool{}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) != 5 {
			return nil, 0, errInvalidBackupArchive
		}
		kind, modeStr, sizeStr, sha, rel := parts[0], parts[1], parts[2], parts[3], parts[4]
		if rel == "" || rel == "." || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, "\\\x00\r\n") {
			return nil, 0, errInvalidBackupArchive
		}
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return nil, 0, errInvalidBackupArchive
			}
		}
		if seen[rel] {
			return nil, 0, errInvalidBackupArchive
		}
		seen[rel] = true
		modeVal, err := strconv.ParseUint(modeStr, 8, 32)
		if err != nil {
			return nil, 0, errInvalidBackupArchive
		}
		sz, err := strconv.ParseInt(sizeStr, 10, 64)
		if err != nil || sz < 0 {
			return nil, 0, errInvalidBackupArchive
		}
		switch kind {
		case "directory":
			if sz != 0 || sha != "-" {
				return nil, 0, errInvalidBackupArchive
			}
			entries = append(entries, backup.Entry{
				Path: rel,
				Type: "directory",
				Mode: uint32(modeVal & 0o777),
			})
		case "file":
			if !isBackupHexDigest(sha) {
				return nil, 0, errInvalidBackupArchive
			}
			if maxBytes > 0 && sz > maxBytes-total {
				return nil, 0, errInvalidBackupArchive
			}
			total += sz
			entries = append(entries, backup.Entry{
				Path:   rel,
				Type:   "file",
				Size:   sz,
				SHA256: sha,
				Mode:   uint32(modeVal & 0o777),
			})
		default:
			return nil, 0, errInvalidBackupArchive
		}
		if maxEntries > 0 && len(entries) > maxEntries {
			return nil, 0, errInvalidBackupArchive
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, err
	}
	if len(entries) == 0 {
		return nil, 0, errInvalidBackupArchive
	}
	slices.SortFunc(entries, func(a, b backup.Entry) int { return strings.Compare(a.Path, b.Path) })
	return entries, total, nil
}

// FetchBackupManifestV4 reads and verifies work/export-manifest.tsv produced
// by buildBackupRunnerScriptV4.
func (d *SystemdDriver) FetchBackupManifestV4(ctx context.Context, ref WorkloadRef, req BackupFetchRequest, maxEntries int) ([]backup.Entry, error) {
	root, err := req.validate(ref)
	if err != nil {
		return nil, err
	}
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return nil, err
	}
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return nil, mapRemoteError(err)
	}
	if err := r.verifyBackupIdentity(ctx, root, req.Identity); err != nil {
		return nil, mapRemoteError(err)
	}
	_, _, intentPath, _, _, workDir, _, _, _ := backupAttemptPaths(root, req.AttemptID)
	if err := r.verifyBackupIntent(ctx, intentPath, req.AttemptID, req.RequestID, req.Identity, req.ApprovalDigest, req.ReleaseTask, req.Version, req.Revision); err != nil {
		return nil, err
	}
	manifestPath := path.Join(workDir, BackupManifestFilename)
	raw, found, err := r.readFile(ctx, manifestPath)
	if err != nil {
		return nil, mapRemoteError(err)
	}
	if !found || int64(len(raw)) != req.ArchiveSize {
		return nil, errInvalidBackupArchive
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != req.ArchiveSHA {
		return nil, errInvalidBackupArchive
	}
	entries, _, err := parseExportManifestV4(raw, req.MaxBytes, maxEntries)
	return entries, err
}

func allowedV4SourceDir(exportDir, cacheRoot, workloadID, sourceDir string) bool {
	if sourceDir == exportDir {
		return true
	}
	if cacheRoot != "" && workloadID != "" && sourceDir == path.Join(cacheRoot, workloadID, "data") {
		return true
	}
	return false
}

// StreamRemoteV4 streams sourceDir over a single SSH uncompressed tar pipe
// directly into emit without staging a full archive on either host.
func (d *SystemdDriver) StreamRemoteV4(ctx context.Context, ref WorkloadRef, req BackupFetchRequest, entries []backup.Entry, sourceDir string, idle time.Duration, emit func(backup.Entry, io.Reader) error) error {
	root, err := req.validate(ref)
	if err != nil {
		return err
	}
	streamExec, ok := d.exec.(remote.SplitStreamExecutor)
	if !ok {
		return errors.New("remote stream channel unavailable")
	}
	_, _, _, _, _, _, exportDir, _, _ := backupAttemptPaths(root, req.AttemptID)
	if !allowedV4SourceDir(exportDir, req.CacheRoot, req.WorkloadID, sourceDir) {
		return errInvalidBackupArchive
	}
	expected := make(map[string]backup.Entry, len(entries))
	for _, e := range entries {
		expected[e.Path] = e
	}
	seen := make(map[string]bool, len(entries))

	if idle > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer := time.AfterFunc(idle, cancel)
		defer timer.Stop()
		pr, pw := io.Pipe()
		errCh := make(chan error, 1)
		go func() {
			defer pw.Close()
			cmd := cLocaleCmd("tar -cf - -C " + ShellQuote(sourceDir) + " -- .")
			w := &backupProgressWriter{dst: pw, timer: timer, idle: idle}
			_, code, execErr := streamExec.ExecStreamSplit(ctx, ref.Target, cmd, w, io.Discard, 4096)
			if execErr != nil {
				errCh <- mapRemoteError(execErr)
				_ = pw.CloseWithError(execErr)
				return
			}
			if code != 0 {
				errCh <- errInvalidBackupArchive
				_ = pw.CloseWithError(errInvalidBackupArchive)
				return
			}
			errCh <- nil
		}()
		consumeErr := consumeTarStreamV4(ctx, pr, expected, seen, emit)
		_ = pr.Close()
		streamErr := <-errCh
		if consumeErr != nil {
			return consumeErr
		}
		if streamErr != nil {
			return streamErr
		}
	} else {
		pr, pw := io.Pipe()
		errCh := make(chan error, 1)
		go func() {
			defer pw.Close()
			cmd := cLocaleCmd("tar -cf - -C " + ShellQuote(sourceDir) + " -- .")
			_, code, execErr := streamExec.ExecStreamSplit(ctx, ref.Target, cmd, pw, io.Discard, 4096)
			if execErr != nil {
				errCh <- mapRemoteError(execErr)
				_ = pw.CloseWithError(execErr)
				return
			}
			if code != 0 {
				errCh <- errInvalidBackupArchive
				_ = pw.CloseWithError(errInvalidBackupArchive)
				return
			}
			errCh <- nil
		}()
		consumeErr := consumeTarStreamV4(ctx, pr, expected, seen, emit)
		_ = pr.Close()
		streamErr := <-errCh
		if consumeErr != nil {
			return consumeErr
		}
		if streamErr != nil {
			return streamErr
		}
	}
	if len(seen) != len(expected) {
		return errInvalidBackupArchive
	}
	return nil
}

func consumeTarStreamV4(ctx context.Context, r io.Reader, expected map[string]backup.Entry, seen map[string]bool, emit func(backup.Entry, io.Reader) error) error {
	tr := tar.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// archive/tar stops at the logical end marker, but GNU tar pads
			// the final physical record. Consume it before the SSH/FIFO
			// writer is closed, and reject any non-padding trailing data.
			return drainTarPaddingV4(ctx, r)
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		name = strings.TrimSuffix(name, "/")
		if name == "" || name == "." {
			continue
		}
		want, ok := expected[name]
		if !ok || seen[name] {
			return errInvalidBackupArchive
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if want.Type != "directory" {
				return errInvalidBackupArchive
			}
			seen[name] = true
			if err := emit(want, bytes.NewReader(nil)); err != nil {
				return err
			}
		case tar.TypeReg:
			if want.Type != "file" || hdr.Size != want.Size {
				return errInvalidBackupArchive
			}
			seen[name] = true
			if err := emit(want, io.LimitReader(tr, want.Size+1)); err != nil {
				return err
			}
		default:
			return errInvalidBackupArchive
		}
	}
}

// drainTarPaddingV4 consumes the remaining physical stream with bounded
// memory. Accept only whole zero-filled tar blocks, not a second archive or
// arbitrary trailing data. GNU tar's default record size is 10 KiB.
func drainTarPaddingV4(ctx context.Context, r io.Reader) error {
	var buf [32 * 1024]byte
	var total int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.Read(buf[:])
		total += n
		// Allow up to 1 MiB of record padding (well beyond the default).
		if total > 1<<20 {
			return errInvalidBackupArchive
		}
		for _, b := range buf[:n] {
			if b != 0 {
				return errInvalidBackupArchive
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if total%512 != 0 {
					return errInvalidBackupArchive
				}
				return ctx.Err()
			}
			return err
		}
	}
}

func buildLocalProbeStatCmd(probeRemote string, cpUID, cpGID int) string {
	qp := ShellQuote(probeRemote)
	if cpUID > 0 && cpGID >= 0 {
		return fmt.Sprintf("chown %d:%d -- %s && chmod 0600 -- %s && stat -c '%%d:%%i' -- %s", cpUID, cpGID, qp, qp, qp)
	}
	return "stat -c '%d:%i' -- " + qp
}

func buildLocalFIFOCreateCmd(fifoRemote string, cpUID, cpGID int) string {
	qf := ShellQuote(fifoRemote)
	return fmt.Sprintf("rm -f -- %s && mkfifo -m 0600 -- %s && chown %d:%d -- %s && stat -c '%%d:%%i' -- %s", qf, qf, cpUID, cpGID, qf, qf)
}

func buildLocalFIFOWriteCmd(sourceDir, fifoRemote string) string {
	return cLocaleCmd("tar -cf - -C " + ShellQuote(sourceDir) + " -- . > " + ShellQuote(fifoRemote))
}

type fifoOpenResult struct {
	file *os.File
	err  error
}

// A successful writer can finish before the reader goroutine publishes its
// open result. Keep waiting for the reader in that case, rather than dropping
// buffered archive bytes. Return the writer channel only if it is still pending.
func waitForLocalFIFOOpen(ctx context.Context, openCh <-chan fifoOpenResult, writerCh <-chan error) (fifoOpenResult, <-chan error, error) {
	for {
		select {
		case res := <-openCh:
			return res, writerCh, nil
		case err := <-writerCh:
			if err != nil {
				return fifoOpenResult{}, nil, err
			}
			writerCh = nil
		case <-ctx.Done():
			return fifoOpenResult{}, writerCh, ctx.Err()
		}
	}
}

func waitUnblockFIFOOpen(fifoLocal string, openCh <-chan fifoOpenResult) {
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		unblockLocalFIFO(fifoLocal)
		select {
		case res := <-openCh:
			if res.file != nil {
				_ = res.file.Close()
			}
			return
		case <-deadline.C:
			return
		case <-ticker.C:
		}
	}
}

func streamLocalViaFIFO(ctx context.Context, r *systemdProjectRunner, attemptDir, sourceDir string, cpUID, cpGID int, entries []backup.Entry, emit func(backup.Entry, io.Reader) error) error {
	fifoRemote := path.Join(attemptDir, ".local-stream.fifo")
	fifoLocal := filepath.FromSlash(fifoRemote)
	createRes, err := r.execPrivSh(ctx, buildLocalFIFOCreateCmd(fifoRemote, cpUID, cpGID))
	defer func() {
		_, _ = r.execPrivSh(context.WithoutCancel(ctx), "rm -f -- "+ShellQuote(fifoRemote))
	}()
	if err != nil || createRes.ExitCode != 0 {
		return ErrLocalStreamChallengeFailed
	}
	remoteFifoID := strings.TrimSpace(createRes.Stdout)
	localFifoID, err := localPathDeviceInode(fifoLocal, true)
	if err != nil || remoteFifoID == "" || localFifoID != remoteFifoID {
		return ErrLocalStreamChallengeFailed
	}

	expected := make(map[string]backup.Entry, len(entries))
	for _, e := range entries {
		expected[e.Path] = e
	}
	seen := make(map[string]bool, len(entries))

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sshErrCh := make(chan error, 1)
	go func() {
		res, execErr := r.execPrivSh(streamCtx, buildLocalFIFOWriteCmd(sourceDir, fifoRemote))
		if execErr != nil {
			sshErrCh <- mapRemoteError(execErr)
			return
		}
		if res.ExitCode != 0 {
			sshErrCh <- errInvalidBackupArchive
			return
		}
		sshErrCh <- nil
	}()

	openCh := make(chan fifoOpenResult, 1)
	go func() {
		f, openErr := openLocalFIFORead(fifoLocal)
		openCh <- fifoOpenResult{file: f, err: openErr}
	}()

	res, pendingWriter, openErr := waitForLocalFIFOOpen(streamCtx, openCh, sshErrCh)
	waitWriter := func() error {
		if pendingWriter == nil {
			return nil
		}
		return <-pendingWriter
	}
	if openErr != nil {
		cancel()
		waitUnblockFIFOOpen(fifoLocal, openCh)
		_ = waitWriter()
		return openErr
	}
	if res.err != nil {
		cancel()
		_ = waitWriter()
		return res.err
	}
	fifoFile := res.file
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-streamCtx.Done():
			_ = fifoFile.Close()
		case <-stopWatch:
		}
	}()
	consumeErr := consumeTarStreamV4(streamCtx, fifoFile, expected, seen, emit)
	if consumeErr != nil {
		cancel()
	}
	_ = fifoFile.Close()
	close(stopWatch)
	<-watchDone
	sshErr := waitWriter()
	if consumeErr != nil {
		return consumeErr
	}
	if sshErr != nil {
		return sshErr
	}
	if len(seen) != len(expected) {
		return errInvalidBackupArchive
	}
	return nil
}

// StreamLocalV4 verifies via a random SSH challenge and exact device:inode
// identity that sourceDir is mounted on the same host as the control plane.
// For non-root control-plane accounts (such as stackpier), it streams through
// a verified 0600 named pipe inside attemptDir fed by a read-only root tar
// writer over SSH, never modifying sourceDir/cacheDir permissions or ownership.
func (d *SystemdDriver) StreamLocalV4(ctx context.Context, ref WorkloadRef, req BackupFetchRequest, entries []backup.Entry, sourceDir string, emit func(backup.Entry, io.Reader) error) error {
	root, err := req.validate(ref)
	if err != nil {
		return err
	}
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return err
	}
	_, attemptDir, _, _, _, _, exportDir, _, _ := backupAttemptPaths(root, req.AttemptID)
	if !allowedV4SourceDir(exportDir, req.CacheRoot, req.WorkloadID, sourceDir) {
		return errInvalidBackupArchive
	}
	ch, err := GenerateLocalStreamChallenge()
	if err != nil {
		return err
	}
	// Place probe inside attemptDir (0711 root:root), NOT workDir (0700 run_as),
	// so a non-root control-plane user can traverse to and read its 0600 probe.
	probeRemote := path.Join(attemptDir, ".local-probe")
	if err := r.writeFileAtomic(ctx, probeRemote, []byte(ch+"\n"), 0o600); err != nil {
		return mapRemoteError(err)
	}
	defer func() {
		_, _ = r.execPrivSh(context.WithoutCancel(ctx), "rm -f -- "+ShellQuote(probeRemote))
	}()
	cpUID, cpGID := localProcessIDs()
	statRes, err := r.execPrivSh(ctx, buildLocalProbeStatCmd(probeRemote, cpUID, cpGID))
	if err != nil || statRes.ExitCode != 0 {
		return ErrLocalStreamChallengeFailed
	}
	remoteID := strings.TrimSpace(statRes.Stdout)
	if err := VerifyLocalChallengeFileWithIdentity(filepath.FromSlash(probeRemote), ch, remoteID); err != nil {
		return err
	}
	if cpUID > 0 && cpGID >= 0 {
		return streamLocalViaFIFO(ctx, r, attemptDir, sourceDir, cpUID, cpGID, entries, emit)
	}
	return streamLocalEntries(ctx, filepath.FromSlash(sourceDir), entries, emit)
}

func streamLocalEntries(ctx context.Context, baseDir string, entries []backup.Entry, emit func(backup.Entry, io.Reader) error) error {
	st, err := os.Lstat(baseDir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return ErrLocalStreamChallengeFailed
	}
	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return err
	}
	defer baseRoot.Close()
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Type == "directory" {
			if err := emit(e, bytes.NewReader(nil)); err != nil {
				return err
			}
			continue
		}
		if e.Type != "file" {
			return errInvalidBackupArchive
		}
		rel := filepath.FromSlash(e.Path)
		info, err := baseRoot.Lstat(rel)
		if err != nil || !info.Mode().IsRegular() || info.Size() != e.Size {
			return errInvalidBackupArchive
		}
		f, err := baseRoot.Open(rel)
		if err != nil {
			return err
		}
		emitErr := emit(e, io.LimitReader(f, e.Size+1))
		closeErr := f.Close()
		if emitErr != nil {
			return emitErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}
