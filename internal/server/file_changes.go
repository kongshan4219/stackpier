package server

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

func quoteFile(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// Commands are fixed; all file names are separate quoted arguments after --.
func (f *fileSession) command(cmd string, args ...string) (string, error) {
	for _, arg := range args {
		cmd += " " + quoteFile(arg)
	}
	result, err := f.service.exec.Exec(f.ctx, f.target, "LC_ALL=C "+cmd)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		msg := "操作失败，请检查路径、权限和磁盘空间"
		for reason, hint := range map[string]string{
			"Read-only file system":   "目标文件系统只读",
			"Operation not permitted": "操作受限，请核对不可变属性和挂载选项",
			"No space left":           "目标磁盘空间不足",
			"Permission denied":       "目标拒绝访问",
			"Device or resource busy": "目标是挂载点或被占用",
		} {
			if strings.Contains(result.Stderr, reason) {
				msg = hint
				break
			}
		}
		return "", apperr.New(409, apperr.CodeConflict, msg, nil)
	}
	return strings.TrimSpace(result.Stdout), nil
}

func (f *fileSession) inspect(p string) (fileEntry, string, error) {
	var empty fileEntry
	if !validFilePath(p) || p == "/" {
		return empty, "", fileInvalid("请指定具体文件或目录")
	}
	parent := path.Dir(p)
	guard, externalWriter, err := f.checkedParent(p)
	if err != nil {
		return empty, "", err
	}
	real, err := f.RealPath(parent)
	if err != nil {
		return empty, "", err
	}
	if real != parent {
		return empty, "", fileInvalid("请先进入链接指向的实际目录")
	}
	parentID, err := f.command("stat -Lc '%d:%i' --", parent)
	if err != nil {
		return empty, "", err
	}
	risk := f.risk(p)
	if externalWriter {
		risk = mergeFileRisk(risk, pathRaceWarning)
	}
	info, err := f.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		empty.Risk = risk
		return empty, fingerprint(guard, parentID), nil
	}
	if err != nil {
		return empty, "", err
	}
	e := f.entry(p, info)
	e.Risk = risk
	stamp, err := f.command("stat -c '%d:%i:%h:%y:%z' --", p)
	return e, fingerprint(guard, parentID, e.Version, stamp), err
}

// Resolve aliases before narrowing a write to one instance. Nested mounts and
// hard links can refer to another instance despite a lexical path prefix.
func (f *fileSession) scope(p string, e fileEntry) string {
	root := path.Join(f.srv.ManagedRoot, "workloads") + "/"
	if !strings.HasPrefix(p, root) || e.Kind == "link" || e.Kind == "directory" {
		return ""
	}
	slug, _, ok := strings.Cut(strings.TrimPrefix(p, root), "/")
	if !ok {
		return ""
	}
	var id string
	if f.service.repo.db.QueryRowContext(f.ctx, "SELECT id FROM workloads WHERE server_id=? AND slug=?", f.srv.ID, slug).Scan(&id) != nil {
		return ""
	}
	probe := p
	if e.Kind == "" {
		probe = path.Dir(p)
	}
	if e.Kind == "file" {
		links, err := f.command("stat -c %h --", p)
		if err != nil || links != "1" {
			return ""
		}
	}
	mount, err := f.command("findmnt -nro TARGET -T", probe)
	if err != nil || mount != "/" {
		return ""
	}
	return id
}

