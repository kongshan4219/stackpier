package updater

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	unit       = "stackpier.service"
	service    = "stackpier-update@.service"
	listener   = "stackpier-update.socket"
	runner     = "stackpier-update"
	pending    = ".pending-upgrade"
	initial    = ".installing"
	statusFile = "update-status.json"
)

var units = []string{unit, service, listener}
var workers = []string{service, listener, runner}
var platform = []string{"stackpier", unit, "config.json", "VERSION", "data"}

type installation string

func (i installation) path(parts ...string) string {
	return filepath.Join(string(i), filepath.Join(parts...))
}

func exists(p string) bool { _, err := os.Lstat(p); return !errors.Is(err, os.ErrNotExist) }

func trusted(p string, dir bool) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Sys().(*syscall.Stat_t).Uid == 0 && st.Mode()&022 == 0 &&
		(dir && st.IsDir() || !dir && st.Mode().IsRegular() && st.Mode()&(os.ModeSetuid|os.ModeSetgid) == 0)
}

func private(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&077 == 0 && trusted(p, true)
}

func textFile(p string) string { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) }

func writeFile(p string, b []byte, mode os.FileMode, gid int) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Chown(0, gid); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func command(name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr = os.Stderr, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func systemctl(args ...string) error { return command("systemctl", args...) }

func (i installation) checkLinks() error {
	for _, n := range units {
		path := "/etc/systemd/system/" + n
		if exists(path) {
			dest, err := filepath.EvalSymlinks(path)
			if err != nil || dest != i.path(n) {
				return fmt.Errorf("已有其他同名服务单元 %s", n)
			}
		}
	}
	return nil
}

func (i installation) unitState() (string, error) {
	b, err := exec.Command("systemctl", "show", "-p", "LoadState", "-p", "FragmentPath", unit).Output()
	fields := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, "=")
		fields[k] = v
	}
	if fields["LoadState"] == "not-found" {
		return "not-found", nil
	}
	if err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(fields["FragmentPath"])
	if err != nil || path != i.path(unit) {
		return "", errors.New("已有其他 stackpier.service，请先核对")
	}
	return fields["LoadState"], nil
}

func (i installation) start() error {
	if err := systemctl("enable", i.path(unit)); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	if exec.Command("systemctl", "is-failed", "--quiet", unit).Run() == nil {
		if err := systemctl("reset-failed", unit); err != nil {
			return err
		}
	}
	if err := systemctl("start", unit); err != nil {
		return err
	}
	return i.waitReady()
}

func endpoint(addr string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	n, e := strconv.ParseUint(port, 10, 16)
	if err != nil || e != nil || n == 0 || strings.ContainsAny(host, " \t\r\n/") {
		return "", errors.New("listen_addr 需要固定端口")
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	} else if ip := net.ParseIP(strings.Split(host, "%")[0]); ip != nil && ip.IsUnspecified() {
		host = "::1"
	}
	return net.JoinHostPort(host, port), nil
}

// /proc/net/tcp{,6} uses native byte order for each 32-bit word.
func procAddr(a *net.TCPAddr, v6 bool) string {
	ip := a.IP.To4()
	if v6 {
		ip = a.IP.To16()
	}
	var s strings.Builder
	for len(ip) > 0 {
		fmt.Fprintf(&s, "%08X", binary.NativeEndian.Uint32(ip))
		ip = ip[4:]
	}
	return fmt.Sprintf("%s:%04X", s.String(), a.Port)
}

// Authenticate only over the exact connection accepted by the managed process.
// An unrelated process may have won the port between bind and service start.
func (i installation) owns(conn net.Conn) bool {
	b, err := exec.Command("systemctl", "show", "-p", "MainPID", "--value", unit).Output()
	pid, e := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || e != nil || pid <= 0 {
		return false
	}
	proc := "/proc/" + strconv.Itoa(pid)
	if !sameFile(proc+"/exe", i.path("stackpier")) {
		return false
	}
	sockets := map[string]bool{}
	for _, t := range []string{"tcp", "tcp6"} {
		server := procAddr(conn.RemoteAddr().(*net.TCPAddr), t == "tcp6")
		client := procAddr(conn.LocalAddr().(*net.TCPAddr), t == "tcp6")
		table, err := os.ReadFile(proc + "/net/" + t)
		if err != nil {
			continue
		}
		for _, row := range strings.Split(string(table), "\n") {
			fields := strings.Fields(row)
			if len(fields) > 9 && fields[1] == server && fields[2] == client && fields[3] == "01" {
				sockets["socket:["+fields[9]+"]"] = true
			}
		}
	}
	fds, _ := os.ReadDir(proc + "/fd")
	for _, fd := range fds {
		p, err := os.Readlink(proc + "/fd/" + fd.Name())
		if err == nil && sockets[p] {
			return true
		}
	}
	return false
}

