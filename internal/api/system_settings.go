package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
)

const systemSettingsPath = "/api/v1/system/settings"

// ConfigOperation describes the latest managed config apply or restart status.
type ConfigOperation struct {
	Action  string `json:"action"`
	Status  string `json:"status"`
	Updated string `json:"updated_at"`
	Message string `json:"message"`
}

func (op *ConfigOperation) active() bool {
	return op != nil && op.Status == "restarting"
}

type configApplyRequest struct {
	Action           string `json:"action"`
	ExpectedRevision string `json:"expected_revision"`
	Restart          bool   `json:"restart"`
	ConfigJSON       string `json:"config_json"`
}

type configApplyReply struct {
	OK         bool             `json:"ok"`
	Restarted  bool             `json:"restarted"`
	Restarting bool             `json:"restarting"`
	Revision   string           `json:"revision"`
	Operation  *ConfigOperation `json:"operation"`
	Error      string           `json:"error"`
}

func requestConfigApply(ctx context.Context, socket string, req configApplyRequest) (configApplyReply, error) {
	req.Action = "apply_config"
	raw, err := json.Marshal(req)
	var reply configApplyReply
	if err != nil {
		return reply, err
	}
	err = exchangeUpdate(ctx, socket, string(raw), &reply)
	return reply, err
}

func requestServiceRestart(ctx context.Context, socket string) (configApplyReply, error) {
	var reply configApplyReply
	err := exchangeUpdate(ctx, socket, `{"action":"restart"}`, &reply)
	return reply, err
}

func (u *SystemUpdates) isManagedInstall() bool {
	return u != nil && u.root == "/opt/stackpier-server"
}

func (u *SystemUpdates) configOperation() *ConfigOperation {
	if u == nil || u.root == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(u.root, "config-status.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var record struct {
		ConfigOperation
		PID int `json:"pid"`
	}
	if err != nil || json.Unmarshal(raw, &record) != nil || record.Status == "" {
		return nil
	}
	if record.active() && record.PID > 0 {
		if _, err := os.Stat("/proc/" + strconv.Itoa(record.PID)); errors.Is(err, os.ErrNotExist) {
			record.Status = "failed"
			record.Message = "重启验证进程已中断，请在主机检查 StackPier 服务状态与配置。"
		}
	}
	return &record.ConfigOperation
}

// SystemSettings handles reading and updating config.json via /api/v1/system/settings.
type SystemSettings struct {
	configPath string
	running    config.Config
	updates    *SystemUpdates
	logger     *slog.Logger
	mu         sync.Mutex
}

