package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

type config struct {
	Listen    string `json:"listen_addr"`
	Key       string `json:"master_key"`
	Data      string `json:"data_dir"`
	DB        string `json:"db_path"`
	Artifacts string `json:"artifact_dir"`
	BackupDir string `json:"workload_backup_dir,omitempty"`
	addr, db  string
	protected []string
}

func within(parent, path string) bool { return parent == path || strings.HasPrefix(path, parent+"/") }

// Refuse symlink ancestors even for not-yet-created paths. The platform
// directory is service-writable and must never redirect a root copy.
func resolve(root, raw string) (string, error) {
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(root, raw)
	}
	path := filepath.Clean(raw)
	for p := path; p != "/"; p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("数据或模板路径异常")
		}
	}
	return path, nil
}

func (i installation) config(file string) (config, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return config{}, err
	}
	return i.configBytes(b)
}

func (i installation) configBytes(b []byte) (config, error) {
	cfg := config{Listen: ":8080", Data: "data", DB: "data/stackpier.db", Artifacts: "data/artifacts"}
	var err error
	if err = json.Unmarshal(b, &cfg); err != nil {
		return cfg, err
	}
	cfg.addr, err = endpoint(cfg.Listen)
	if err != nil {
		return cfg, err
	}
	data, e1 := resolve(string(i), cfg.Data)
	db, e2 := resolve(string(i), cfg.DB)
	if e1 != nil || e2 != nil || data != i.path("data") || db == data || !within(data, db) {
		return cfg, errors.New("安装器仅管理 data/ 内的数据库")
	}
	cfg.db = strings.TrimPrefix(db, data+"/")
	path, err := resolve(string(i), strings.TrimSpace(cfg.Artifacts))
	if err != nil || strings.TrimSpace(cfg.Artifacts) == "" || within(path, data) {
		return cfg, errors.New("模板路径异常")
	}
	cfg.protected = []string{path, filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".stackpier")}
	for _, private := range []string{filepath.Join(data, "cert"), filepath.Join(data, ".certificate.key")} {
		if within(private, db) || within(private, path) || within(path, private) {
			return cfg, errors.New("证书数据不能与模板或数据库路径重叠")
		}
	}
	return cfg, nil
}

func copyPath(src, dst string) error { return command("cp", "-a", "--reflink=auto", "--", src, dst) }

