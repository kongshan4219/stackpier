package server

import (
	"fmt"
	"path"
	"strconv"
	"strings"
)

// parentPaths is ordered root-first: a root-owned directory can only be
// relied on after its own parent has been checked. Symlink ancestors are
// never accepted. A sticky, root-owned ancestor can protect a root-owned
// child, but is not safe as the immediate parent of an arbitrary write.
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

func trustedDirectoryChain(metadata string, count int) bool {
	rows := strings.Split(metadata, "\n")
	if len(rows) != count || count == 0 {
		return false
	}
	for i, row := range rows {
		fields := strings.Split(row, ":")
		if len(fields) != 5 || fields[0] != "0" || fields[2] != "directory" {
			return false
		}
		mode, err := strconv.ParseUint(fields[1], 8, 12)
		if err != nil {
			return false
		}
		if mode&0022 != 0 && (i == len(rows)-1 || mode&01000 == 0) {
			return false
		}
	}
	return true
}

func (f *fileSession) trustedParent(p string) (string, error) {
	parents := parentPaths(p)
	metadata, err := f.command("stat -c '%u:%a:%F:%d:%i' --", parents...)
	if err != nil {
		return "", err
	}
	if !trustedDirectoryChain(metadata, len(parents)) {
		return "", fileInvalid("路径的上级目录并非受保护的 root 目录，无法安全执行 root 写入；请先核对目录属主、权限和软链接")
	}
	return fingerprint(metadata), nil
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

// Destructive recursion cannot safely act on arbitrary directories that
// unprivileged processes may modify, even if the top-level entry is stable.
// This restriction is about mutation safety, not StackPier ownership or path.
func (f *fileSession) trustedTree(p string) error {
	script := `find -P "$1" -xdev -type d \( ! -uid 0 -o -perm /022 \) -printf 'unsafe\n' -quit`
	result, err := f.command("sh -c", script, "sh", p)
	if err != nil {
		return err
	}
	if result != "" {
		return fileInvalid(fmt.Sprintf("目录 %s 含非 root 独占的可修改子目录，无法安全递归操作", p))
	}
	return nil
}
