package updater

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	spconfig "github.com/kongshan4219/stackpier/internal/config"
)

func (i installation) mark(dir, scope string) error {
	boot := textFile("/proc/sys/kernel/random/boot_id")
	if boot == "" {
		return errors.New("无法读取启动标识")
	}
	data := filepath.Base(dir) + "\n" + boot + "\n"
	if scope != "" {
		data += scope + "\n"
	}
	if err := writeFile(i.path(pending), []byte(data), 0644, 0); err != nil {
		return err
	}
	return command("sync", "-f", string(i))
}

func (i installation) finish() error {
	if err := command("sync", "-f", string(i)); err != nil {
		return err
	}
	if err := os.Remove(i.path(pending)); err != nil {
		return err
	}
	return command("sync", "-f", string(i))
}

func (i installation) snapshot(dir, scope string, templates bool) error {
	cfg, err := i.config(i.path("config.json"))
	if err != nil {
		return err
	}
	// Keep pre-M6 bootstrap snapshots usable. Once the store generation
	// supports certificates or the vault exists, validate the whole set.
	verify := supportsBackups(textFile(i.path("VERSION"))) || exists(i.path("data", ".certificate.key")) || exists(i.path("data", "cert"))
	var before certificateState
	if verify {
		if before, err = inspectPlatform(i.path("data"), cfg.db, true); err != nil {
			return errors.New(CertificateSnapshotInvalid)
		}
	}
	for _, name := range platform {
		if name == "data" {
			if err := copyData(i.path(name), dir+"/data", append(cfg.protected, i.path("data", spconfig.BackupUsageFile)), false); err != nil {
				return err
			}
		} else if err := copyPath(i.path(name), dir+"/"+name); err != nil {
			return err
		}
	}
	if scope != "" {
		if err := os.Mkdir(dir+"/updater", 0700); err != nil {
			return err
		}
		for _, name := range workers {
			if scope == "legacy" && name == runner {
				continue
			}
			if !trusted(i.path(name), false) {
				return errors.New("更新文件权限异常")
			}
			if err := copyPath(i.path(name), dir+"/updater/"+name); err != nil {
				return err
			}
		}
	}
	if templates {
		if err := os.Mkdir(dir+"/templates", 0700); err != nil {
			return err
		}
		for _, src := range cfg.protected {
			if within(src, dir) || within(dir, src) {
				return errors.New("请检查模板与备份目录")
			}
			if exists(src) {
				if err := copyPath(src, dir+"/templates"); err != nil {
					return err
				}
			}
		}
	}
	if verify {
		after, e := inspectPlatform(dir+"/data", cfg.db, false)
		if e != nil || before != after {
			return errors.New(CertificateSnapshotInvalid)
		}
	}
	digest, err := snapshotDigest(dir)
	if err != nil {
		return err
	}
	if err = writeFile(dir+"/platform.sha256", []byte(digest+"\n"), 0600, 0); err != nil {
		return err
	}
	if err = os.Remove(dir + "/incomplete"); err != nil {
		return err
	}
	if err = command("sync", "-f", dir); err != nil {
		return err
	}
	return i.mark(dir, scope)
}

