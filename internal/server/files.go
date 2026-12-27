package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/filegate"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/pkg/sftp"
)

const editLimit = 2 << 20

type FileRequest struct {
	Path        string  `json:"path"`
	Destination string  `json:"destination"`
	WorkloadID  string  `json:"workload_id"`
	Action      string  `json:"action"`
	Version     string  `json:"version"`
	OperationID string  `json:"operation_id"`
	Size        int64   `json:"size"`
	Mode        string  `json:"mode"`
	UID         *uint32 `json:"uid"`
	GID         *uint32 `json:"gid"`
	Offset      int     `json:"offset"`
}

type fileEntry struct {
	Name    string    `json:"name"`
	Kind    string    `json:"kind"`
	Size    int64     `json:"size"`
	Mtime   time.Time `json:"mtime"`
	Mode    string    `json:"mode"`
	UID     uint32    `json:"uid"`
	GID     uint32    `json:"gid"`
	Risk    string    `json:"risk"`
	Target  string    `json:"target,omitempty"`
	Version string    `json:"version"`
}

type filePlan struct {
	request                               FileRequest
	server, identity, source, dest, scope string
	sourceTree                            string
	Risk                                  string `json:"risk"`
	Overwrite                             bool   `json:"overwrite"`
	Path                                  string `json:"path"`
	Destination                           string `json:"destination,omitempty"`
	OperationID                           string `json:"operation_id"`
	Status                                string `json:"status"`
	Transferred                           int64  `json:"transferred"`
	CleanupPath                           string `json:"cleanup_path,omitempty"`
	stage                                 *fileStage
	expires                               time.Time
}

type fileOperations struct {
	sync.Mutex
	items map[string]filePlan
}

type fileSession struct {
	*sftp.Client
	ctx                         context.Context
	srv                         Server
	service                     *Service
	target                      remote.Target
	owners                      map[string]map[string]bool
	staging                     *fileStage
	operationID, operationScope string
}

func fileInvalid(msg string) error { return apperr.New(400, apperr.CodeValidationError, msg, nil) }

func fileConflict() error {
	return apperr.New(409, apperr.CodeConflict, "文件、路径或确认信息已变化，请重新读取并核对", nil)
}

func validFilePath(p string) bool {
	return len(p) <= 4096 && path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsRune(p, 0) && utf8.ValidString(p)
}

func fingerprint(v ...any) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%#v", v))))
}

