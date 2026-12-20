package driver

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"path"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/remote"
)

//go:embed project_remote.py
var projectScript string

//go:embed project_restore.py
var projectRestoreScript string

type ProjectIdentity struct {
	RestoreID       string `json:"-"`
	RestoreBackupID string `json:"-"`
	Server          string `json:"server_id"`
	ID              string `json:"workload_id"`
	Slug            string `json:"slug"`
	Type            string `json:"type"`
	Template        string `json:"template_name,omitempty"`
	TemplateID      string `json:"template_id,omitempty"`
}
type StepOperation struct {
	Action string `json:"action"`
	Path   string `json:"path"`
	Type   string `json:"type"`
	SHA    string `json:"sha256,omitempty"`
}
type SyncPlan struct {
	ID   string          `json:"workload_id"`
	Task string          `json:"task_id"`
	From *int64          `json:"from_version"`
	To   int64           `json:"to_version"`
	Ops  []StepOperation `json:"operations"`
}
type RemoteVersion struct {
	ID         string           `json:"workload_id"`
	Task       string           `json:"task_id"`
	Template   string           `json:"template_name,omitempty"`
	TemplateID string           `json:"template_id,omitempty"`
	Version    int64            `json:"version"`
	Entries    []artifact.Entry `json:"entries"`
}
type Release struct {
	ID       string            `json:"workload_id"`
	Task     string            `json:"task_id"`
	Version  int64             `json:"version"`
	Revision int               `json:"config_revision"`
	At       string            `json:"released_at"`
	Images   map[string]string `json:"service_image_ids,omitempty"`
}
type Site struct {
	Restore       *RestoreReceipt  `json:"restore,omitempty"`
	Compose       *ComposeSite     `json:"compose,omitempty"`
	Service       string           `json:"service,omitempty"`
	Exists        bool             `json:"exists"`
	Entries       []artifact.Entry `json:"entries"`
	Plan          *SyncPlan        `json:"plan"`
	Manifest      *RemoteVersion   `json:"manifest"`
	Release       *Release         `json:"release"`
	Unit          string           `json:"unit_state"`
	UnitSHA       string           `json:"unit_sha"`
	TimerSHA      string           `json:"timer_sha"`
	ServiceState  string           `json:"service_state"`
	TimerShutdown string           `json:"timer_shutdown"`
	EnvSHA        string           `json:"env_sha"`
	Enabled       bool             `json:"enabled"`
	Error         string           `json:"error"`
	Path          string           `json:"path"`
	Logs          string           `json:"logs"`
}
type ProjectCommand struct {
	RestoreID       string
	RestoreBackupID string
	Restore         *RestoreCommand
	ExpectedRestore *RestoreReceipt
	Compose         *ComposeCommand

	Op            string
	Dir           string
	Identity      ProjectIdentity
	Stage         string
	StageOwner    string
	ExtraDeletes  []string
	Hashes        []string
	Plan          *SyncPlan
	Manifest      *RemoteVersion
	Release       *Release
	Expected      *Site
	Unit          string
	Timer         string
	Calendars     []string
	ResumeState   string
	ResumeEnabled bool
	Env           string
	Executable    string
	Desired       string
	Lines         int
	Mode          string
}

func (d *remoteDriver) Project(ctx context.Context, ref WorkloadRef, c ProjectCommand) (Site, error) {
	var result Site
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return result, err
	}
	if c.Identity.Slug != ref.Slug || c.Identity.Server != ref.Target.ServerID || c.Identity.ID == "" {
		return result, validationError("identity", "mismatch", "实例身份不匹配")
	}
	c.Dir = ns.WorkloadDir
	c.RestoreID, c.RestoreBackupID = c.Identity.RestoreID, c.Identity.RestoreBackupID
	if c.Stage != "" && !isSafeStageDir(c.Stage) {
		return result, validationError("stage", "invalid_path", "暂存路径无效")
	}
	// Systemd workload types (binary, systemd_service, systemd_timer) run on the
	// control plane in pure Go over existing SSH/SFTP + lightweight native Linux
	// commands with zero target-host Python requirement.
	if c.Identity.Type != "docker_compose" {
		return d.projectSystemdGo(ctx, ref, c)
	}
	transport, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return result, errors.New("remote command channel unavailable")
	}
	// No inputs or credentials in argv. Duplex never replays a started command.
	if ref.ComposeEngine == nil || c.Compose == nil {
		return result, dockerUnavailableError("engine_unverified", "无法核实 Docker Engine 绑定")
	}
	c.Compose.Engine = *ref.ComposeEngine
	script := composeProjectScript + "\n" + projectRestoreScript + "\n" + projectScript
	// Staging belongs to the SSH login, including on sudo targets.
	loginOnly := c.Op == "discard_stage" || c.Op == "check_stage"
	cmd := sudoPrefix(!loginOnly && ref.Target.UseSudo && ref.Target.Username != "root") + "python3 -I -c " + ShellQuote(script)
	err = transport.ExecDuplex(ctx, ref.Target, cmd, func(rw io.ReadWriter) error {
		if err := json.NewEncoder(rw).Encode(c); err != nil {
			return err
		}
		dec := json.NewDecoder(rw)
		dec.DisallowUnknownFields()
		return dec.Decode(&result)
	})
	if err != nil {
		return Site{}, mapRemoteError(err)
	}
	if result.Error != "" {
		return result, projectSiteError(result)
	}
	return result, nil
}

