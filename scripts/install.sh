#!/usr/bin/env bash
# Standalone Release asset. Python's standard library handles JSON, sockets and recovery.
set -eu
install_stackpier() {
# The local package build stamps the tag so the installer downloads its matching binary.
release_version=''
if [[ $# == 0 && -n $release_version ]]; then set -- --version "$release_version"; fi
if [[ $(uname -sm) != 'Linux x86_64' ]]; then echo '需要 Linux amd64' >&2; return 1; fi
exec python3 - "$@" <<'PYTHON'
import argparse
import errno
import fcntl
import hashlib
import grp
import http.client
import ipaddress
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time

ROOT = Path('/opt/stackpier-server')
UNIT = ROOT / 'stackpier.service'
CONFIG = ROOT / 'config.json'
DATA = ROOT / 'data'
VERSION = ROOT / 'VERSION'
PENDING = ROOT / '.pending-upgrade'
INITIAL = ROOT / '.installing'
ASSET = 'stackpier-linux-amd64'
TAG = r'v[0-9]+\.[0-9]+\.[0-9]+(?:-pre)?'
FILES = ('stackpier', 'stackpier.service', 'config.json', 'VERSION', 'data')
UNIT_TEXT = '''[Unit]
Description=StackPier backend
After=network.target

[Service]
User=stackpier
Group=stackpier
WorkingDirectory=/opt/stackpier-server
ExecCondition=/bin/sh -c 'test ! -e .pending-upgrade || grep -Fqx -f /proc/sys/kernel/random/boot_id .pending-upgrade'
ExecStart=/opt/stackpier-server/stackpier
Restart=on-failure
RestartSec=3
UMask=0077

[Install]
WantedBy=multi-user.target
'''


def run(*args):
    subprocess.run(args, check=True)


def systemctl(*args):
    run('systemctl', *args)


def write(path, content, mode=0o600, gid=0):
    with tempfile.NamedTemporaryFile(dir=ROOT, delete=False) as tmp:
        tmp.write(content.encode())
        os.fchown(tmp.fileno(), 0, gid)
        os.fchmod(tmp.fileno(), mode)
        tmp.flush()
        os.fsync(tmp.fileno())
    os.replace(tmp.name, path)


def unit_state():
    info = subprocess.run(['systemctl', 'show', '-p', 'LoadState', '-p', 'FragmentPath', UNIT.name],
                          stdout=subprocess.PIPE, text=True)
    fields = dict(line.split('=', 1) for line in info.stdout.splitlines() if '=' in line)
    if fields.get('LoadState') == 'not-found':
        return 'not-found'
    info.check_returncode()
    if Path(fields.get('FragmentPath', '')).resolve() != UNIT:
        raise ValueError('已有其他 stackpier.service，请先核对')
    return fields['LoadState']


def mark_pending(backup):
    boot_id = Path('/proc/sys/kernel/random/boot_id').read_text().strip()
    write(PENDING, backup.name + '\n' + boot_id + '\n', 0o644)
    run('sync', '-f', ROOT)


def finish_upgrade():
    run('sync', '-f', ROOT)
    PENDING.unlink()
    run('sync', '-f', ROOT)


def download(version, work):
    base = 'https://github.com/kongshan4219/stackpier/releases/download/' + version
    for name in (ASSET, 'SHA256SUMS'):
        run('curl', '-fsSL', '--proto', '=https', '--proto-redir', '=https',
            '--retry', '3', base + '/' + name, '-o', work / name)
    sums = (work / 'SHA256SUMS').read_text().splitlines()
    digest = hashlib.sha256()
    with (work / ASSET).open('rb') as binary:
        for block in iter(lambda: binary.read(1024 * 1024), b''):
            digest.update(block)
    # GNU sha256sum puts a space (text) or an asterisk (binary) before the filename.
    expected = [line[:64] for line in sums if line[64:] in ('  ' + ASSET, ' *' + ASSET)]
    if expected != [digest.hexdigest()]:
        raise ValueError('Release 二进制 SHA-256 校验失败')
    (work / ASSET).chmod(0o755)


def next_port(start=8080):
    for port in range(start, 65536):
        with socket.socket() as probe:
            try:
                probe.bind(('127.0.0.1', port))
            except OSError as err:
                if err.errno == errno.EADDRINUSE:
                    continue
                raise
            return port
    raise RuntimeError('没有可用的回环端口')


def probe_endpoint(cfg):
    addr = cfg.get('listen_addr', ':8080')
    if not isinstance(addr, str):
        raise ValueError('config.json 的 listen_addr 应为字符串')
    match = re.fullmatch(r'(?:\[([^\[\]\s]+)\]|([^:\[\]\s]*)):([0-9]+)', addr.strip())
    if not match or not 1 <= int(match[3]) <= 65535:
        raise ValueError('config.json 的 listen_addr 需要主机地址和 1 至 65535 的固定端口')
    host = match[1] or match[2]
    if host in ('', '0.0.0.0'):
        host = '127.0.0.1'
    elif match[1] and ipaddress.IPv6Address(host.split('%')[0]).is_unspecified:
        host = '::1'
    return host, int(match[3])


def config():
    cfg = json.loads(CONFIG.read_text())
    probe_endpoint(cfg)
    data = (ROOT / cfg.get('data_dir', './data')).resolve()
    db = (ROOT / cfg.get('db_path', data / 'stackpier.db')).resolve()
    if data != DATA or DATA not in db.parents:
        raise ValueError('安装器仅管理 data/ 内的数据和 SQLite 数据库')
    return cfg


def proc_endpoint(endpoint, ipv6):
    # Linux /proc/net/tcp{,6} prints addresses in native-endian 32-bit words.
    ip = ipaddress.ip_address(endpoint[0].split('%')[0])
    if ipv6 and ip.version == 4:
        ip = ipaddress.IPv6Address('::ffff:' + str(ip))
    raw = ip.packed
    addr = ''.join('%08X' % int.from_bytes(raw[i:i+4], sys.byteorder) for i in range(0, len(raw), 4))
    return '%s:%04X' % (addr, endpoint[1])


def owns_connection(sock):
    # Match the accepted connection before presenting the Bearer key on that socket.
    pid = subprocess.check_output(['systemctl', 'show', '-p', 'MainPID', '--value', UNIT.name], text=True).strip()
    if not pid.isdecimal() or pid == '0':
        return False
    proc = Path('/proc', pid)
    try:
        if not os.path.samefile(proc / 'exe', ROOT / 'stackpier'):
            return False
        sockets = set()
        for table in ('tcp', 'tcp6'):
            path = proc / 'net' / table
            if not path.exists():
                continue
            server = proc_endpoint(sock.getpeername(), table == 'tcp6')
            client = proc_endpoint(sock.getsockname(), table == 'tcp6')
            for line in path.read_text().splitlines()[1:]:
                cols = line.split()
                if cols[1:4] == [server, client, '01']:
                    sockets.add('socket:[' + cols[9] + ']')
        return any(os.readlink(fd) in sockets for fd in (proc / 'fd').iterdir())
    except FileNotFoundError:
        return False


def wait_ready():
    cfg = config()
    host, port = probe_endpoint(cfg)
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        conn = http.client.HTTPConnection(host, port, timeout=2)
        conn.auto_open = False
        try:
            conn.connect()
            for endpoint, headers, expect in (
                ('health', {}, {'status': 'ok'}),
                ('auth/verify', {'Authorization': 'Bearer ' + cfg['master_key']}, {'valid': True}),
            ):
                if headers and (conn.sock is None or not owns_connection(conn.sock)):
                    break
                conn.request('GET', '/api/v1/' + endpoint, headers=headers)
                response = conn.getresponse()
                body = response.read(4096)
                if response.status != 200 or json.loads(body).get('data') != expect:
                    break
            else:
                return
        except (OSError, http.client.HTTPException, ValueError):
            pass
        finally:
            conn.close()
        time.sleep(0.5)
    raise RuntimeError('30 秒内未通过健康与鉴权检查，请查看 journalctl -u stackpier')


def start():
    systemctl('enable', str(UNIT))
    systemctl('daemon-reload')
    if subprocess.run(['systemctl', 'is-failed', '--quiet', UNIT.name]).returncode == 0:
        systemctl('reset-failed', UNIT.name)
    systemctl('start', UNIT.name)
    wait_ready()


def template_paths(cfg):
    location = cfg.get('artifact_dir', './data/artifacts')
    if not isinstance(location, str) or not location.strip():
        raise ValueError('artifact_dir 需要非空路径')
    path = (ROOT / location.strip()).resolve()
    if path == DATA or path in DATA.parents:
        raise ValueError('artifact_dir 不得包含平台数据目录')
    return {path, path.with_name('.' + path.name + '.stackpier')}


def copy_platform_data(src, dst, protected, restoring=False):
    # Walk only ancestors of template storage. Never copy, replace or descend
    # into a project tree, its storage lock, or a pending replacement journal.
    if src.is_symlink() or dst.is_symlink():
        raise ValueError('数据目录不能是符号链接')
    if not dst.exists() and src.exists():
        dst.mkdir(mode=0o700)
        if hasattr(os, 'chown'):
            os.chown(dst, src.stat().st_uid, src.stat().st_gid)
        shutil.copystat(src, dst)
    names = {p.name for p in src.iterdir()} if src.exists() else set()
    if restoring and dst.exists():
        names.update(p.name for p in dst.iterdir())
    for name in names:
        origin, target = src / name, dst / name
        live = target if restoring else origin
        if live in protected:
            continue
        if any(live in p.parents for p in protected):
            copy_platform_data(origin, target, protected, restoring)
            continue
        if restoring:
            if target.is_symlink() or target.is_file():
                target.unlink()
            elif target.exists():
                shutil.rmtree(target)
        if origin.exists() or origin.is_symlink():
            run('cp', '-a', '--reflink=auto', origin, target)


def restore():
    name = PENDING.read_text().splitlines()[0]
    if not re.fullmatch(r'backup-[\w.-]+', name):
        raise ValueError('升级恢复记录无效')
    backup = ROOT / 'backups' / name
    print('恢复升级前备份', backup, file=sys.stderr, flush=True)
    if not all((backup / filename).exists() for filename in FILES):
        raise ValueError('升级备份缺少文件，请核对 ' + str(backup))
    if unit_state() != 'not-found':
        systemctl('stop', UNIT.name)
    protected = template_paths(json.loads((backup / 'config.json').read_text()))
    if CONFIG.exists():
        protected.update(template_paths(json.loads(CONFIG.read_text())))
    with tempfile.TemporaryDirectory(prefix='.restore-', dir=ROOT) as tmp:
        for filename in FILES:
            target = ROOT / filename
            if filename == 'data':
                copy_platform_data(backup / filename, target, protected, restoring=True)
                write(target / '.stackpier-restored', name + '\n')
            else:
                staged = Path(tmp) / filename
                run('cp', '-a', '--reflink=auto', backup / filename, staged)
                os.replace(staged, target)
    mark_pending(backup)
    start()
    finish_upgrade()


def upgrade(version, binary):
    backups = ROOT / 'backups'
    backups.mkdir(mode=0o700, exist_ok=True)
    backup = Path(tempfile.mkdtemp(dir=backups, prefix='backup-' + VERSION.read_text().strip() + '-'))
    print('升级前备份', backup, flush=True)
    systemctl('stop', UNIT.name)
    try:
        protected = template_paths(config())
        run('cp', '-a', '--reflink=auto', *(ROOT / n for n in FILES if n != 'data'), backup)
        copy_platform_data(DATA, backup / 'data', protected)
        run('sync', '-f', backup)
        mark_pending(backup)
    except BaseException:
        systemctl('start', UNIT.name)
        raise
    try:
        os.replace(binary, ROOT / 'stackpier')
        write(UNIT, UNIT_TEXT, 0o644)
        start()
        write(VERSION, version + '\n')
        finish_upgrade()
    except BaseException:
        if PENDING.exists():
            restore()
        raise


def first_install(version, binary):
    try:
        account = pwd.getpwnam('stackpier')
    except KeyError:
        run('useradd', '--system', '--user-group', '--no-create-home', '--home-dir', str(ROOT),
            '--shell', '/usr/sbin/nologin', 'stackpier')
        account = pwd.getpwnam('stackpier')
    if (account.pw_uid == 0 or grp.getgrgid(account.pw_gid).gr_name != 'stackpier'
            or Path(account.pw_shell).name not in ('nologin', 'false') or account.pw_dir != str(ROOT)):
        raise ValueError('已有 stackpier 账号与安装器需要的专用服务账号不匹配')
    DATA.mkdir(mode=0o700, exist_ok=True)
    os.chown(DATA, account.pw_uid, account.pw_gid)
    generated_config = not CONFIG.exists()
    if generated_config:
        cfg = dict(listen_addr='127.0.0.1:' + str(next_port()), master_key=secrets.token_hex(32),
                   data_dir='./data', db_path='./data/stackpier.db')
        write(CONFIG, json.dumps(cfg, indent=2) + '\n', 0o640, account.pw_gid)
    os.replace(binary, ROOT / 'stackpier')
    write(UNIT, UNIT_TEXT, 0o644)
    # A competing process can claim the port after the bind probe. Only initial setup can move it.
    while True:
        try:
            start()
            break
        except (RuntimeError, subprocess.CalledProcessError):
            systemctl('stop', UNIT.name)
            cfg = config()
            if not generated_config:
                raise
            _, current = probe_endpoint(cfg)
            port = next_port(current)
            if port == current:
                raise
            cfg['listen_addr'] = '127.0.0.1:' + str(port)
            write(CONFIG, json.dumps(cfg, indent=2) + '\n', 0o640, account.pw_gid)
    write(VERSION, version + '\n')
    INITIAL.unlink()


def install(version):
    if os.geteuid():
        raise ValueError('请使用 sudo 安装')
    systemd_version = subprocess.check_output(['systemctl', '--version'], text=True).splitlines()[0].split()
    if int(systemd_version[1]) < 243:
        raise ValueError('安装器需要 systemd 243 或更高版本')
    os.umask(0o077)
    ROOT.mkdir(exist_ok=True)
    st = ROOT.lstat()
    if ROOT.is_symlink() or st.st_uid or st.st_mode & 0o022:
        raise ValueError('安装目录须由 root 独占写入')
    lock = os.open(ROOT, os.O_RDONLY | os.O_DIRECTORY)
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    existing_unit = unit_state()
    if PENDING.exists():
        restore()
    if not VERSION.exists() and not INITIAL.exists():
        if any(ROOT.iterdir()):
            raise ValueError('安装目录已有未登记文件，请先核对')
        write(INITIAL, version)
    ROOT.chmod(0o755)
    if INITIAL.exists() and not VERSION.exists() and existing_unit != 'not-found':
        systemctl('stop', UNIT.name)
    if VERSION.exists():
        config()
        if VERSION.read_text().strip() == version:
            start()
            return
    with tempfile.TemporaryDirectory(prefix='.download-', dir=ROOT) as tmp:
        work = Path(tmp)
        download(version, work)
        if VERSION.exists():
            upgrade(version, work / ASSET)
        else:
            first_install(version, work / ASSET)


parser = argparse.ArgumentParser(description='安装或升级 StackPier Linux amd64 服务')
parser.add_argument('--version', required=True)
version = parser.parse_args().version
if not re.fullmatch(TAG, version):
    parser.error('版本格式应为 vX.Y.Z 或 vX.Y.Z-pre')
try:
    install(version)
    host, port = probe_endpoint(config())
    authority = f'[{host}]:{port}' if ':' in host else f'{host}:{port}'
    print(f'StackPier {version} 已就绪，nginx 上游 http://{authority}，配置 {CONFIG}')
except (ValueError, KeyError, OSError, RuntimeError, subprocess.CalledProcessError) as err:
    sys.exit(f'安装失败：{err}')
PYTHON
}
install_stackpier "$@"