// NewSystemSettings constructs a SystemSettings handler bound to configPath and running config.
func NewSystemSettings(configPath string, running config.Config, updates *SystemUpdates, logger *slog.Logger) *SystemSettings {
	absPath, err := filepath.Abs(configPath)
	if err == nil {
		configPath = absPath
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &SystemSettings{
		configPath: configPath,
		running:    running,
		updates:    updates,
		logger:     logger,
	}
}

// RegisterSystemSettingsRoutes attaches the system settings endpoints to mux.
func RegisterSystemSettingsRoutes(mux *http.ServeMux, s *SystemSettings) {
	if s == nil {
		return
	}
	mux.HandleFunc("GET "+systemSettingsPath, s.get)
	mux.HandleFunc("PUT "+systemSettingsPath, s.update)
	mux.HandleFunc("POST "+systemSettingsPath+"/master-key", s.updateMasterKey)
	mux.HandleFunc("POST "+systemSettingsPath+"/restart", s.restart)
}

type readOnlySettings struct {
	DataDir             string `json:"data_dir"`
	DataDirResolved     string `json:"data_dir_resolved"`
	DBPath              string `json:"db_path"`
	DBPathResolved      string `json:"db_path_resolved"`
	ArtifactDirResolved string `json:"artifact_dir_resolved"`
}

type settingsDefaults struct {
	MinMaxArtifactSizeBytes int64               `json:"min_max_artifact_size_bytes"`
	MinMonitorIntervalSec   int                 `json:"min_monitor_interval_sec"`
	MinMonitorRetentionDays int                 `json:"min_monitor_retention_days"`
	MinProbeTimeoutSec      int                 `json:"min_probe_timeout_sec"`
	MinTaskMaxConcurrency   int                 `json:"min_task_max_concurrency"`
	MinTaskOutputMaxBytes   int                 `json:"min_task_output_max_bytes"`
	MinMasterKeyLength      int                 `json:"min_master_key_length"`
	BackupLimits            config.BackupLimits `json:"backup_limits"`
}

type systemSettingsResponse struct {
	ConfigPath              string                  `json:"config_path"`
	Mode                    string                  `json:"mode"`
	CanWrite                bool                    `json:"can_write"`
	CanRestart              bool                    `json:"can_restart"`
	ReadOnlyReason          string                  `json:"readonly_reason,omitempty"`
	Revision                string                  `json:"revision"`
	RestartRequired         bool                    `json:"restart_required"`
	PendingFields           []string                `json:"pending_fields"`
	MasterKeyConfigured     bool                    `json:"master_key_configured"`
	MasterKeyChangedPending bool                    `json:"master_key_changed_pending"`
	ReadOnly                readOnlySettings        `json:"readonly"`
	Settings                config.EditableSettings     `json:"settings"`
	Defaults                settingsDefaults            `json:"defaults"`
	BackupStorageInspection backup.PathInspectionReport `json:"backup_storage_inspection"`
	LastOperation           *ConfigOperation            `json:"last_operation"`
}

func (s *SystemSettings) capabilities(ctx context.Context) (mode string, canWrite, canRestart bool, reason string) {
	if s.updates != nil && s.updates.isManagedInstall() {
		mode = "managed"
		if !s.updates.ready() {
			return mode, false, false, "本机更新服务不可用，暂时无法在线修改配置文件。"
		}
		if s.updates.configManage == nil || !s.updates.configManage(ctx) {
			return mode, false, false, "当前更新服务版本不支持在线修改配置，请先在「系统更新」升级或运行新版安装脚本。"
		}
		return mode, true, true, ""
	}
	mode = "standalone"
	if err := config.CheckWritable(s.configPath); err != nil {
		return mode, false, false, "当前进程对配置文件或所在目录没有写入权限，请在主机修改配置。"
	}
	return mode, true, false, ""
}

func (s *SystemSettings) buildResponse(ctx context.Context, snap config.FileSnapshot, opOverride *ConfigOperation) systemSettingsResponse {
	mode, canWrite, canRestart, reason := s.capabilities(ctx)
	pending, keyChanged := config.PendingFields(s.running, snap.Resolved)
	if pending == nil {
		pending = []string{}
	}
	var lastOp *ConfigOperation
	if opOverride != nil {
		lastOp = opOverride
	} else if s.updates != nil {
		lastOp = s.updates.configOperation()
	}
	return systemSettingsResponse{
		ConfigPath:              s.configPath,
		Mode:                    mode,
		CanWrite:                canWrite,
		CanRestart:              canRestart,
		ReadOnlyReason:          reason,
		Revision:                snap.Revision,
		RestartRequired:         len(pending) > 0,
		PendingFields:           pending,
		MasterKeyConfigured:     strings.TrimSpace(snap.Resolved.MasterKey) != "",
		MasterKeyChangedPending: keyChanged,
		ReadOnly: readOnlySettings{
			DataDir:             snap.Raw.DataDir,
			DataDirResolved:     snap.Resolved.DataDir,
			DBPath:              snap.Raw.DBPath,
			DBPathResolved:      snap.Resolved.DBPath,
			ArtifactDirResolved: snap.Resolved.ArtifactDir,
		},
		Settings: snap.Editable(),
		Defaults: settingsDefaults{
			MinMaxArtifactSizeBytes: config.MinMaxArtifactSizeBytes,
			MinMonitorIntervalSec:   config.MinMonitorIntervalSec,
			MinMonitorRetentionDays: config.MinMonitorRetentionDays,
			MinProbeTimeoutSec:      config.MinProbeTimeoutSec,
			MinTaskMaxConcurrency:   config.MinTaskMaxConcurrency,
			MinTaskOutputMaxBytes:   config.MinTaskOutputMaxBytes,
			MinMasterKeyLength:      config.MinMasterKeyLength,
			BackupLimits:            config.DefaultBackupLimits(),
		},
		BackupStorageInspection: backup.InspectBackupPaths(snap.Resolved.WorkloadBackupDir, snap.Resolved.BackupIndependentDir),
		LastOperation:           lastOp,
	}
}

func (s *SystemSettings) get(w http.ResponseWriter, r *http.Request) {
	if err := requireEmptyQuery(r); err != nil {
		WriteError(w, err)
		return
	}
	snap, err := config.LoadSnapshot(s.configPath)
	if err != nil {
		WriteError(w, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "无法读取或解析当前配置文件，请检查主机上的 config.json。", nil))
		return
	}
	WriteData(w, http.StatusOK, s.buildResponse(r.Context(), snap, nil))
}

