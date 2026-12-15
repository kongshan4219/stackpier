package updater

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	spconfig "github.com/kongshan4219/stackpier/internal/config"
)

var tag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-pre)?$`)

// Dispatch runs before web server initialization. Only the installed root
// worker may accept socket requests or apply the supervisor's staged update.
func Dispatch(args []string) (bool, error) {
	base := filepath.Base(args[0])
	if len(args) < 2 {
		if base == runner {
			return true, conflict
		}
		return false, nil
	}
	mode := args[1]
	switch mode {
	case "--stackpier-install-v1", "--serve-update", "--apply-update", "--prepare-backup-storage", "--probe-updater", "--run-update":
	default:
		if base == runner {
			return true, conflict
		}
		return false, nil
	}
	if base == runner && len(args) == 2 && mode == "--probe-updater" && os.Geteuid() != 0 {
		fmt.Println("stackpier-update/1")
		return true, nil
	}
	if os.Geteuid() != 0 {
		return true, errors.New("请使用 sudo 安装")
	}
	syscall.Umask(0077)
	i := installation(rootDir)
	exe, err := os.Executable()
	if err != nil {
		return true, err
	}
	installed := exe == i.path(runner) && trusted(exe, false) && trusted(rootDir, true)
	if installed && mode == "--serve-update" && len(args) == 2 {
		return true, i.serve()
	}
	stage, err := os.Getwd()
	if err != nil || len(args) != 3 || !tag.MatchString(args[2]) || !private(stage) {
		return true, conflict
	}
	version := args[2]
	if mode == "--apply-update" && installed {
		return true, i.apply(stage, version)
	}
	if mode == "--prepare-backup-storage" && installed {
		if err := i.checkApply(stage, version); err != nil {
			return true, err
		}
		return true, i.prepareUpgradeStorage()
	}
	if mode == "--stackpier-install-v1" && filepath.Dir(stage) == "/opt" && strings.HasPrefix(filepath.Base(stage), ".stackpier-install-") &&
		(installed || exe == filepath.Join(stage, binaryName)) {
		return true, i.install(stage, version)
	}
	return true, conflict
}

func runInstaller(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Stop the whole process group before rolling back, including a child
	// writing units if the shell timed out in the middle of the switch.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	err := cmd.Run()
	if err != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return err
}

func (i installation) apply(stage, version string) error {
	if err := i.checkApply(stage, version); err != nil {
		return err
	}
	return i.switchFiles(stage, true)
}

func (i installation) checkApply(stage, version string) error {
	if filepath.Dir(stage) != string(i) || !strings.HasPrefix(filepath.Base(stage), ".download-") ||
		!private(stage) || !trusted(i.path(pending), false) || !trusted(i.path(statusFile), false) {
		return conflict
	}
	op, err := i.record()
	name, _, _ := strings.Cut(textFile(i.path(pending)), "\n")
	if err != nil || op == nil || op.Kind != "update" || op.Status != "installing" || op.Version != version ||
		!Newer(textFile(i.path("VERSION")), version) || !backupName.MatchString(name) || op.Backup != i.path("backups", name) {
		return conflict
	}
	return nil
}

func (i installation) prepareUpgradeStorage() error {
	uid, gid, err := account()
	if err != nil {
		return err
	}
	return i.prepareBackupStorage(int(uid), int(gid))
}

// Provision the fixed default only during first installation or transition
// to M7. Never recreate a lost volume, follow a symlink or chown an old tree.
func (i installation) prepareBackupStorage(uid, gid int) error {
	path := i.path("workload-backups")
	if exists(path) || exists(i.path("data", spconfig.BackupUsageFile)) || supportsBackups(textFile(i.path("VERSION"))) {
		return nil
	}
	if exists(i.path("config.json")) {
		cfg, err := i.config(i.path("config.json"))
		if err != nil {
			return err
		}
		if cfg.BackupDir != "" && filepath.Clean(cfg.BackupDir) != path {
			return nil
		}
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	if err := os.Chown(path, uid, gid); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (i installation) switchFiles(stage string, replace bool) error {
	if err := i.checkLinks(); err != nil {
		return err
	}
	if replace {
		binary := filepath.Join(stage, binaryName)
		if !trusted(binary, false) {
			return conflict
		}
		if err := os.Chmod(binary, 0755); err != nil {
			return err
		}
		if err := i.replace(binary, "stackpier"); err != nil {
			return err
		}
	}
	if !trusted(i.path("stackpier"), false) {
		return conflict
	}
	// Check capability under the web UID before exposing any new executable
	// to a root socket-activated unit. Legacy binaries ignore unknown flags.
	uid, gid, err := account()
	if err != nil {
		return err
	}
	if err = checkRunner(i.path("stackpier"), uid, gid); err != nil {
		return err
	}
	for _, name := range units {
		path := filepath.Join(stage, name)
		if !trusted(path, false) {
			return conflict
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err = writeFile(i.path(name), b, 0644, 0); err != nil {
			return err
		}
	}
	// Manual restores replace the web binary only. The separate hard link
	// continues to run the latest updater even after a legacy restore.
	dir, err := os.MkdirTemp(string(i), ".runner-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err = os.Link(i.path("stackpier"), dir+"/"+runner); err != nil {
		return err
	}
	return os.Rename(dir+"/"+runner, i.path(runner))
}

func nextPort(start int) (int, error) {
	for port := start; port <= 65535; port++ {
		server, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil {
			return 0, err
		}
		return port, server.Close()
	}
	return 0, errors.New("没有可用的回环端口")
}

func (i installation) firstInstall(stage, version string) error {
	if _, err := user.Lookup("stackpier"); err != nil {
		if _, ok := err.(user.UnknownUserError); !ok {
			return err
		}
		if err := command("useradd", "--system", "--user-group", "--no-create-home", "--home-dir", string(i), "--shell", "/usr/sbin/nologin", "stackpier"); err != nil {
			return err
		}
	}
	uid, gid, err := account()
	if err != nil {
		return err
	}
	passwd, err := exec.Command("getent", "passwd", "stackpier").Output()
	if err != nil {
		return err
	}
	shell := filepath.Base(strings.TrimSpace(string(passwd)))
	if shell != "nologin" && shell != "false" {
		return errors.New("已有 stackpier 账号允许登录")
	}
	data := i.path("data")
	if err = os.Mkdir(data, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if st, err := os.Lstat(data); err != nil || !st.IsDir() {
		return conflict
	}
	if err = os.Chown(data, int(uid), int(gid)); err != nil {
		return err
	}
	if err = i.prepareBackupStorage(int(uid), int(gid)); err != nil {
		return err
	}
	generated := !exists(i.path("config.json"))
	cfg := config{Data: "./data", DB: "./data/stackpier.db", Artifacts: "./data/artifacts"}
	port := 8080
	if generated {
		key := make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return err
		}
		cfg.Key = hex.EncodeToString(key)
		port, err = nextPort(port)
		if err != nil {
			return err
		}
	}
	if err = i.switchFiles(stage, true); err != nil {
		return err
	}
	for {
		if generated {
			cfg.Listen = "127.0.0.1:" + strconv.Itoa(port)
			b, err := json.MarshalIndent(cfg, "", "  ")
			if err != nil {
				return err
			}
			if err = writeFile(i.path("config.json"), append(b, '\n'), 0640, int(gid)); err != nil {
				return err
			}
		}
		if err = i.start(); err == nil {
			break
		}
		if stop := systemctl("stop", unit); stop != nil {
			return stop
		}
		if !generated {
			return err
		}
		next, e := nextPort(port)
		if e != nil || next == port {
			return err
		}
		port = next
	}
	if err = writeFile(i.path("VERSION"), []byte(version+"\n"), 0644, 0); err != nil {
		return err
	}
	return os.Remove(i.path(initial))
}

func (i installation) enable() error {
	if err := systemctl("link", i.path(service)); err != nil {
		return err
	}
	if err := systemctl("enable", i.path(listener)); err != nil {
		return err
	}
	return i.activate()
}

func (i installation) install(stage, version string) error {
	out, err := exec.Command("systemctl", "--version").Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) < 2 {
		return errors.New("需要 systemd")
	}
	if n, _ := strconv.Atoi(fields[1]); n < 243 {
		return errors.New("安装器需要 systemd 243 或更高版本")
	}
	if err = os.Mkdir(string(i), 0755); err != nil && !os.IsExist(err) {
		return err
	}
	lock, err := i.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = os.Chmod(string(i), 0755); err != nil {
		return err
	}
	state, err := i.unitState()
	if err != nil {
		return err
	}
	if exists(i.path(pending)) {
		if err = i.recover(); err != nil {
			return err
		}
	}
	if err = i.checkLinks(); err != nil {
		return err
	}
	if !exists(i.path("VERSION")) {
		if !exists(i.path(initial)) {
			entries, err := os.ReadDir(string(i))
			if err != nil || len(entries) != 0 {
				return errors.New("安装目录已有未登记文件，请先核对")
			}
			if err = writeFile(i.path(initial), []byte(version), 0600, 0); err != nil {
				return err
			}
		} else if state != "not-found" {
			if err = systemctl("stop", unit); err != nil {
				return err
			}
		}
		if err = i.firstInstall(stage, version); err != nil {
			return err
		}
		if err = i.enable(); err != nil {
			return err
		}
	} else {
		if _, err = i.config(i.path("config.json")); err != nil {
			return err
		}
		if !trusted(i.path("VERSION"), false) {
			return conflict
		}
		if err = os.Chmod(i.path("VERSION"), 0644); err != nil {
			return err
		}
		if CompatibleRestore(textFile(i.path("VERSION"))) && !CompatibleRestore(version) {
			return errors.New(RollbackRestriction)
		}
		if reason := InspectBackupImpact(string(i)).Restriction(version); reason != "" && supportsBackups(textFile(i.path("VERSION"))) {
			return errors.New(reason)
		}
		if supportsBackups(version) {
			if err = i.prepareUpgradeStorage(); err != nil {
				return err
			}
		}
		if textFile(i.path("VERSION")) == version {
			if err = i.start(); err != nil {
				return err
			}
			if err = i.switchFiles(stage, false); err != nil {
				return err
			}
			if err = i.enable(); err != nil {
				return err
			}
		} else {
			scope := ""
			if exists(i.path(service)) && exists(i.path(listener)) {
				scope = "legacy"
				if exists(i.path(runner)) {
					scope = "updater"
				}
			}
			if err = i.upgrade(version, scope, nil, func() error { return i.switchFiles(stage, true) }); err != nil {
				return err
			}
			if scope == "" {
				if err = i.enable(); err != nil {
					return err
				}
			}
		}
	}
	// Retire the obsolete worker only after the replacement has answered a
	// real socket probe. No historical backup is rewritten.
	if path := i.path("update.py"); trusted(path, false) {
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	if op, err := i.record(); err != nil {
		if err = os.Rename(i.path(statusFile), i.path("update-status.invalid")); err != nil {
			return err
		}
	} else if op.active() {
		if err = i.report(op, "failed", "上次更新中断，管理员已重新验证本机服务。"); err != nil {
			return err
		}
	}
	cfg, err := i.config(i.path("config.json"))
	if err != nil {
		return err
	}
	fmt.Printf("StackPier %s 已就绪，nginx 上游 http://%s，配置 %s\n", version, cfg.addr, i.path("config.json"))
	return nil
}