func projectSiteError(result Site) error {
	code, status := apperr.CodeConflict, 409
	if result.Error == "permission_denied" {
		code, status = apperr.CodeRemotePermissionDenied, 422
	}
	message := "目标机检查或执行失败"
	switch result.Error {
	case "docker_unavailable":
		status, code, message = 422, apperr.CodeDockerUnavailable, "无法核实目标机 Docker Engine 或 Compose v2"
	case "invalid_service":
		status, code, message = 400, apperr.CodeValidationError, "请选择本项目内的服务"
	case "build_failed":
		message = "目标机构建失败，正式目录未变更"
	case "pull_failed":
		message = "准备服务镜像失败，正式目录未变更"
	case "invalid_bind":
		message = "挂载来源缺失或超出允许范围"
	case "compose_config":
		message = "无法核实 Compose 配置和路径，请检查登记版本"
	case "unverified_ownership":
		message = "无法核实 Compose 项目资源归属"
	case "compose_up":
		message = "Compose 发布或等待就绪失败，请检查服务状态和日志"
	case "image_mismatch":
		message = "服务实际镜像与准备结果不一致"
	case "volume_mismatch":
		message = "服务实际挂载与声明不一致"
	case "preview_stale":
		message = "目标资源发生变化，请重新预览"
	case "invalid_stage":
		message = "无法核实上次传输的暂存目录，请检查目录归属与内容"
	case "env_write_failed":
		message = "写入服务环境文件失败"
	case "unit_write_failed", "timer_write_failed":
		message = "安装 systemd 单元失败"
	case "reload_failed":
		message = "重载 systemd 单元失败"
	case "start_failed":
		message = "systemd 启动失败，请查看任务输出"
	case "receipt_write_failed":
		message = "写入发布记录失败"
	case "invalid_calendar":
		status, code, message = 400, apperr.CodeValidationError, "目标机无法解析定时规则，请检查日历表达式"
	case "calendar_unavailable":
		message = "无法在目标机运行 systemd-analyze calendar"
	case "timer_running":
		message = "定时任务正在执行，请在结束后重新操作"
	case "timer_restore_failed":
		message = "未能恢复原定时计划，请核对定时器状态"
	}
	return apperr.New(status, code, message, map[string]any{"reason": result.Error, "path": result.Path, "service": result.Service})
}

type ProjectStage struct {
	Dir, Owner string
}

func (d *remoteDriver) StageProject(ctx context.Context, ref WorkloadRef, id string) (ProjectStage, func(), error) {
	if d.exec == nil || d.uploader == nil {
		return ProjectStage{}, nil, errors.New("remote project transfer unavailable")
	}
	dir, err := d.newStageDir(id)
	if err != nil {
		return ProjectStage{}, nil, err
	}
	token, err := d.randHex(16)
	if err != nil {
		return ProjectStage{}, nil, err
	}
	err = d.createOwnedStage(ctx, ref.Target, dir, token, io.Discard, func(cmd string) (string, int, error) {
		return d.execStreaming(ctx, ref.Target, cmd, io.Discard)
	})
	if err != nil {
		return ProjectStage{}, nil, err
	}
	return ProjectStage{Dir: dir, Owner: token}, func() { d.cleanupStageDir(ctx, ref.Target, dir, io.Discard) }, nil
}
func (d *remoteDriver) PutProject(ctx context.Context, ref WorkloadRef, stage, sha string, src io.Reader) error {
	if !isSafeStageDir(stage) || len(sha) != 64 || path.Base(sha) != sha {
		return errors.New("invalid transfer path")
	}
	return d.uploadFile(ctx, ref.Target, path.Join(stage, sha), src)
}

type RestoreBinding struct {
	ID             string `json:"id"`
	BackupID       string `json:"backup_id"`
	Version        int64  `json:"version"`
	Revision       int    `json:"revision"`
	Task           string `json:"task_id"`
	ManifestDigest string `json:"manifest_digest"`
	Target         string `json:"target"`
	FormatID       string `json:"format_id"`
	Mode           string `json:"mode"`
}
type RestoreCommand struct {
	RestoreBinding
	Owner       string          `json:"owner"`
	Permissions uint32          `json:"permissions"`
	Entries     json.RawMessage `json:"entries"`
}
type RestoreReceipt struct {
	RestoreBinding
	Identity      ProjectIdentity `json:"identity"`
	Phase         string          `json:"phase"`
	DirectoryID   []uint64        `json:"directory_id,omitempty"`
	SQLID         []uint64        `json:"sql_id,omitempty"`
	SQLSHA        string          `json:"sql_sha,omitempty"`
	DataID        []uint64        `json:"data_id,omitempty"`
	AwaitingStart bool            `json:"awaiting_start"`
	StartIntent   bool            `json:"start_intent,omitempty"`
	Cleaned       bool            `json:"cleaned,omitempty"`
}
