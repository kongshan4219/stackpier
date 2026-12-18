package updater

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

func officialRelease(version string, prepare func(func() error) error) error {
	var meta bytes.Buffer
	client := &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx := context.Background()
	if err := fetch(ctx, client, "https://api.github.com/repos/kongshan4219/stackpier/releases/latest", 2<<20, &meta); err != nil {
		return err
	}
	digest, err := manifestDigest(meta.Bytes(), version)
	if err != nil {
		return err
	}
	return run(ctx, &http.Client{Timeout: 180 * time.Second, CheckRedirect: checkRedirect}, rootDir, version, digest, prepare, "/bin/bash")
}

type operation struct {
	Kind     string `json:"kind"`
	Version  string `json:"version"`
	Previous string `json:"previous_version"`
	Backup   string `json:"backup"`
	Message  string `json:"message"`
	PID      int    `json:"pid"`
	Status   string `json:"status"`
	Updated  string `json:"updated_at"`
}

func (o *operation) active() bool {
	return o != nil && o.Status != "succeeded" && o.Status != "failed" && o.Status != "rolled_back"
}

func (i installation) record() (*operation, error) {
	b, err := os.ReadFile(i.path(statusFile))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var op operation
	if json.Unmarshal(b, &op) != nil || op.Status == "" {
		return nil, errors.New("无法读取更新状态")
	}
	return &op, nil
}

func (i installation) report(op *operation, status, message string) error {
	if op == nil {
		return nil
	}
	op.Status, op.Message, op.Updated = status, message, time.Now().UTC().Format(time.RFC3339)
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	return writeFile(i.path(statusFile), append(b, '\n'), 0644, 0)
}

func (i installation) blocked() bool {
	op, err := i.record()
	return err != nil || op.active() || exists(i.path(pending)) || exists(i.path(initial))
}

type reply map[string]any

var conflict = errors.New("本机安装状态不允许该操作")

func (i installation) perform(version, source string, send func(any)) error {
	current := textFile(i.path("VERSION"))
	if i.blocked() || source != "" && InspectBackupImpact(string(i)).Restriction(version) != "" || source == "" && !Newer(current, version) {
		return conflict
	}
	op := &operation{Version: version, Previous: current, PID: os.Getpid(), Kind: "update"}
	phase := "downloading"
	if source != "" {
		op.Kind = "restore"
		phase = "backing_up"
	}
	if err := i.report(op, phase, ""); err != nil {
		return err
	}
	// Once persisted, browser disconnects must not cancel the transaction.
	var err error
	if source != "" {
		send(reply{"operation": op})
		err = i.upgrade(version, "", op, func() error { return i.manual(source) })
	} else {
		send(op)
		err = officialRelease(version, func(apply func() error) error {
			return i.upgrade(version, "updater", op, apply)
		})
	}
	if err == nil {
		message := "程序、更新服务和 systemd 配置已更新并通过验证。"
		if source != "" {
			message = "目标版本已通过健康与鉴权检查。"
		}
		return i.report(op, "succeeded", message)
	}
	fmt.Fprintln(os.Stderr, "更新失败", err)
	switch {
	case op.Status == "rolled_back":
		return nil
	case exists(i.path(pending)) || op.Status == "rolling_back":
		return i.report(op, "recovery_required", "恢复未完成，请管理员检查备份与服务日志并重新运行安装脚本。")
	case op.Status == "downloading":
		return i.report(op, "failed", "版本、程序或安装脚本校验失败，或下载未完成。未切换版本。")
	case i.waitReady() != nil:
		return i.report(op, "recovery_required", "原服务未通过检查，请管理员检查服务日志和备份。")
	default:
		return i.report(op, "failed", "备份或切换失败，请检查可用空间和服务日志。")
	}
}

func (i installation) lock() (*os.File, error) {
	if !trusted(string(i), true) {
		return nil, errors.New("安装目录须由 root 独占写入")
	}
	f, err := os.OpenFile(string(i), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

var idPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (i installation) request(line string, send func(any)) error {
	// During activation the previous process still holds the install lock.
	if line == `{"action":"probe"}` {
		if !trusted(i.path(runner), false) || !sameFile("/proc/self/exe", i.path(runner)) {
			return conflict
		}
		digest, err := hashFile("/proc/self/exe")
		if err != nil {
			return err
		}
		send(reply{"self_update": true, "config_manage": true, "sha256": digest})
		return nil
	}
	lock, err := i.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, name := range []string{"config.json", "VERSION", unit, runner, "stackpier"} {
		if !trusted(i.path(name), false) {
			return conflict
		}
	}
	if state, err := i.unitState(); err != nil || state != "loaded" {
		return conflict
	}
	if _, err = i.config(i.path("config.json")); err != nil {
		return err
	}
	if validVersion.MatchString(line) {
		return i.perform(line, "", send)
	}
	var head struct {
		Action string `json:"action"`
	}
	if json.Unmarshal([]byte(line), &head) == nil {
		switch head.Action {
		case "apply_config":
			return i.applyConfigRequest(line, send)
		case "restart":
			return i.restartRequest(line, send)
		}
	}
	var req map[string]string
	if json.Unmarshal([]byte(line), &req) != nil {
		return conflict
	}
	action, id, version := req["action"], req["id"], req["version"]
	if action == "upgrade" && len(req) == 2 {
		return i.perform(version, "", send)
	}
	if action == "list" && len(req) == 1 {
		items, err := i.backups(i.blocked(), "")
		if err != nil {
			return err
		}
		send(reply{"backups": items, "certificate_check": true})
		return nil
	}
	if i.blocked() || !idPattern.MatchString(id) {
		return conflict
	}
	items, err := i.backups(false, id)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		send(reply{"error": "not_found"})
		return nil
	}
	item := items[0]
	if action == "delete" && len(req) == 2 {
		st, err := os.Lstat(item.path)
		if err != nil || backupID(st) != id {
			return conflict
		}
		if err = os.RemoveAll(item.path); err != nil {
			return err
		}
		op, err := i.record()
		if err != nil {
			return err
		}
		if op != nil && op.Backup == item.path {
			op.Backup = ""
			if err = i.report(op, op.Status, op.Message); err != nil {
				return err
			}
		}
		send(reply{"deleted": id})
		return nil
	}
	if action != "restore" || !(len(req) == 3 || len(req) == 4 && req["certificate_check"] == "required") || version != item.Version {
		return conflict
	}
	if InspectBackupImpact(string(i)).Restriction(version) == BackupGenerationUnsupported {
		send(reply{"error": BackupGenerationUnsupported})
		return nil
	}
	if reason := i.compatibility(item.path, version, true); reason != "" {
		if reason == CertificateSnapshotInvalid {
			send(reply{"error": reason})
			return nil
		}
		return conflict
	}
	return i.perform(version, item.path, send)
}

func (i installation) serve() error {
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(conn, 256<<10)).ReadString('\n')
	if err != nil {
		return err
	}
	sent := false
	send := func(body any) {
		sent = true
		conn.SetWriteDeadline(time.Now().Add(4 * time.Second))
		_ = json.NewEncoder(conn).Encode(body)
	}
	err = i.request(strings.TrimSuffix(line, "\n"), send)
	if err != nil && !sent {
		send(reply{"error": "conflict"})
		return nil
	}
	return err
}
