#!/usr/bin/env bash
# Standalone Release asset. Python's standard library handles JSON, sockets and recovery.
set -eu
install_stackpier() {
# The local package build stamps the tag so the installer downloads its matching binary.
release_version=''
if [[ $# == 0 && -n $release_version ]]; then set -- --version "$release_version"; fi
if [[ $(uname -sm) != 'Linux x86_64' ]]; then echo '需要 Linux amd64' >&2; return 1; fi
exec python3 -I -c 'import sys; installer_source=sys.stdin.read(); exec(compile(installer_source,"install.sh","exec"))' "$@" <<'PYTHON'
import argparse
import contextlib
import sqlite3
import stat
import datetime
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
STATUS = ROOT / 'update-status.json'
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
        limit = '268435456' if name == ASSET else '65536'
        run('curl', '-q', '-fsSL', '--proto', '=https', '--proto-redir', '=https',
            '--connect-timeout', '10', '--max-time', '180', '--max-filesize', limit,
            '--retry', '2', base + '/' + name, '-o', work / name)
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


def backup_templates(backup, protected):
    target = backup / 'templates'
    target.mkdir(mode=0o700)
    for src in protected:
        if src.is_symlink() or src == backup or src in backup.parents or backup in src.parents:
            raise ValueError('请检查模板与备份目录')
        if src.exists():
            run('cp', '-a', '--reflink=auto', src, target)


BACKUP_NAME = re.compile(r'backup-(' + TAG + r')-([a-z0-9_]{8})')


def private_directory(path):
    st = path.lstat()
    return stat.S_ISDIR(st.st_mode) and st.st_uid == 0 and not st.st_mode & 0o077


def trusted_file(path):
    st = path.lstat()
    return stat.S_ISREG(st.st_mode) and st.st_uid == 0 and not st.st_mode & 0o022


def backup_id(path):
    # Bind the confirmation to this directory, even if its name is later reused.
    st = path.lstat()
    raw = f'{path.name}:{st.st_dev}:{st.st_ino}:{st.st_ctime_ns}'
    return hashlib.sha256(raw.encode()).hexdigest()[:32]


def backup_paths():
    backups = ROOT / 'backups'
    if not backups.exists():
        return
    if not private_directory(backups):
        raise ValueError('备份目录权限异常')
    protected = template_paths(config())
    # A bind mount can share the same device number as the backup.
    mounts = [line.split()[4] for line in Path('/proc/self/mountinfo').read_text().splitlines()]
    for path in backups.iterdir():
        if not BACKUP_NAME.fullmatch(path.name) or not private_directory(path):
            continue
        if any(path == p or path in p.parents or p in path.parents for p in protected):
            continue
        if any(p == str(path) or p.startswith(str(path) + '/') for p in mounts):
            continue
        if (path / 'incomplete').exists() or all(os.path.lexists(path / n) for n in FILES):
            yield path


def tree_size(path):
    st = path.lstat()
    if not stat.S_ISDIR(st.st_mode):
        return st.st_size
    return sum(tree_size(child) for child in path.iterdir())


def database_path(cfg):
    db = (ROOT / cfg.get('db_path', './data/stackpier.db')).resolve()
    return db.relative_to(DATA)


def snapshot_digest(path):
    # Only platform files can be restored. Template copies are never executed or restored.
    digest = hashlib.sha256()

    def add(item):
        st = item.lstat()
        digest.update(str(item.relative_to(path)).encode('utf-8', 'surrogateescape') + b'\0')
        digest.update(f'{st.st_mode}:{st.st_uid}:{st.st_gid}:{st.st_size}\0'.encode())
        if stat.S_ISDIR(st.st_mode):
            for child in sorted(item.iterdir()):
                add(child)
        elif stat.S_ISREG(st.st_mode):
            with item.open('rb') as src:
                for chunk in iter(lambda: src.read(131072), b''):
                    digest.update(chunk)
        else:
            raise ValueError('平台快照中有不支持的文件')
    for name in FILES:
        add(path / name)
    return digest.hexdigest()


def compatible(path, version):
    try:
        # Older releases lack the update API needed to reconnect after a switch.
        if newer_release(version, 'v0.3.1') or not all(trusted_file(path / n) for n in FILES if n != 'data'):
            return False
        if (path / 'VERSION').read_text().strip() != version or not (path / 'stackpier').stat().st_mode & 0o100:
            return False
        if (path / 'incomplete').exists() or not stat.S_ISDIR((path / 'data').lstat().st_mode):
            return False
        cfg = config()
        old = json.loads((path / 'config.json').read_text())
        if template_paths(old) != template_paths(cfg) or database_path(old) != database_path(cfg):
            return False
        db = path / 'data' / database_path(cfg)
        if db.resolve() != db or not stat.S_ISREG(db.lstat().st_mode):
            return False
        with (path / 'stackpier').open('rb') as binary:
            if binary.read(6) != b'\x7fELF\x02\x01':
                return False
        with contextlib.closing(sqlite3.connect(db.as_uri() + '?mode=ro&immutable=1', uri=True)) as conn:
            conn.execute('PRAGMA trusted_schema=OFF')
            generation, schema = conn.execute('SELECT format_generation, schema_version FROM stackpier_metadata WHERE id=1').fetchone()
            return generation == 'M6' and schema in (1, 2, 3)
    except (OSError, ValueError, TypeError, AttributeError, sqlite3.Error):
        return False


def verify_snapshot(path):
    actual = snapshot_digest(path)
    manifest = path / 'platform.sha256'
    # Legacy snapshots have no manifest. They still require a private root-owned
    # directory, trusted installation files, compatible layout and SQLite checks.
    if os.path.lexists(manifest) and (not trusted_file(manifest) or manifest.read_text().strip() != actual):
        raise ValueError('备份校验失败')
    db = path / 'data' / database_path(config())
    with contextlib.closing(sqlite3.connect(db.as_uri() + '?mode=ro&immutable=1', uri=True)) as conn:
        conn.execute('PRAGMA trusted_schema=OFF')
        if conn.execute('PRAGMA quick_check').fetchone() != ('ok',):
            raise ValueError('数据库校验失败')


def recovery_blocked():
    if PENDING.exists() or INITIAL.exists():
        return True
    return STATUS.exists() and json.loads(STATUS.read_text())['status'] not in ('succeeded', 'failed', 'rolled_back')


def backup_info(path, blocked):
    version = BACKUP_NAME.fullmatch(path.name)[1]
    created = datetime.datetime.fromtimestamp(path.stat().st_mtime, datetime.timezone.utc)
    if blocked:
        reason = '更新或恢复未完成，备份已保护'
    elif not compatible(path, version):
        reason = '备份不完整或与当前安装不兼容'
    else:
        reason = ''
    return dict(id=backup_id(path), version=version, created_at=created.isoformat(),
                size_bytes=tree_size(path), has_templates=(path / 'templates').is_dir(),
                can_delete=not blocked, can_restore=not reason, reason=reason)


def manage_backups(request, reply):
    blocked = recovery_blocked()
    if request == {'action': 'list'}:
        items = [backup_info(p, blocked) for p in backup_paths()]
        reply(dict(backups=sorted(items, key=lambda b: b['created_at'], reverse=True)))
        return
    if blocked:
        raise ValueError('恢复未完成')
    path = next((p for p in backup_paths() if backup_id(p) == request.get('id')), None)
    if not path:
        reply(dict(error='not_found'))
        return
    if request == {'action': 'delete', 'id': backup_id(path)}:
        if not shutil.rmtree.avoids_symlink_attacks:
            raise ValueError('无法安全删除')
        shutil.rmtree(path)
        if STATUS.exists():
            record = json.loads(STATUS.read_text())
            if record.get('backup') == str(path):
                record['backup'] = ''
                save_status(record)
        reply(dict(deleted=request['id']))
        return
    version = BACKUP_NAME.fullmatch(path.name)[1]
    if request != {'action': 'restore', 'id': backup_id(path), 'version': version} or not compatible(path, version):
        raise ValueError('无法回滚到该备份')
    verify_snapshot(path)
    perform_update(version, lambda op: reply(dict(operation=op)), source=path)


def upgrade(version, binary, report=None, source=None):
    backups = ROOT / 'backups'
    backups.mkdir(mode=0o700, exist_ok=True)
    if not private_directory(backups):
        raise ValueError('备份目录权限异常')
    backup = Path(tempfile.mkdtemp(dir=backups, prefix='backup-' + VERSION.read_text().strip() + '-'))
    (backup / 'incomplete').touch()
    print('升级前备份', backup, flush=True)
    if report:
        report('backing_up', backup=str(backup))
    systemctl('stop', UNIT.name)
    try:
        protected = template_paths(config())
        run('cp', '-a', '--reflink=auto', *(ROOT / n for n in FILES if n != 'data'), backup)
        copy_platform_data(DATA, backup / 'data', protected)
        if report:
            backup_templates(backup, protected)
        write(backup / 'platform.sha256', snapshot_digest(backup) + '\n')
        (backup / 'incomplete').unlink()
        run('sync', '-f', backup)
        mark_pending(backup)
    except BaseException:
        systemctl('start', UNIT.name)
        raise
    try:
        if report:
            report('installing')
        if source is None:
            os.replace(binary, ROOT / 'stackpier')
            write(UNIT, UNIT_TEXT, 0o644)
        else:
            # Keep the current account, credentials, service unit and live templates.
            copy_platform_data(source / 'data', DATA, protected, restoring=True)
            write(DATA / '.stackpier-restored', source.name + '\n')
            with tempfile.TemporaryDirectory(dir=ROOT) as tmp:
                staged = Path(tmp) / 'stackpier'
                run('cp', '-a', '--reflink=auto', source / 'stackpier', staged)
                os.replace(staged, ROOT / 'stackpier')
        if report:
            report('verifying')
        start()
        write(VERSION, version + '\n', 0o644)
        finish_upgrade()
    except BaseException:
        if PENDING.exists():
            if report:
                try:
                    report('rolling_back')
                except OSError:
                    pass  # Reporting failures must never prevent restoration.
            restore()
            if report:
                report('rolled_back', message='验证失败，已恢复并验证操作前的版本。')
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
    write(VERSION, version + '\n', 0o644)
    INITIAL.unlink()


def newer_release(current, target):
    part = r'(0|[1-9][0-9]{0,8})'
    stable = 'v' + r'\.'.join([part] * 3)
    a = re.fullmatch(stable + '(-pre)?', current)
    b = re.fullmatch(stable, target)
    if not a or not b:
        return False
    return (*map(int, a.groups()[:3]), not a[4]) < (*map(int, b.groups()), True)


def verify_latest(version):
    # Never accept an asset URL, command, or filesystem path over the socket.
    result = subprocess.check_output([
        'curl', '-q', '-fsS', '--proto', '=https', '--max-time', '12', '--max-filesize', '2097152',
        '-H', 'Accept: application/vnd.github+json', 'https://api.github.com/repos/kongshan4219/stackpier/releases/latest'])
    info = json.loads(result)
    assets = [a['name'] for a in info['assets']]
    if (info['tag_name'] != version or info['draft'] or info['prerelease'] or not info['published_at']
            or assets.count(ASSET) != 1 or assets.count('SHA256SUMS') != 1):
        raise ValueError('官方正式版或资产已变化')


def save_status(record):
    record['updated_at'] = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='seconds')
    write(STATUS, json.dumps(record, ensure_ascii=False) + '\n', 0o644)


def perform_update(version, acknowledge, source=None):
    current = VERSION.read_text().strip()
    if recovery_blocked() or (source is None and not newer_release(current, version)):
        raise ValueError('目标版本或本机安装状态不允许切换')
    record = dict(kind='restore' if source else 'update', version=version, previous_version=current, backup='', message='', pid=os.getpid())

    def report(phase, **fields):
        record.update(status=phase, **fields)
        save_status(record)

    report('backing_up' if source else 'downloading')
    try:
        acknowledge(record)
    except OSError:
        pass  # A disconnected browser cannot cancel a persisted operation.
    try:
        if source:
            upgrade(version, None, report, source)
        else:
            verify_latest(version)
            with tempfile.TemporaryDirectory(prefix='.download-', dir=ROOT) as tmp:
                work = Path(tmp)
                download(version, work)
                upgrade(version, work / ASSET, report)
    except Exception:
        phase = record['status']
        if phase == 'rolled_back':
            return
        if PENDING.exists() or phase == 'rolling_back':
            report('recovery_required', message='恢复未完成，请管理员检查备份与服务日志并重新运行安装脚本。')
            return
        if phase == 'downloading':
            report('failed', message='版本核对、下载或 SHA-256 校验失败，未替换程序。')
            return
        try:
            wait_ready()
        except Exception:
            report('recovery_required', message='原服务未通过检查，请管理员检查服务日志和备份。')
            return
        report('failed', message='备份或切换失败，请检查可用空间和服务日志。')
        return
    report('succeeded', message='目标版本已通过健康与鉴权检查。')


def serve_update():
    with socket.socket(fileno=0) as conn:
        conn.settimeout(4)
        line = conn.makefile('rb').readline(512)
        if not line.endswith(b'\n'):
            return
        lock = os.open(ROOT, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)

        def reply(payload):
            conn.sendall((json.dumps(payload) + '\n').encode())

        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            reply(dict(error='conflict'))
            return
        for path in (ROOT, CONFIG, VERSION, UNIT):
            st = path.lstat()
            if path.is_symlink() or st.st_uid or st.st_mode & 0o022:
                raise ValueError('安装文件必须由 root 独占写入')
        if unit_state() != 'loaded':
            raise ValueError('本机服务未安装')
        config()
        if line.startswith(b'{'):
            try:
                request = json.loads(line)
                if not isinstance(request, dict):
                    raise ValueError('请求格式无效')
                manage_backups(request, reply)
            except (ValueError, OSError, KeyError, TypeError, sqlite3.Error):
                reply(dict(error='conflict'))
            return
        perform_update(line[:-1].decode('ascii'), reply)


def install_updater():
    # Ship the same recovery code for CLI and socket activation in one release asset.
    worker = installer_source.split('\nparser = ', 1)[0] + '\nserve_update()\n'
    listener = ROOT / 'stackpier-update.socket'
    service = ROOT / 'stackpier-update@.service'
    for path in (listener, service):
        link = Path('/etc/systemd/system') / path.name
        if (link.exists() or link.is_symlink()) and link.resolve() != path:
            raise ValueError('更新服务单元已存在，请先核对')
    VERSION.chmod(0o644)
    write(ROOT / 'update.py', worker)
    write(service, '''[Unit]
Description=StackPier system update

[Service]
ExecStart=/usr/bin/python3 -I /opt/stackpier-server/update.py
StandardInput=socket
StandardOutput=journal
StandardError=journal
UMask=0077
''', 0o644)
    write(listener, '''[Unit]
Description=StackPier local update requests

[Socket]
ListenStream=/opt/stackpier-server/update.sock
Accept=yes
SocketUser=root
SocketGroup=stackpier
SocketMode=0660
RemoveOnStop=yes

[Install]
WantedBy=sockets.target
''', 0o644)
    systemctl('link', str(service))
    systemctl('enable', str(listener))
    systemctl('daemon-reload')
    systemctl('start', listener.name)
    # Only the CLI can reach this point under the exclusive lock after a verified start.
    if STATUS.exists():
        try:
            record = json.loads(STATUS.read_text())
            if record['status'] not in ('succeeded', 'failed', 'rolled_back'):
                record.update(status='failed', message='上次更新中断，管理员已重新验证本机服务。')
                save_status(record)
        except (ValueError, TypeError, KeyError):
            STATUS.rename(ROOT / 'update-status.invalid')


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
            install_updater()
            return
    with tempfile.TemporaryDirectory(prefix='.download-', dir=ROOT) as tmp:
        work = Path(tmp)
        download(version, work)
        if VERSION.exists():
            upgrade(version, work / ASSET)
        else:
            first_install(version, work / ASSET)
    install_updater()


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
