package server

import (
	"path"
	"strconv"
	"strings"
)

// parentPaths is ordered root-first, so a preview binds each ancestor's
// identity. File ownership affects warnings, not administrator permissions.
func parentPaths(p string) []string {
	p = path.Dir(p)
	if p == "/" {
		return []string{"/"}
	}
	out := []string{"/"}
	current := ""
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		current += "/" + part
		out = append(out, current)
	}
	return out
}

const pathRaceWarning = "路径可能被其他用户并发改写，请先停止相关修改"

// A malformed or symlink ancestor is not the requested real directory. For a
// real directory, ownership and mode only indicate an external-writer risk.
func directoryChain(metadata string, count int) (valid, externalWriter bool) {
	rows := strings.Split(metadata, "\n")
	if len(rows) != count || count == 0 {
		return false, false
	}
	for i, row := range rows {
		fields := strings.Split(row, ":")
		if len(fields) != 5 || fields[2] != "directory" {
			return false, false
		}
		uid, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			return false, false
		}
		mode, err := strconv.ParseUint(fields[1], 8, 12)
		if err != nil {
			return false, false
		}
		if _, err = strconv.ParseUint(fields[3], 10, 64); err != nil {
			return false, false
		}
		if _, err = strconv.ParseUint(fields[4], 10, 64); err != nil {
			return false, false
		}
		if uid != 0 || mode&0022 != 0 && (i == len(rows)-1 || mode&01000 == 0) {
			externalWriter = true
		}
	}
	return true, externalWriter
}

func (f *fileSession) checkedParent(p string) (string, bool, error) {
	parents := parentPaths(p)
	metadata, err := f.command("stat -c '%u:%a:%F:%d:%i' --", parents...)
	if err != nil {
		return "", false, err
	}
	valid, externalWriter := directoryChain(metadata, len(parents))
	if !valid {
		return "", false, fileInvalid("请先进入链接指向的实际目录，并核对路径是否仍存在")
	}
	return fingerprint(metadata), externalWriter, nil
}

func mergeFileRisk(risk, extra string) string {
	if extra == "" || strings.Contains(risk, extra) {
		return risk
	}
	return strings.TrimSpace(risk + " " + extra)
}

// Snapshot all descendant names and identity/metadata, not just the top-level
// directory mtime. GNU find's NUL records support arbitrary filenames. The
// explicit pipeline completion markers prevent an incomplete traversal from
// being accepted when the last command alone exits successfully (POSIX sh).
const treeStampScript = `
{ find -P "$1" -xdev -printf '%D:%i:%y:%m:%U:%G:%s:%T@:%C@:%p\0' && printf 'stackpier-find-ok\n' >&2; } |
{ sort -z && printf 'stackpier-sort-ok\n' >&2; } | sha256sum
`

func (f *fileSession) treeStamp(p string) (string, error) {
	if err := f.checkTree(p); err != nil {
		return "", err
	}
	result, err := f.service.exec.Exec(f.ctx, f.target, "LC_ALL=C sh -c "+quoteFile(treeStampScript)+" sh "+quoteFile(p))
	if err != nil {
		return "", err
	}
	markers := strings.Fields(result.Stderr)
	if result.ExitCode != 0 || len(markers) != 2 || !(markers[0] == "stackpier-find-ok" && markers[1] == "stackpier-sort-ok" || markers[0] == "stackpier-sort-ok" && markers[1] == "stackpier-find-ok") {
		return "", fileConflict()
	}
	hash, _, _ := strings.Cut(strings.TrimSpace(result.Stdout), " ")
	if len(hash) != 64 {
		return "", fileConflict()
	}
	return hash, nil
}