// Only descend into ancestors of the template store. Preserve its upload
// journal and lock as well as the live templates, including on recovery.
func copyData(src, dst string, protected []string, restoring bool) error {
	names := make(map[string]bool)
	for _, dir := range []string{src, dst} {
		st, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !st.IsDir() {
			return errors.New("数据目录异常")
		}
		if dir == dst && !restoring {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			names[entry.Name()] = true
		}
	}
	if !exists(dst) && exists(src) {
		st, err := os.Lstat(src)
		if err != nil {
			return err
		}
		stat := st.Sys().(*syscall.Stat_t)
		if err = os.Mkdir(dst, 0700); err != nil {
			return err
		}
		if err = os.Chown(dst, int(stat.Uid), int(stat.Gid)); err != nil {
			return err
		}
		if err = os.Chmod(dst, st.Mode().Perm()); err != nil {
			return err
		}
	}
next:
	for name := range names {
		a, b := filepath.Join(src, name), filepath.Join(dst, name)
		live := a
		if restoring {
			live = b
		}
		for _, p := range protected {
			if live == p {
				continue next
			}
		}
		for _, p := range protected {
			if within(live, p) {
				if err := copyData(a, b, protected, restoring); err != nil {
					return err
				}
				continue next
			}
		}
		if restoring {
			if err := os.RemoveAll(b); err != nil {
				return err
			}
		}
		if exists(a) {
			if err := copyPath(a, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// The record order and raw Linux stat fields match snapshots from v0.3.3.
func snapshotDigest(dir string) (string, error) {
	digest := sha256.New()
	add := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		stat := st.Sys().(*syscall.Stat_t)
		fmt.Fprintf(digest, "%s\x00%d:%d:%d:%d\x00", strings.TrimPrefix(path, dir+"/"), stat.Mode, stat.Uid, stat.Gid, stat.Size)
		if st.IsDir() {
			return nil
		}
		if !st.Mode().IsRegular() {
			return errors.New("平台快照中有不支持的文件")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(digest, f)
		return err
	}
	for _, name := range platform {
		if err := filepath.WalkDir(filepath.Join(dir, name), add); err != nil {
			return "", err
		}
	}
	if p := filepath.Join(dir, "updater"); exists(p) {
		if err := filepath.WalkDir(p, add); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func verifyDigest(dir string, required bool) error {
	actual, err := snapshotDigest(dir)
	if err != nil {
		return err
	}
	manifest := filepath.Join(dir, "platform.sha256")
	if (required || exists(manifest)) && (!trusted(manifest, false) || textFile(manifest) != actual) {
		return errors.New("备份校验失败")
	}
	return nil
}

const incompatible = "备份不完整或与当前安装不兼容"

func (i installation) compatibility(dir, version string, verify bool) string {
	if InspectBackupImpact(string(i)).Restriction(version) != "" || exists(dir+"/incomplete") {
		return incompatible
	}
	for _, name := range platform {
		if name != "data" && !trusted(dir+"/"+name, false) {
			return incompatible
		}
	}
	if textFile(dir+"/VERSION") != version {
		return incompatible
	}
	f, err := os.Open(dir + "/stackpier")
	if err != nil {
		return incompatible
	}
	defer f.Close()
	var header [6]byte
	st, err := f.Stat()
	if err != nil || st.Mode()&0100 == 0 {
		return incompatible
	}
	if _, err = io.ReadFull(f, header[:]); err != nil || string(header[:]) != "\x7fELF\x02\x01" {
		return incompatible
	}
	cfg, e1 := i.config(i.path("config.json"))
	old, e2 := i.config(dir + "/config.json")
	if e1 != nil || e2 != nil || cfg.db != old.db || cfg.protected[0] != old.protected[0] {
		return incompatible
	}
	live, err := inspectPlatform(i.path("data"), cfg.db, true)
	if err != nil {
		return CertificateSnapshotInvalid
	}
	target, err := inspectPlatform(dir+"/data", cfg.db, false)
	if err != nil || !live.permits(target) {
		return CertificateSnapshotInvalid
	}
	// inspectPlatform uses store.Inspect, which rejects unknown schema versions.
	// Do not duplicate its upper bound here: each new migration must be restorable.
	if supportsBackups(version) && target.schema < 6 || !supportsBackups(version) && target.schema != 5 {
		return incompatible
	}
	required := target.schema >= 7 || live.used
	if (verify || required) && verifyDigest(dir, required) != nil {
		return incompatible
	}
	return ""
}

func inspectPlatform(data, db string, live bool) (certificateState, error) {
	if _, err := resolve(data, db); err != nil {
		return certificateState{}, err
	}
	return inspectCertificates(data, db, live)
}

var backupName = regexp.MustCompile(`^backup-(v[0-9]+\.[0-9]+\.[0-9]+(-pre)?)-[a-z0-9_]{8}$`)

type backup struct {
	ID        string       `json:"id"`
	Version   string       `json:"version"`
	Created   time.Time    `json:"created_at"`
	Size      int64        `json:"size_bytes"`
	Templates bool         `json:"has_templates"`
	Delete    bool         `json:"can_delete"`
	Restore   bool         `json:"can_restore"`
	Reason    string       `json:"reason"`
	Impact    BackupImpact `json:"backup_impact"`
	path      string
}

func backupID(st fs.FileInfo) string {
	s := st.Sys().(*syscall.Stat_t)
	raw := fmt.Sprintf("%s:%d:%d:%d", st.Name(), s.Dev, s.Ino, s.Ctim.Nano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))[:32]
}

func (i installation) backups(blocked bool, only string) ([]backup, error) {
	result := []backup{}
	base := i.path("backups")
	if !exists(base) {
		return result, nil
	}
	if !private(base) {
		return nil, errors.New("备份目录权限异常")
	}
	cfg, err := i.config(i.path("config.json"))
	if err != nil {
		return nil, err
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	impact := InspectBackupImpact(string(i))
next:
	for _, d := range dirs {
		match := backupName.FindStringSubmatch(d.Name())
		path := filepath.Join(base, d.Name())
		if match == nil || !private(path) {
			continue
		}
		for _, p := range cfg.protected {
			if within(path, p) || within(p, path) {
				continue next
			}
		}
		for _, line := range strings.Split(string(mounts), "\n") {
			if f := strings.Fields(line); len(f) > 4 && within(path, f[4]) {
				continue next
			}
		}
		if !exists(path + "/incomplete") {
			for _, n := range platform {
				if !exists(path + "/" + n) {
					continue next
				}
			}
		}
		st, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		item := backup{ID: backupID(st), Version: match[1], Created: st.ModTime().UTC(), path: path, Delete: !blocked}
		if only != "" {
			if item.ID == only {
				return []backup{item}, nil
			}
			continue
		}
		item.Impact = impact
		if reason := impact.Restriction(item.Version); reason != "" {
			item.Reason = reason
		} else if blocked {
			item.Reason = "更新或恢复未完成，备份已保护"
		} else {
			item.Reason = i.compatibility(path, item.Version, false)
		}
		item.Restore = item.Reason == ""
		templates, err := os.Lstat(path + "/templates")
		item.Templates = err == nil && templates.IsDir()
		err = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err == nil {
				item.Size += info.Size()
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	sort.Slice(result, func(a, b int) bool { return result[a].Created.After(result[b].Created) })
	return result, nil
}
