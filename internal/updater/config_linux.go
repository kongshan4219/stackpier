package updater

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	spconfig "github.com/kongshan4219/stackpier/internal/config"
)

const configStatusFile = "config-status.json"

type configOperation struct {
	Action  string `json:"action"`
	Status  string `json:"status"`
	Updated string `json:"updated_at"`
	Message string `json:"message"`
	PID     int    `json:"pid,omitempty"`
}

func (i installation) reportConfig(op *configOperation, status, message string) error {
	if op == nil {
		return nil
	}
	op.Status = status
	op.Message = message
	op.Updated = time.Now().UTC().Format(time.RFC3339)
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	return writeFile(i.path(configStatusFile), append(b, '\n'), 0644, 0)
}

func (i installation) validateCandidateConfig(oldRaw, newRaw []byte) error {
	oldSnap, err := spconfig.ParseAndValidateBytes(oldRaw, string(i), true)
	if err != nil {
		return err
	}
	newSnap, err := spconfig.ParseAndValidateBytes(newRaw, string(i), true)
	if err != nil {
		return err
	}
	if newSnap.Raw.DataDir != oldSnap.Raw.DataDir || newSnap.Raw.DBPath != oldSnap.Raw.DBPath ||
		newSnap.Resolved.DataDir != oldSnap.Resolved.DataDir || newSnap.Resolved.DBPath != oldSnap.Resolved.DBPath {
		return errors.New("data_dir and db_path cannot be modified online")
	}
	if _, err := i.configBytes(newRaw); err != nil {
		return err
	}
	return nil
}

func (i installation) applyConfigRequest(line string, send func(any)) error {
	if i.blocked() {
		return conflict
	}
	var req struct {
		Action           string `json:"action"`
		ExpectedRevision string `json:"expected_revision"`
		Restart          bool   `json:"restart"`
		ConfigJSON       string `json:"config_json"`
	}
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Action != "apply_config" || req.ExpectedRevision == "" || req.ConfigJSON == "" {
		return conflict
	}
	oldRaw, err := os.ReadFile(i.path("config.json"))
	if err != nil {
		return err
	}
	if spconfig.RevisionForBytes(oldRaw) != req.ExpectedRevision {
		send(reply{"error": "revision_changed"})
		return nil
	}
	newRaw := []byte(req.ConfigJSON)
	if !bytes.HasSuffix(newRaw, []byte("\n")) {
		newRaw = append(newRaw, '\n')
	}
	if err := i.validateCandidateConfig(oldRaw, newRaw); err != nil {
		send(reply{"error": "invalid_config"})
		return nil
	}
	_, gid, err := account()
	if err != nil {
		return err
	}
	newRev := spconfig.RevisionForBytes(newRaw)
	if !req.Restart {
		if err := writeFile(i.path("config.json"), newRaw, 0640, int(gid)); err != nil {
			return err
		}
		send(reply{"ok": true, "restarted": false, "revision": newRev})
		return nil
	}

	op := &configOperation{Action: "apply_config", PID: os.Getpid()}
	if err := i.reportConfig(op, "restarting", "正在写入新配置并重启 StackPier 服务…"); err != nil {
		return err
	}
	if err := writeFile(i.path("config.json"), newRaw, 0640, int(gid)); err != nil {
		_ = i.reportConfig(op, "failed", "无法写入配置文件，未重启服务。")
		return err
	}
	send(reply{"ok": true, "restarting": true, "revision": newRev, "operation": op})
	// Allow the HTTP 202 response to flush before restarting the web service.
	time.Sleep(150 * time.Millisecond)

	if err := i.restartAndVerify(); err == nil {
		return i.reportConfig(op, "succeeded", "新配置已生效，服务已通过健康与鉴权检查。")
	}
	// Roll back to the previous config.json and verify recovery.
	if err := writeFile(i.path("config.json"), oldRaw, 0640, int(gid)); err != nil {
		return i.reportConfig(op, "failed", "新配置启动失败且无法写回原配置，请在主机查看 journalctl -u stackpier。")
	}
	if err := i.restartAndVerify(); err != nil {
		return i.reportConfig(op, "failed", "新配置启动失败且回滚后未通过健康检查，请在主机查看 journalctl -u stackpier。")
	}
	return i.reportConfig(op, "rolled_back", "新配置重启后未通过健康与鉴权检查，已自动恢复原配置并重新拉起服务。")
}

func (i installation) restartRequest(line string, send func(any)) error {
	if i.blocked() {
		return conflict
	}
	var req struct {
		Action string `json:"action"`
	}
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Action != "restart" {
		return conflict
	}
	raw, err := os.ReadFile(i.path("config.json"))
	if err != nil {
		return err
	}
	if _, err := spconfig.ParseAndValidateBytes(raw, string(i), true); err != nil {
		send(reply{"error": "invalid_config"})
		return nil
	}
	if _, err := i.configBytes(raw); err != nil {
		send(reply{"error": "invalid_config"})
		return nil
	}
	op := &configOperation{Action: "restart", PID: os.Getpid()}
	if err := i.reportConfig(op, "restarting", "正在重启 StackPier 服务并验证配置…"); err != nil {
		return err
	}
	send(reply{"ok": true, "restarting": true, "operation": op})
	time.Sleep(150 * time.Millisecond)

	if err := i.restartAndVerify(); err != nil {
		return i.reportConfig(op, "failed", "重启后 30 秒内未通过健康与鉴权检查，请查看 journalctl -u stackpier。")
	}
	return i.reportConfig(op, "succeeded", "服务已重启并通过健康与鉴权检查。")
}

func (i installation) restartAndVerify() error {
	if err := systemctl("restart", unit); err != nil {
		return err
	}
	return i.waitReady()
}