func (s *Service) Files(ctx context.Context, id, action string, in FileRequest, body io.Reader, download func(io.Reader, int64) error) (out any, err error) {
	switch action {
	case "resolve":
		if in.WorkloadID == "" {
			return nil, fileInvalid("请选择实例")
		}
	case "commit", "upload", "result", "cancel":
		if in.OperationID == "" {
			return nil, fileInvalid("缺少操作标识")
		}
	case "list", "stat", "read", "download", "prepare", "follow":
		if !validFilePath(in.Path) || in.Offset < 0 || in.Destination != "" && !validFilePath(in.Destination) {
			return nil, fileInvalid("请输入规范的绝对路径")
		}
	default:
		return nil, fileInvalid("未知文件操作")
	}
	release, err := s.repo.Observe(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	srv, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if action == "resolve" {
		var slug string
		err = s.repo.db.QueryRowContext(ctx, "SELECT slug FROM workloads WHERE id=? AND server_id=?", in.WorkloadID, id).Scan(&slug)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFoundError(in.WorkloadID)
		}
		return map[string]string{"path": path.Join(srv.ManagedRoot, "workloads", slug)}, err
	}
	if srv.Username != "root" || srv.UseSudo || strings.TrimSpace(srv.HostKeyFingerprint) == "" || srv.Status == StatusRootRequired {
		return nil, apperr.New(409, apperr.CodeConflict, "请先在服务器详情完成 root 连接探测并核对主机指纹", nil)
	}
	fs := fileSession{ctx: ctx, srv: srv, target: s.repo.RemoteTarget(srv), service: s, owners: map[string]map[string]bool{}}
	var plan filePlan
	if action == "commit" || action == "upload" || action == "result" || action == "cancel" {
		plan, err = s.files.begin(id, in.OperationID, action)
		if err != nil || action == "cancel" {
			return plan, err
		}
		if action == "result" {
			if plan.Status != "running" && plan.stage != nil {
				fs.retryCleanup(plan)
			}
			return s.files.begin(id, in.OperationID, "result")
		}
		if plan.Status != "running" {
			return plan, err
		}
		defer func() { s.files.finish(plan, err) }()
		unlock, e := fs.admit(plan)
		if e != nil {
			return nil, e
		}
		defer unlock()
		fs.operationID, fs.operationScope = plan.OperationID, plan.scope
	}
	if action == "list" {
		if pending, ok := s.files.pending(id, fs.identity()); ok {
			fs.retryCleanup(pending)
		}
		// Persisted receipts survive management process restart. Retry one
		// exact verified stage per listing and report the remaining paths.
		pending := s.outstandingStages(id, fs.identity())
		for _, p := range pending {
			if p.stage.Identity != "" {
				fs.retryCleanup(p)
				break
			}
		}
		// An ambiguous create is never removed automatically. If the operator
		// already removed it, drop the receipt once absence is verified.
		for _, p := range pending {
			if p.stage.Identity == "" {
				fs.retryCleanup(p)
				break
			}
		}
	}
	client, ok := s.exec.(interface {
		WithSFTP(context.Context, remote.Target, func(*sftp.Client) error) error
	})
	if !ok {
		return nil, errors.New("SFTP unavailable")
	}
	err = client.WithSFTP(ctx, fs.target, func(c *sftp.Client) error {
		fs.Client = c
		switch action {
		case "prepare":
			p, e := fs.prepare(in)
			if e != nil {
				return e
			}
			out, err = s.files.add(p)
		case "commit", "upload":
			err = fs.apply(plan, body)
			out = map[string]string{"status": "completed", "operation_id": plan.OperationID}
		default:
			out, err = fs.read(action, in, download)
		}
		return err
	})
	if fs.staging != nil {
		if cleanupErr := fs.cleanupReceipt(plan.OperationID, fs.staging); cleanupErr != nil {
			s.files.noteStage(plan.OperationID, fs.staging)
			s.logger.Warn("file staging cleanup pending", "server_id", id, "operation_id", plan.OperationID, "stage", fs.staging.Dir)
			message := "文件操作结果待核实，临时目录未确认清理：" + fs.staging.Dir + "。重新连接后刷新目录，勿重复提交原操作。"
			if err == nil {
				message = "文件操作已完成，但临时目录未确认清理：" + fs.staging.Dir + "。重新连接后刷新目录，勿重复提交原操作。"
			}
			return nil, apperr.New(409, "FILE_CLEANUP_PENDING", message, map[string]any{"operation_id": plan.OperationID, "cleanup_path": fs.staging.Dir, "operation_completed": err == nil, "manual_check": fs.staging.Identity == ""})
		}
	}
	if err == nil {
		if action == "list" {
			if listing, ok := out.(map[string]any); ok {
				pending := s.outstandingStages(id, fs.identity())
				if len(pending) > 0 {
					paths := make([]string, 0, len(pending))
					for _, p := range pending {
						paths = append(paths, p.CleanupPath)
					}
					listing["cleanup_pending"] = paths
				}
			}
		}
		return out, nil
	}
	var ae *apperr.AppError
	if errors.As(err, &ae) {
		return nil, ae
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, apperr.New(404, apperr.CodeNotFound, "路径不存在，请刷新或打开上一级", nil)
	}
	if errors.Is(err, os.ErrPermission) {
		return nil, apperr.New(403, apperr.CodeRemotePermissionDenied, "访问被拒绝，请核对权限、只读挂载或不可变属性", nil)
	}
	mapped, _ := s.mapRemoteError(ctx, err, srv, "files", s.probeTimeoutSec)
	if mapped.Status == 500 {
		return nil, apperr.New(502, "FILE_IO_ERROR", "文件操作未确认，请核对连接、磁盘空间、挂载状态和目标内容", nil)
	}
	return nil, mapped
}