func (f *fileSession) prepare(in FileRequest) (filePlan, error) {
	p := filePlan{server: f.srv.ID, identity: f.identity(), request: in, Path: in.Path, Destination: in.Destination}
	e, stamp, err := f.inspect(in.Path)
	if err != nil {
		return p, err
	}
	p.source = stamp
	p.Risk = e.Risk
	p.scope = f.scope(in.Path, e)
	if strings.Contains(e.Risk, pathRaceWarning) {
		p.scope = ""
	}
	exists := e.Kind != ""
	if in.Version != "" && in.Action != "save" && in.Version != e.Version {
		return p, fileConflict()
	}
	if in.Action != "copy" && in.Action != "move" && in.Destination != "" {
		return p, fileInvalid("不需要目标路径")
	}
	if !exists && in.Action != "create" && in.Action != "mkdir" && in.Action != "upload" {
		return p, fileConflict()
	}
	switch in.Action {
	case "create", "mkdir":
		if virtual(in.Path) {
			return p, fileInvalid("不能在虚拟路径发布普通文件")
		}
		if exists {
			return p, fileConflict()
		}
	case "save", "upload":
		if virtual(in.Path) || exists && e.Kind != "file" || in.Size < 0 || in.Size > 1<<60 {
			return p, fileInvalid("请选择普通文件")
		}
		if in.Action == "save" {
			if in.Size > editLimit {
				return p, tooLarge()
			}
			result, err := f.read("read", FileRequest{Path: in.Path}, nil)
			if err != nil {
				return p, err
			}
			if result.(map[string]string)["version"] != in.Version {
				return p, fileConflict()
			}
		}
		p.Overwrite = exists
	case "copy", "move":
		d := in.Destination
		if d == in.Path || strings.HasPrefix(d, in.Path+"/") || strings.HasPrefix(in.Path, d+"/") || virtual(in.Path) || virtual(d) || e.Kind == "special" {
			return p, fileInvalid("源和目标必须是独立的普通文件或目录")
		}
		dst, ds, err := f.inspect(d)
		if err != nil {
			return p, err
		}
		if dst.Kind != "" && (dst.Kind != "file" || e.Kind != "file") {
			return p, fileInvalid("不能合并目录或覆盖链接")
		}
		p.dest = ds
		p.Overwrite = dst.Kind != ""
		p.Risk = mergeFileRisk(p.Risk, dst.Risk)
		if strings.Contains(dst.Risk, pathRaceWarning) || f.scope(d, dst) != p.scope {
			p.scope = ""
		}
	case "chmod":
		if _, err := strconv.ParseUint(in.Mode, 8, 12); err != nil || len(in.Mode) > 4 || e.Kind == "link" {
			return p, fileInvalid("权限须为八进制，链接请打开目标")
		}
	case "chown":
		if in.UID == nil || in.GID == nil || *in.UID == ^uint32(0) || *in.GID == ^uint32(0) {
			return p, fileInvalid("请输入有效 UID 和 GID")
		}
	case "delete":
	default:
		return p, fileInvalid("不支持此操作")
	}
	if e.Kind == "directory" && (in.Action == "delete" || in.Action == "move" || in.Action == "copy") {
		if err := f.checkTree(in.Path); err != nil {
			return p, err
		}
		// Root can operate on user-owned trees. The confirmation binds their
		// snapshot, not an ownership ACL. External processes are not locked.
		p.Risk = mergeFileRisk(p.Risk, "递归目录操作请确认没有并发修改")
		p.sourceTree, err = f.treeStamp(in.Path)
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

func (f *fileSession) verify(p filePlan) error {
	fresh, err := f.prepare(p.request)
	if err != nil {
		return err
	}
	if fresh.identity != p.identity || fresh.source != p.source || fresh.sourceTree != p.sourceTree || fresh.dest != p.dest || fresh.scope != p.scope || fresh.Risk != p.Risk {
		return fileConflict()
	}
	return nil
}

func (f *fileSession) apply(p filePlan, body io.Reader) error {
	if err := f.verify(p); err != nil {
		return err
	}
	in := p.request
	switch in.Action {
	case "mkdir":
		_, err := f.command("mkdir -m 0700 --", p.Path)
		return err
	case "chmod":
		// GNU chmod preserves directory set-ID bits unless the numeric mode
		// explicitly clears them. Send all four octal digits plus a leading 0.
		_, err := f.command("chmod --", fmt.Sprintf("%05s", in.Mode), p.Path)
		return err
	case "chown":
		_, err := f.command("chown -h --", fmt.Sprintf("%d:%d", *in.UID, *in.GID), p.Path)
		return err
	case "delete":
		return f.remove(p.Path)
	case "move", "copy":
		return f.relocate(p)
	case "create":
		body = bytes.NewReader(nil)
		p.request.Size = 0
	}
	return f.publish(p, body)
}

func (f *fileSession) stage(dest string) (string, error) {
	dir := path.Join(path.Dir(dest), ".stackpier-"+uuid.NewString())
	parent, _, err := f.checkedParent(dir)
	if err != nil {
		return "", err
	}
	stage := &fileStage{Dir: dir, Parent: parent}
	// Reserve durable evidence before the remote mkdir. An ambiguous create
	// can be reported after restart but is never automatically deleted.
	if err = f.recordStage(stage); err != nil {
		return "", err
	}
	_, err = f.command("mkdir -m 0700 --", dir)
	if err != nil {
		// A lost reply may mean mkdir succeeded. Never automatically remove
		// a path without a verified identity, even if the name is random.
		var ae *apperr.AppError
		if !errors.As(err, &ae) {
			f.staging = stage
		} else {
			_ = f.service.clearStage(f.operationID)
		}
		return "", err
	}
	f.staging = stage
	stage.Identity, err = f.command("stat -c '%d:%i:%u:%a:%F' --", dir)
	if err != nil {
		return "", err
	}
	if !validStageIdentity(stage.Identity) {
		stage.Identity = ""
		return "", fileConflict()
	}
	if err = f.recordStage(stage); err != nil {
		return "", err
	}
	if err = f.verifyStage(stage); err != nil {
		return "", err
	}
	return path.Join(dir, "data"), nil
}

type transferProgress struct {
	operations *fileOperations
	id         string
}

func (w transferProgress) Write(b []byte) (int, error) {
	o := w.operations
	o.Lock()
	defer o.Unlock()
	p := o.items[w.id]
	p.Transferred += int64(len(b))
	o.items[w.id] = p
	return len(b), nil
}

func (f *fileSession) publish(p filePlan, body io.Reader) error {
	n := p.request.Size
	if p.request.Action == "save" {
		data, err := io.ReadAll(io.LimitReader(body, n+1))
		if err != nil {
			return err
		}
		if err = validText(data); err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	temp, err := f.stage(p.Path)
	if err != nil {
		return err
	}
	file, err := f.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		return err
	}
	h := sha256.New()
	wrote, writeErr := io.Copy(io.MultiWriter(file, h, transferProgress{&f.service.files, p.OperationID}), io.LimitReader(body, n+1))
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if wrote != n {
		return fileInvalid("上传长度不匹配，请重新选择文件")
	}
	if err = f.verifyStage(f.staging); err != nil {
		return err
	}
	if p.Overwrite {
		// Preserve access ACLs, extended attributes, owner and special permission bits.
		if _, err = f.command("cp --attributes-only --preserve=mode,ownership,xattr --", p.Path, temp); err != nil {
			return err
		}
	} else if err = f.Chmod(temp, 0600); err != nil {
		return err
	}
	if err = f.checksum(temp, fmt.Sprintf("%x", h.Sum(nil))); err != nil {
		return err
	}
	if err = f.verify(p); err != nil {
		return err
	}
	if err = f.verifyStage(f.staging); err != nil {
		return err
	}
	if f.ctx.Err() != nil {
		return f.ctx.Err()
	}
	if p.Overwrite {
		return f.PosixRename(temp, p.Path)
	}
	return f.Link(temp, p.Path)
}

func (f *fileSession) checksum(p, want string) error {
	got, err := f.command("sha256sum --", p)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(strings.TrimPrefix(got, "\\"), want+" ") {
		return fileConflict()
	}
	return nil
}

func (f *fileSession) remove(p string) error {
	info, err := f.Lstat(p)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return f.Remove(p)
	}
	if err = f.checkTree(p); err != nil {
		return err
	}
	_, err = f.command("rm -r --one-file-system --", p)
	return err
}

func (f *fileSession) checkTree(p string) error {
	// mountinfo escapes space, tab, newline and backslash as octal.
	file, err := f.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 8<<20))
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) >= 8<<20 {
		return fileConflict()
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for line := range strings.Lines(string(data)) {
		parts := strings.Fields(line)
		if len(parts) < 6 {
			return fileConflict()
		}
		mount := unescape.Replace(parts[4])
		if mount == p || strings.HasPrefix(mount, p+"/") {
			return fileInvalid("目录包含挂载点，请单独处理")
		}
	}
	return nil
}