func (s *SystemSettings) update(w http.ResponseWriter, r *http.Request) {
	if err := requireEmptyQuery(r); err != nil {
		WriteError(w, err)
		return
	}
	var input struct {
		Revision string                  `json:"revision"`
		Restart  bool                    `json:"restart"`
		Settings config.EditableSettings `json:"settings"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if strings.TrimSpace(input.Revision) == "" {
		WriteError(w, apperr.New(http.StatusBadRequest, apperr.CodeValidationError, "缺少配置修订号，请刷新页面后重试。", map[string]any{"field": "revision", "reason": "required"}))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	mode, canWrite, canRestart, reason := s.capabilities(r.Context())
	if !canWrite {
		status := http.StatusServiceUnavailable
		code := apperr.CodeUpdateUnavailable
		if mode == "standalone" {
			status = http.StatusConflict
			code = apperr.CodeConflict
		}
		WriteError(w, apperr.New(status, code, reason, map[string]any{"reason": "config_readonly"}))
		return
	}
	if input.Restart && !canRestart {
		WriteError(w, apperr.New(http.StatusConflict, apperr.CodeConflict, "当前运行模式不支持在线重启服务，请取消重启选项并手动重启。", map[string]any{"reason": "restart_unsupported"}))
		return
	}

	current, err := config.LoadSnapshot(s.configPath)
	if err != nil {
		WriteError(w, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "无法读取当前配置文件。", nil))
		return
	}
	if input.Revision != current.Revision {
		WriteError(w, apperr.New(http.StatusConflict, apperr.CodeConflict, "配置文件已被其他操作修改，请刷新后重新核对。", map[string]any{"reason": "revision_changed"}))
		return
	}

	managed := mode == "managed"
	nextSnap, encoded, err := config.BuildUpdatedConfig(current, input.Settings, filepath.Dir(s.configPath), managed)
	if err != nil {
		WriteError(w, mapConfigValidationError(err))
		return
	}
	s.applyAndRespond(w, r, mode, current.Revision, nextSnap, encoded, input.Restart, false)
}

func (s *SystemSettings) updateMasterKey(w http.ResponseWriter, r *http.Request) {
	if err := requireEmptyQuery(r); err != nil {
		WriteError(w, err)
		return
	}
	var input struct {
		Revision     string `json:"revision"`
		NewMasterKey string `json:"new_master_key"`
		Restart      bool   `json:"restart"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if strings.TrimSpace(input.Revision) == "" {
		WriteError(w, apperr.New(http.StatusBadRequest, apperr.CodeValidationError, "缺少配置修订号，请刷新页面后重试。", map[string]any{"field": "revision", "reason": "required"}))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	mode, canWrite, canRestart, reason := s.capabilities(r.Context())
	if !canWrite {
		status := http.StatusServiceUnavailable
		code := apperr.CodeUpdateUnavailable
		if mode == "standalone" {
			status = http.StatusConflict
			code = apperr.CodeConflict
		}
		WriteError(w, apperr.New(status, code, reason, map[string]any{"reason": "config_readonly"}))
		return
	}
	if input.Restart && !canRestart {
		WriteError(w, apperr.New(http.StatusConflict, apperr.CodeConflict, "当前运行模式不支持在线重启服务，请先仅保存后手动重启。", map[string]any{"reason": "restart_unsupported"}))
		return
	}

	current, err := config.LoadSnapshot(s.configPath)
	if err != nil {
		WriteError(w, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "无法读取当前配置文件。", nil))
		return
	}
	if input.Revision != current.Revision {
		WriteError(w, apperr.New(http.StatusConflict, apperr.CodeConflict, "配置文件已被其他操作修改，请刷新后重新核对。", map[string]any{"reason": "revision_changed"}))
		return
	}

	managed := mode == "managed"
	nextSnap, encoded, err := config.BuildUpdatedMasterKey(current, input.NewMasterKey, filepath.Dir(s.configPath), managed)
	if err != nil {
		WriteError(w, mapConfigValidationError(err))
		return
	}
	s.applyAndRespond(w, r, mode, current.Revision, nextSnap, encoded, input.Restart, true)
}

func (s *SystemSettings) restart(w http.ResponseWriter, r *http.Request) {
	if err := requireEmptyQuery(r); err != nil {
		WriteError(w, err)
		return
	}
	if err := requireEmptyBody(w, r); err != nil {
		WriteError(w, err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	mode, _, canRestart, reason := s.capabilities(r.Context())
	if !canRestart {
		if mode == "managed" {
			WriteError(w, apperr.New(http.StatusServiceUnavailable, apperr.CodeUpdateUnavailable, reason, nil))
		} else {
			WriteError(w, apperr.New(http.StatusConflict, apperr.CodeConflict, "独立运行模式不支持在控制台直接重启服务，请在主机手动重启 StackPier。", map[string]any{"reason": "restart_unsupported"}))
		}
		return
	}
	if s.updates.db != nil {
		if err := s.updates.checkIdle(r.Context()); err != nil {
			WriteError(w, err)
			return
		}
	}
	snap, err := config.LoadSnapshot(s.configPath)
	if err != nil {
		WriteError(w, apperr.New(http.StatusConflict, apperr.CodeConflict, "当前配置文件校验未通过，已阻止重启。", map[string]any{"reason": "invalid_config"}))
		return
	}
	reply, err := s.updates.restartSvc(r.Context())
	if err != nil {
		WriteError(w, apperr.New(http.StatusServiceUnavailable, apperr.CodeUpdateUnavailable, "本机更新服务无法执行重启，请检查服务状态。", nil))
		return
	}
	if reply.Error != "" || !reply.OK {
		WriteError(w, mapUpdaterConfigError(reply.Error))
		return
	}
	s.logger.Info("system service restart requested via settings")
	WriteData(w, http.StatusAccepted, s.buildResponse(r.Context(), snap, reply.Operation))
}

func (s *SystemSettings) applyAndRespond(
	w http.ResponseWriter,
	r *http.Request,
	mode string,
	expectedRevision string,
	nextSnap config.FileSnapshot,
	encoded []byte,
	restart bool,
	isMasterKey bool,
) {
	if restart && s.updates != nil && s.updates.db != nil {
		if err := s.updates.checkIdle(r.Context()); err != nil {
			WriteError(w, err)
			return
		}
	}
	if mode == "managed" {
		reply, err := s.updates.applyConfig(r.Context(), configApplyRequest{
			ExpectedRevision: expectedRevision,
			Restart:          restart,
			ConfigJSON:       string(encoded),
		})
		if err != nil {
			WriteError(w, apperr.New(http.StatusServiceUnavailable, apperr.CodeUpdateUnavailable, "本机更新服务暂时不可用，未修改配置文件。", nil))
			return
		}
		if reply.Error != "" || !reply.OK {
			WriteError(w, mapUpdaterConfigError(reply.Error))
			return
		}
		if isMasterKey {
			s.logger.Info("system master_key updated via managed updater", slog.Bool("restart", restart))
		} else {
			s.logger.Info("system settings updated via managed updater", slog.Bool("restart", restart), slog.String("summary", nextSnap.Resolved.RedactedString()))
		}
		status := http.StatusOK
		if restart {
			status = http.StatusAccepted
		}
		WriteData(w, status, s.buildResponse(r.Context(), nextSnap, reply.Operation))
		return
	}

	if err := config.ReplaceConfigAtomic(s.configPath, encoded); err != nil {
		WriteError(w, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "写入配置文件失败，请检查文件权限和磁盘空间。", nil))
		return
	}
	if isMasterKey {
		s.logger.Info("system master_key updated in config.json")
	} else {
		s.logger.Info("system settings updated in config.json", slog.String("summary", nextSnap.Resolved.RedactedString()))
	}
	WriteData(w, http.StatusOK, s.buildResponse(r.Context(), nextSnap, nil))
}

func mapConfigValidationError(err error) *apperr.AppError {
	var vErr *config.ValidationError
	if errors.As(err, &vErr) && vErr != nil {
		details := map[string]any{"reason": vErr.Reason}
		if vErr.Field != "" {
			details["field"] = vErr.Field
		}
		return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, vErr.Message, details)
	}
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, err.Error(), map[string]any{"reason": "invalid_config"})
}