func (f *fileSession) admit(p filePlan) (func(), error) {
	// Serialize only admission with endpoint changes. Observe pins deletion
	// for the entire request, and the file gate pins mutations after admission.
	r := f.service.repo
	release, err := r.AcquireOperation(f.ctx, f.srv.ID)
	if err != nil {
		return nil, err
	}
	defer release()
	current, err := r.GetByID(f.ctx, f.srv.ID)
	if err != nil {
		return nil, err
	}
	if current.Host != f.srv.Host || current.Port != f.srv.Port || current.HostKeyFingerprint != f.srv.HostKeyFingerprint || current.ManagedRoot != f.srv.ManagedRoot || p.identity != f.identity() {
		return nil, fileConflict()
	}
	return filegate.Acquire(f.ctx, r.db, f.srv.ID, p.scope)
}

func (o *fileOperations) add(p filePlan) (filePlan, error) {
	o.Lock()
	defer o.Unlock()
	if o.items == nil {
		o.items = map[string]filePlan{}
	}
	for id, v := range o.items {
		if v.Status != "running" && (v.stage == nil || v.stage.Identity == "") && time.Now().After(v.expires) {
			delete(o.items, id)
		}
	}
	if len(o.items) >= 1024 {
		return filePlan{}, apperr.New(429, apperr.CodeRateLimited, "待处理操作过多，请稍后重试", nil)
	}
	p.OperationID = uuid.NewString()
	p.Status = "prepared"
	p.expires = time.Now().Add(5 * time.Minute)
	o.items[p.OperationID] = p
	return p, nil
}

func (o *fileOperations) begin(server, id, action string) (filePlan, error) {
	o.Lock()
	defer o.Unlock()
	p, ok := o.items[id]
	if !ok || p.server != server || p.Status != "running" && p.stage == nil && time.Now().After(p.expires) {
		return filePlan{}, fileConflict()
	}
	if action == "result" {
		return p, nil
	}
	if p.Status != "prepared" {
		return filePlan{}, fileConflict()
	}
	if action == "cancel" {
		p.Status = "cancelled"
	} else {
		if (action == "upload") != (p.request.Action == "save" || p.request.Action == "upload") {
			return filePlan{}, fileInvalid("提交类型不匹配")
		}
		p.Status = "running"
	}
	o.items[id] = p
	return p, nil
}

func (o *fileOperations) finish(p filePlan, err error) {
	o.Lock()
	defer o.Unlock()
	current := o.items[p.OperationID]
	p.Transferred = current.Transferred
	p.stage = current.stage
	p.CleanupPath = current.CleanupPath
	p.Status = "completed"
	if err != nil {
		p.Status = "unconfirmed"
	}
	p.expires = time.Now().Add(5 * time.Minute)
	o.items[p.OperationID] = p
}

func (f *fileSession) entry(p string, info os.FileInfo) fileEntry {
	e := fileEntry{Name: path.Base(p), Kind: "special", Size: info.Size(), Mtime: info.ModTime(), Risk: f.risk(p)}
	if st, ok := info.Sys().(*sftp.FileStat); ok {
		e.UID = st.UID
		e.GID = st.GID
		e.Mode = fmt.Sprintf("%04o", st.Mode&07777)
	}
	switch {
	case info.IsDir():
		e.Kind = "directory"
	case info.Mode()&os.ModeSymlink != 0:
		e.Kind = "link"
		e.Target, _ = f.ReadLink(p)
	case info.Mode().IsRegular() && !virtual(p):
		e.Kind = "file"
	}
	e.Version = fingerprint(f.identity(), p, e.Size, e.Mode, e.UID, e.GID, e.Kind, e.Mtime.Unix(), e.Target)
	return e
}

func (f *fileSession) identity() string {
	return fingerprint(f.srv.ID, f.srv.Host, f.srv.Port, f.srv.HostKeyFingerprint, f.srv.ManagedRoot)
}