func (i installation) probe(addr, key string) bool {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	in := bufio.NewReader(conn)
	for _, path := range []string{"health", "auth/verify"} {
		req, err := http.NewRequest("GET", "http://"+addr+"/api/v1/"+path, nil)
		if err != nil {
			return false
		}
		if path == "auth/verify" {
			if key == "" || !i.owns(conn) {
				return false
			}
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if req.Write(conn) != nil {
			return false
		}
		res, err := http.ReadResponse(in, req)
		if err != nil {
			return false
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 4097))
		if err != nil || len(b) > 4096 {
			return false
		}
		res.Body.Close()
		var body struct {
			Data struct {
				Status string
				Valid  bool
			}
		}
		if res.StatusCode != 200 || json.Unmarshal(b, &body) != nil {
			return false
		}
		if path == "health" && (body.Data.Status != "ok" || res.Close) || path == "auth/verify" && !body.Data.Valid {
			return false
		}
	}
	return true
}

func (i installation) waitReady() error {
	cfg, err := i.config(i.path("config.json"))
	if err != nil {
		return err
	}
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if i.probe(cfg.addr, cfg.Key) {
			return nil
		}
	}
	return errors.New("30 秒内未通过健康与鉴权检查，请查看 journalctl -u stackpier")
}

func account() (uint32, uint32, error) {
	u, err := user.Lookup("stackpier")
	if err != nil {
		return 0, 0, err
	}
	uid, e1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, e2 := strconv.ParseUint(u.Gid, 10, 32)
	g, e3 := user.LookupGroupId(u.Gid)
	if e1 != nil || e2 != nil || e3 != nil || uid == 0 || gid == 0 || g.Name != "stackpier" || u.HomeDir != rootDir {
		return 0, 0, errors.New("stackpier 专用服务账号异常")
	}
	return uint32(uid), uint32(gid), nil
}

func (i installation) activate() error {
	uid, gid, err := account()
	if err != nil {
		return err
	}
	// A legacy web binary may ignore options. Probe under the service UID.
	exe := i.path(runner)
	if !trusted(exe, false) {
		return errors.New("更新程序权限异常")
	}
	if err := checkRunner(exe, uid, gid); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	// Each verified switch (including recovery) needs a fresh listener.
	// Consecutive installs can otherwise exhaust the unit start limit.
	if err := systemctl("reset-failed", listener); err != nil {
		return err
	}
	if err := systemctl("restart", listener); err != nil {
		return err
	}
	path := i.path("update.sock")
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0660 || st.Sys().(*syscall.Stat_t).Uid != 0 || st.Sys().(*syscall.Stat_t).Gid != gid {
		return errors.New("更新套接字权限异常")
	}
	conn, err := net.DialTimeout("unix", path, 8*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err = io.WriteString(conn, "{\"action\":\"probe\"}\n"); err != nil {
		return err
	}
	var reply struct {
		Self bool   `json:"self_update"`
		SHA  string `json:"sha256"`
	}
	digest, err := hashFile(exe)
	if err != nil || json.NewDecoder(io.LimitReader(conn, 512)).Decode(&reply) != nil || !reply.Self || reply.SHA != digest {
		return errors.New("更新服务未通过验证")
	}
	return nil
}

func checkRunner(path string, uid, gid uint32) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, path, "--probe-updater")
	c.Args[0] = runner
	c.Dir = "/"
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
	b, err := c.Output()
	if err != nil || !bytes.Equal(b, []byte("stackpier-update/1\n")) {
		return errors.New("程序不支持独立更新")
	}
	return nil
}