// UpdateProgrammatic atomically applies a controlled mutation to config.json
// for verified internal workflows such as storage migration and legacy conversion.
func (s *SystemSettings) UpdateProgrammatic(ctx context.Context, mutate func(*config.EditableSettings) error) error {
	if s == nil {
		return apperr.New(http.StatusServiceUnavailable, apperr.CodeUpdateUnavailable, "系统设置服务不可用", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mode, canWrite, _, reason := s.capabilities(ctx)
	if !canWrite {
		return apperr.New(http.StatusConflict, apperr.CodeConflict, reason, map[string]any{"reason": "config_readonly"})
	}
	current, err := config.LoadSnapshot(s.configPath)
	if err != nil {
		return err
	}
	edit := current.Editable()
	if err := mutate(&edit); err != nil {
		return err
	}
	_, encoded, err := config.BuildUpdatedConfig(current, edit, filepath.Dir(s.configPath), mode == "managed")
	if err != nil {
		return mapConfigValidationError(err)
	}
	if mode == "managed" {
		reply, err := s.updates.applyConfig(ctx, configApplyRequest{
			ExpectedRevision: current.Revision,
			Restart:          false,
			ConfigJSON:       string(encoded),
		})
		if err != nil {
			return apperr.New(http.StatusServiceUnavailable, apperr.CodeUpdateUnavailable, "本机更新服务暂时不可用，未修改配置文件。", nil)
		}
		if reply.Error != "" || !reply.OK {
			return mapUpdaterConfigError(reply.Error)
		}
		return nil
	}
	return config.ReplaceConfigAtomic(s.configPath, encoded)
}

func mapUpdaterConfigError(code string) *apperr.AppError {
	switch code {
	case "revision_changed":
		return apperr.New(http.StatusConflict, apperr.CodeConflict, "配置文件已被其他操作修改，请刷新后重新核对。", map[string]any{"reason": "revision_changed"})
	case "invalid_config":
		return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, "本机更新服务校验配置未通过，请核对路径、端口与参数。", map[string]any{"reason": "invalid_config"})
	case "conflict":
		return apperr.New(http.StatusConflict, apperr.CodeConflict, "有系统更新或维护操作正在进行，请稍后再试。", map[string]any{"reason": "busy"})
	default:
		return apperr.New(http.StatusServiceUnavailable, apperr.CodeUpdateUnavailable, "本机更新服务无法应用配置，请检查服务状态。", nil)
	}
}