// Always stage replacement files on the installation filesystem. A running
// updater keeps its original inode, including while restoring its own binary.
func (i installation) replace(src, name string) error {
	stage, err := os.MkdirTemp(string(i), ".replace-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tmp := filepath.Join(stage, name)
	if err = copyPath(src, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, i.path(name))
}

func (i installation) restoreData(dir string, protected []string) error {
	if err := copyData(dir+"/data", i.path("data"), append(protected, i.path("data", spconfig.BackupUsageFile)), true); err != nil {
		return err
	}
	return writeFile(i.path("data", ".stackpier-restored"), []byte(filepath.Base(dir)+"\n"), 0600, 0)
}

func (i installation) manual(dir string) error {
	cfg, err := i.config(i.path("config.json"))
	if err != nil {
		return err
	}
	// Re-check after the service has stopped. A queued write might have
	// completed between the original request and taking the upgrade lock.
	if supportsBackups(textFile(i.path("VERSION"))) || exists(i.path("data", "cert")) {
		if reason := i.compatibility(dir, textFile(dir+"/VERSION"), true); reason != "" {
			return errors.New(reason)
		}
	}
	if err = i.restoreData(dir, cfg.protected); err != nil {
		return err
	}
	return i.replace(dir+"/stackpier", "stackpier")
}

var pendingName = regexp.MustCompile(`^backup-[\w.-]+$`)

// A manual rollback has no updater scope but still creates a new platform
// snapshot. Only pre-certificate snapshots may lack a digest. Validate the
// snapshot alone here because the live installation can be partially replaced.
func (i installation) checkRecoveryDigest(dir, scope string) error {
	required := scope != ""
	if supportsBackups(textFile(dir+"/VERSION")) || exists(dir+"/data/cert") || exists(dir+"/data/.certificate.key") {
		cfg, err := i.config(dir + "/config.json")
		if err != nil {
			return err
		}
		state, err := inspectPlatform(dir+"/data", cfg.db, false)
		if err != nil {
			return errors.New(CertificateSnapshotInvalid)
		}
		required = required || state.schema >= 7
	}
	return verifyDigest(dir, required)
}

func (i installation) recover() error {
	if !trusted(i.path(pending), false) {
		return errors.New("升级恢复记录权限异常")
	}
	lines := strings.Split(textFile(i.path(pending)), "\n")
	if !pendingName.MatchString(lines[0]) {
		return errors.New("升级恢复记录无效")
	}
	dir := i.path("backups", lines[0])
	if !private(i.path("backups")) || !private(dir) || exists(dir+"/incomplete") {
		return errors.New("升级备份异常")
	}
	for _, n := range platform {
		if !exists(dir+"/"+n) || n != "data" && !trusted(dir+"/"+n, false) {
			return errors.New("升级备份缺少可信文件")
		}
	}
	scope := ""
	if len(lines) > 2 {
		scope = lines[2]
	}
	if exists(dir+"/updater") && scope == "" {
		scope = "updater"
	}
	if scope != "" {
		if (scope != "updater" && scope != "legacy") || !private(dir+"/updater") {
			return errors.New("更新服务备份异常")
		}
		for _, n := range workers {
			if scope == "legacy" && n == runner {
				continue
			}
			if !trusted(dir+"/updater/"+n, false) {
				return errors.New("更新服务备份缺少可信文件")
			}
		}
	}
	if err := i.checkRecoveryDigest(dir, scope); err != nil {
		return err
	}
	state, err := i.unitState()
	if err != nil {
		return err
	}
	if state != "loaded" && state != "not-found" {
		// Even "stop" fails if systemd cannot parse the new unit.
		if err = i.replace(dir+"/"+unit, unit); err != nil {
			return err
		}
		if err = systemctl("daemon-reload"); err != nil {
			return err
		}
	}
	if state != "not-found" {
		if err = systemctl("stop", unit); err != nil {
			return err
		}
	}
	cfg, err := i.config(dir + "/config.json")
	if err != nil {
		return err
	}
	if exists(i.path("config.json")) {
		live, err := i.config(i.path("config.json"))
		if err != nil {
			return err
		}
		cfg.protected = append(cfg.protected, live.protected...)
	}
	for _, n := range platform {
		if n == "data" {
			err = i.restoreData(dir, cfg.protected)
		} else {
			err = i.replace(dir+"/"+n, n)
		}
		if err != nil {
			return err
		}
	}
	if err = i.mark(dir, scope); err != nil {
		return err
	}
	if scope != "" {
		for _, n := range workers {
			if scope == "legacy" && n == runner {
				if err = os.Remove(i.path(n)); err != nil && !os.IsNotExist(err) {
					return err
				}
				continue
			}
			if err = i.replace(dir+"/updater/"+n, n); err != nil {
				return err
			}
		}
		if scope == "legacy" {
			if err = systemctl("daemon-reload"); err == nil {
				err = systemctl("restart", listener)
			}
		} else {
			err = i.activate()
		}
		if err != nil {
			return err
		}
	}
	if err = i.start(); err != nil {
		return err
	}
	return i.finish()
}

// The old process owns the lock and the recovery marker across the entire
// switch. Neither the candidate nor a disconnected client can commit it.
func (i installation) upgrade(version, scope string, op *operation, apply func() error) error {
	if scope != "" {
		if err := i.checkLinks(); err != nil {
			return err
		}
	}
	base := i.path("backups")
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	if !private(base) {
		return errors.New("备份目录权限异常")
	}
	current := textFile(i.path("VERSION"))
	if !tag.MatchString(current) {
		return errors.New("无效的本机版本")
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	dir := filepath.Join(base, fmt.Sprintf("backup-%s-%x", current, suffix))
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(dir+"/incomplete", nil, 0600); err != nil {
		return err
	}
	if op != nil {
		op.Backup = dir
		if err := i.report(op, "backing_up", ""); err != nil {
			return err
		}
	}
	if err := systemctl("stop", unit); err != nil {
		return err
	}
	// Check again after stopping all writers. Automatic recovery below
	// deliberately bypasses manual restore admission.
	if op != nil && op.Kind == "restore" && InspectBackupImpact(string(i)).Restriction(version) != "" {
		return errors.Join(conflict, systemctl("start", unit))
	}
	includeTemplates := op != nil || !CompatibleRestore(current) && CompatibleRestore(version)
	if err := i.snapshot(dir, scope, includeTemplates); err != nil {
		return errors.Join(err, systemctl("start", unit))
	}
	err := i.switchVersion(version, scope, op, apply)
	if err == nil || !exists(i.path(pending)) {
		return err
	}
	_ = i.report(op, "rolling_back", "")
	if recovery := i.recover(); recovery != nil {
		return errors.Join(err, recovery)
	}
	if report := i.report(op, "rolled_back", "验证失败，已恢复并验证操作前的版本。"); report != nil {
		return report
	}
	return err
}

func (i installation) switchVersion(version, scope string, op *operation, apply func() error) error {
	if err := i.report(op, "installing", ""); err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	if err := i.report(op, "verifying", ""); err != nil {
		return err
	}
	if scope != "" {
		if err := i.activate(); err != nil {
			return err
		}
	}
	if err := i.start(); err != nil {
		return err
	}
	if err := writeFile(i.path("VERSION"), []byte(version+"\n"), 0644, 0); err != nil {
		return err
	}
	return i.finish()
}