func (f *fileSession) relocate(p filePlan) error {
	src, dst := p.Path, p.Destination
	info, err := f.Lstat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err = f.checkTree(src); err != nil {
			return err
		}
	}
	move := p.request.Action == "move"
	if move {
		a, err := f.command("stat -c %d --", src)
		if err != nil {
			return err
		}
		b, err := f.command("stat -c %d --", path.Dir(dst))
		if err != nil {
			return err
		}
		if a == b {
			if p.Overwrite {
				return f.PosixRename(src, dst)
			}
			return f.Rename(src, dst)
		}
	}
	temp, err := f.stage(dst)
	if err != nil {
		return err
	}
	if err = f.verifyStage(f.staging); err != nil {
		return err
	}
	if _, err = f.command("cp -aT --one-file-system --", src, temp); err != nil {
		return err
	}
	if err = f.verifyStage(f.staging); err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		if _, err = f.command("cmp -s --", src, temp); err != nil {
			return err
		}
	}
	if info.IsDir() {
		if _, err = f.command("diff -qr --no-dereference --", src, temp); err != nil {
			return err
		}
	}
	if err = f.verify(p); err != nil {
		return err
	}
	if err = f.verifyStage(f.staging); err != nil {
		return err
	}
	if p.Overwrite {
		err = f.PosixRename(temp, dst)
	} else {
		err = f.Rename(temp, dst)
	}
	if err != nil {
		return err
	}
	if move {
		_, stamp, checkErr := f.inspect(src)
		if checkErr == nil && info.IsDir() {
			_, checkErr = f.command("diff -qr --no-dereference --", src, dst)
			if checkErr == nil {
				var tree string
				tree, checkErr = f.treeStamp(src)
				if checkErr == nil && tree != p.sourceTree {
					checkErr = fileConflict()
				}
			}
		}
		if checkErr != nil || stamp != p.source || f.remove(src) != nil {
			return apperr.New(409, apperr.CodeConflict, "已复制，源文件清理未确认，请检查两处路径", nil)
		}
	}
	return nil
}