func virtual(p string) bool {
	return p == "/proc" || p == "/sys" || strings.HasPrefix(p, "/proc/") || strings.HasPrefix(p, "/sys/")
}

func (f *fileSession) risk(p string) string {
	root := f.srv.ManagedRoot
	if p == root || strings.HasPrefix(p, root+"/") {
		parts := strings.Split(strings.TrimPrefix(p, root+"/"), "/")
		if len(parts) < 4 || parts[0] != "workloads" || parts[2] != "project" {
			return "平台"
		}
		slug := parts[1]
		set, ok := f.owners[slug]
		if !ok {
			var id string
			var v int64
			err := f.service.repo.db.QueryRowContext(f.ctx, "SELECT template_id,coalesce(synced_version,deployed_version,0) FROM workloads WHERE server_id=? AND slug=?", f.srv.ID, slug).Scan(&id, &v)
			if err == nil && v > 0 && f.service.FileOwners != nil {
				if names, e := f.service.FileOwners(f.ctx, id, v); e == nil && names != nil {
					set = map[string]bool{}
					for _, name := range names {
						top, _, _ := strings.Cut(name, "/")
						set[top] = true
					}
				}
			}
			f.owners[slug] = set
		}
		if set == nil {
			return "归属未知"
		}
		if set[parts[3]] {
			return "模板"
		}
		return ""
	}
	top, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	switch top {
	case "etc", "sys", "proc", "dev", "boot", "usr", "bin", "sbin", "root", "lib", "lib64", "run", "var":
		return "系统"
	}
	return ""
}

func (f *fileSession) read(action string, in FileRequest, download func(io.Reader, int64) error) (any, error) {
	p := in.Path
	if action == "follow" {
		real, err := f.RealPath(p)
		if err != nil {
			return nil, err
		}
		info, err := f.Lstat(real)
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": real, "entry": f.entry(real, info)}, nil
	}
	if action == "list" {
		real, err := f.RealPath(p)
		if err != nil {
			return nil, err
		}
		list, err := f.ReadDirContext(f.ctx, real)
		if err != nil {
			return nil, err
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].IsDir() != list[j].IsDir() {
				return list[i].IsDir()
			}
			return list[i].Name() < list[j].Name()
		})
		start := min(len(list), in.Offset)
		end := min(len(list), start+200)
		entries := make([]fileEntry, 0, end-start)
		for _, item := range list[start:end] {
			if !utf8.ValidString(item.Name()) {
				return nil, fileInvalid("目录包含非 UTF-8 文件名")
			}
			entries = append(entries, f.entry(path.Join(real, item.Name()), item))
		}
		return map[string]any{"path": real, "entries": entries, "total": len(list)}, nil
	}
	info, err := f.Lstat(p)
	if err != nil {
		return nil, err
	}
	e := f.entry(p, info)
	if action == "stat" {
		return e, nil
	}
	if e.Kind != "file" {
		return nil, fileInvalid("仅支持普通文件，请先打开链接目标")
	}
	if in.Version != "" && in.Version != e.Version {
		return nil, fileConflict()
	}
	if action == "read" && e.Size > editLimit {
		return nil, tooLarge()
	}
	real, err := f.RealPath(p)
	if err != nil {
		return nil, err
	}
	if virtual(real) || real != p {
		return nil, fileInvalid("请打开实际目录中的普通文件")
	}
	file, err := f.Open(p)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if action == "download" {
		return nil, download(file, e.Size)
	}
	data, err := io.ReadAll(io.LimitReader(file, editLimit+1))
	if err != nil {
		return nil, err
	}
	if err = validText(data); err != nil {
		return nil, err
	}
	return map[string]string{"text": string(data), "version": fingerprint(e.Version, sha256.Sum256(data))}, nil
}

func tooLarge() error {
	return apperr.New(413, apperr.CodePayloadTooLarge, "在线编辑最大 2 MiB，请下载后处理", nil)
}

func validText(data []byte) error {
	if len(data) > editLimit {
		return tooLarge()
	}
	if !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
		return fileInvalid("仅支持 UTF-8 文本，请下载后处理")
	}
	return nil
}
