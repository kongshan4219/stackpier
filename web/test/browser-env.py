#!/usr/bin/env python3
"""一次性 StackPier 浏览器测试环境。两台 Linux 主机需要 python3，开发机需要 paramiko。

从 web/ 目录运行 python test/browser-env.py {prepare,status,update-source,resume,clean} RUN。
SSH 使用本机 known_hosts 和 .agents/test-backend.local.md 的 root 密码。
prepare 只接受全新环境。中断后先 status；offline 用同一 RUN resume，回收业务数据后 clean。
清理前关闭测试客户端，在本轮 Web 中卸载负载、删除草稿并等待任务结束。
挂载冲突时请先查清使用者，正常释放对应挂载。所有权冲突需人工核对，勿递归强删。
退出码 0 成功（含 status 两机均 absent），1 运行或安全检查失败，2 参数错误，3 环境不完整，130 手动中断。
"""

import argparse
import base64
from contextlib import ExitStack
import inspect
import json
from pathlib import Path
import re
import secrets
import sys


API = '192.168.5.211'
TARGET = '192.168.5.213'
TEST = Path(__file__).resolve().parent
RUN = r'[A-Za-z0-9][A-Za-z0-9_-]{0,63}'


class Refused(Exception):
    """A diagnostic suitable for display without exposing credential values."""


def remote_worker():
    """Sent over SSH stdin. One worker per host holds its lock until stdin closes."""
    import base64
    import errno
    import hashlib
    import http.client
    import json
    import os
    from pathlib import Path
    import pwd
    import re
    import shutil
    import socket
    import stat
    import subprocess
    import sys
    import time

    class Unsafe(Exception):
        pass

    def require(condition, message):
        if not condition:
            raise Unsafe(message)

    def reply(**fields):
        print(json.dumps(fields), flush=True)

    def cmd(*args, allowed=(0,)):
        p = subprocess.run(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                           stderr=subprocess.DEVNULL, timeout=45, encoding='utf-8')
        require(p.returncode in allowed, f'{args[0]} failed ({p.returncode})')
        return p.stdout

    def unit_info(name):
        keys = 'Id,LoadState,ActiveState,MainPID,ExecStart,WorkingDirectory,User,Transient,Description,FragmentPath'
        text = cmd('systemctl', 'show', '--property=' + keys, '--', name, allowed=(0, 4))
        props = dict(line.split('=', 1) for line in text.splitlines() if '=' in line)
        require(props.get('LoadState') and props.get('Id') == name, 'cannot identify systemd unit')
        return props

    def exec_path(info):
        match = re.match(r'^\{ path=([^ ;]+) ;', info['ExecStart'])
        require(match and info['ExecStart'].count('{ path=') == 1, 'ambiguous systemd ExecStart')
        return Path(match[1])

    def installed():
        info = unit_info('stackpier.service')
        require(info['ActiveState'] == 'active' and int(info['MainPID']) > 0,
                'stackpier.service must be running')
        binary = exec_path(info).resolve(strict=True)
        proc = Path('/proc') / info['MainPID'] / 'exe'
        require(binary.name == 'stackpier' and binary.is_file() and binary.samefile(proc),
                'installed executable differs from running stackpier.service')
        return proc

    def mounts_clear(path=None):
        path = root if path is None else path
        # mountinfo root is relative to the underlying filesystem, even for bind mounts.
        def decode(field):
            return re.sub(r'\\([0-7]{3})', lambda m: chr(int(m[1], 8)), field)

        mounts = []
        for line in Path('/proc/self/mountinfo').read_text().splitlines():
            _, _, device, origin, target = line.split()[:5]
            mounts.append((device, Path(decode(origin)), Path(decode(target))))
        require(all(path != target and path not in target.parents for _, _, target in mounts),
                'mount at or below run directory; release it before retrying')
        ancestors = [m for m in mounts if m[2] in path.parents]
        device, origin, target = max(ancestors, key=lambda m: len(m[2].parts))
        backing = origin / path.relative_to(target)
        require(all(dev != device or (src != backing and backing not in src.parents)
                    for dev, src, _ in mounts), 'run content is bind-mounted elsewhere')

    def identity():
        mounts_clear()
        if not os.path.lexists(root):
            return None
        info = root.lstat()
        require(stat.S_ISDIR(info.st_mode) and info.st_uid == 0 and not info.st_mode & 0o022,
                'unsafe run directory type, owner or permissions')
        try:
            record = json.loads(os.getxattr(root, attr, follow_symlinks=False))
        except (OSError, ValueError):
            raise Unsafe('missing or unreadable ownership marker; inspect manually')
        require(isinstance(record, dict) and record.get('id') == [host, run, info.st_dev, info.st_ino]
                and re.fullmatch(r'[a-f0-9]{32}', str(record.get('token', '')))
                and record.get('phase') in ('reserved', 'starting', 'ready', 'offline', 'retiring'),
                'wrong ownership marker; inspect manually')
        return record

    def mark(record, phase, flag):
        record = dict(record, phase=phase)
        os.setxattr(root, attr, json.dumps(record).encode(), flag, follow_symlinks=False)

    def unit_state(record):
        info = unit_info(unit)
        if info['LoadState'] == 'not-found':
            return 'absent'
        require(record and info['Transient'] == 'yes' and info['Description'] == description(record)
                and info['FragmentPath'] == '/run/systemd/transient/' + unit
                and info['WorkingDirectory'] == str(root) and info['User'] == 'stackpier'
                and exec_path(info) == root / 'stackpier', 'unit name occupied or ownership mismatch')
        if int(info['MainPID']):
            require((root / 'stackpier').samefile('/proc/' + info['MainPID'] + '/exe'),
                    'unit PID executable mismatch')
        return info['ActiveState']

    def description(record):
        return 'sp-web-' + record['token']

    def snapshot():
        record = identity()
        return {'token': record['token'] if record else None,
                'phase': record['phase'] if record else 'absent',
                'service': unit_state(record) if api else None}

    def timer_units_absent():
        for suffix in ('.timer', '.service'):
            require(unit_info(timer_base + suffix)['LoadState'] == 'not-found',
                    'timer or companion service still exists on .213; check the workload')

    def require_target_idle():
        timer_units_absent()
        for kind in ('binary', 'service'):
            name = f'stackpier-web-{kind}-{tag}.service'
            require(unit_info(name)['LoadState'] == 'not-found', f'{name} still exists on .213')
        label = f'label=com.docker.compose.project=stackpier-web-compose-{tag}'
        for command in (('ps', '-aq'), ('network', 'ls', '-q'), ('volume', 'ls', '-q')):
            found = cmd('docker', *command, '--filter', label).strip()
            require(not found, 'Compose resources still exist for this run on .213')

    def check_stamp(record):
        if not os.path.lexists(stamp):
            return False
        info = stamp.lstat()
        require(stamp.parent.resolve(strict=True) == stamp.parent and stat.S_ISREG(info.st_mode)
                and info.st_uid == 0 and info.st_nlink == 1 and info.st_size == 0,
                'unexpected systemd timer stamp type or owner; inspect manually')
        mounts_clear(stamp)
        require(record.get('stamp_absent_at_claim'), 'missing timer stamp baseline')
        return True

    def preflight():
        require(snapshot()['phase'] == 'absent', 'run already exists; use status and clean')
        if api:
            require(pwd.getpwnam('stackpier').pw_uid != 0, 'stackpier account must be unprivileged')
            installed()
            with socket.socket() as sock:
                try:
                    sock.bind((host, 18082))
                except OSError:
                    raise Unsafe('cannot bind test address/port; check address and current listener')
        else:
            require_target_idle()
            cmd('docker', 'compose', 'version')
            cmd('docker', 'image', 'inspect', '--format', '{{.Id}}', 'busybox:1.37.0')
            require(not os.path.lexists(stamp), 'timer stamp already exists; choose a fresh run')

    def claim(token):
        preflight()
        root.mkdir(mode=0o700)
        info = root.lstat()
        record = {'id': [host, run, info.st_dev, info.st_ino], 'token': token}
        if not api:
            record['stamp_absent_at_claim'] = True
        mark(record, 'reserved', os.XATTR_CREATE)

    def health():
        conn = http.client.HTTPConnection(host, 18082, timeout=2)
        try:
            conn.request('GET', '/api/v1/health')
            res = conn.getresponse()
            return res.status == 200 and json.loads(res.read(4096))['data']['status'] == 'ok'
        except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError):
            return False
        finally:
            conn.close()

    def start(record, req):
        require(api and record['phase'] == 'reserved' and unit_state(record) == 'absent',
                'start requires a fresh reservation')
        account = pwd.getpwnam('stackpier')
        with installed().open('rb') as src, (root / 'stackpier').open('xb') as dest:
            shutil.copyfileobj(src, dest)
        (root / 'stackpier').chmod(0o755)
        data.mkdir(mode=0o700)
        os.chown(data, account.pw_uid, account.pw_gid)
        config = root / 'config.json'
        with config.open('x') as out:
            json.dump(dict(listen_addr=host + ':18082', data_dir=str(data), db_path=str(db),
                           master_key=req['key']), out)
        os.chown(config, account.pw_uid, account.pw_gid)
        config.chmod(0o600)
        source = root / 'stackpier-smoke-input'
        source.mkdir()
        for name, content in req['fixtures'].items():
            require(re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9._-]*', name), 'invalid fixture name')
            path = source / name
            with path.open('xb') as out:
                out.write(base64.b64decode(content, validate=True))
            path.chmod(0o644)
        source.chmod(0o755)
        os.chown(root, 0, account.pw_gid)
        root.chmod(0o750)
        mark(record, 'starting', os.XATTR_REPLACE)
        launch(record)
        await_ready(record)

    def launch(record):
        cmd('systemd-run', '--collect', '--unit=' + unit, '--description=' + description(record),
            '--property=User=stackpier', '--property=WorkingDirectory=' + str(root),
            '--property=Type=exec', '--property=UMask=0077', '--', str(root / 'stackpier'))

    def await_ready(record):
        for _ in range(40):
            state = unit_state(record)
            require(state in ('active', 'activating'), 'test unit exited during startup')
            if state == 'active' and health() and db.is_file():
                mark(record, 'ready', os.XATTR_REPLACE)
                return
            time.sleep(0.25)
        raise Unsafe('health check timed out')

    def check_db(record):
        if record['phase'] in ('reserved', 'retiring'):
            return
        require(data.is_dir() and not data.is_symlink(), 'data directory missing or replaced')
        for path in (db, Path(str(db) + '-wal'), Path(str(db) + '-shm'), Path(str(db) + '-journal')):
            if os.path.lexists(path):
                info = path.lstat()
                require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1, 'unsafe SQLite file')
        if not db.exists() and record['phase'] == 'starting' and unit_state(record) == 'absent':
            return  # Exec failed before opening SQLite. Peer contents are checked separately.
        require(db.is_file(), 'database missing; restore this run database before cleanup')
        # Query with the service UID, including SQLite sidecar access during WAL recovery.
        script = ("import sqlite3,sys; from contextlib import closing\n"
                  "with closing(sqlite3.connect(sys.argv[1],uri=True)) as c:\n"
                  " print(*c.execute(\"SELECT (SELECT count(*) FROM workloads),\"\n"
                  "                  \"(SELECT count(*) FROM tasks WHERE status NOT IN ('failed','succeeded'))\").fetchone())")
        result = cmd('runuser', '-u', 'stackpier', '--', 'python3', '-I', '-c', script,
                     db.as_uri() + '?mode=ro').strip()
        require(result == '0 0', 'workloads or unfinished tasks remain; uninstall/delete drafts in this run and wait')

    def target_dirs():
        # Mapping deletion can leave empty slug and smoke-data directories. Only rmdir
        # these; a new file appearing after the check also prevents deletion.
        dirs = []

        def visit(parent):
            for entry in parent.iterdir():
                require((parent != root or entry.name == 'workloads') and not entry.is_symlink()
                        and entry.is_dir(),
                        'managed_root contains residual data; release mappings and inspect workload directories')
                visit(entry)
                dirs.append(entry)

        visit(root)
        return dirs

    def removable(record):
        if api:
            state = unit_state(record)
            if record['phase'] in ('reserved', 'retiring'):
                require(state == 'absent', 'unexpected service during reservation/retirement')
            check_db(record)
        else:
            require_target_idle()
            target_dirs()
            check_stamp(record)

    def stop_unit(record):
        if unit_state(record) != 'absent':
            cmd('systemctl', 'stop', '--', unit)
            for _ in range(20):
                if unit_state(record) == 'absent':
                    break
                time.sleep(0.1)
        require(unit_state(record) == 'absent', 'unit has not been collected; retry status/clean')

    def quiesce(record):
        removable(record)
        stop_unit(record)
        check_db(record)  # Catch a deployment racing the pre-stop check. Keep DB for recovery.

    def instance_files():
        files = []
        for path in (root / 'stackpier', root / 'config.json', db):
            require(path.resolve(strict=True) == path and path.is_file(), 'instance file missing or replaced')
            info = path.stat()
            files.append([info.st_dev, info.st_ino])
        config = json.loads((root / 'config.json').read_text())
        require((config.get('listen_addr'), config.get('data_dir'), config.get('db_path')) ==
                (host + ':18082', str(data), str(db)), 'instance configuration no longer points to this run')
        return files

    def pause(record):
        require(record['phase'] == 'ready' and unit_state(record) == 'active' and health(),
                'pause requires the healthy owned instance')
        record['instance_files'] = instance_files()
        mark(record, 'offline', os.XATTR_REPLACE)  # Persist recovery information before stopping.
        stop_unit(record)
        return reserve_port()

    def reserve_port():
        # Permit existing TIME_WAIT connections, then hold the address without listening.
        guard = socket.socket()
        guard.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            guard.bind((host, 18082))
        except OSError:
            guard.close()
            raise Unsafe('test port occupied; inspect the current listener before resume')
        guard.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 0)
        return guard

    def offline_check(record):
        require(record['phase'] == 'offline' and unit_state(record) == 'absent' and port_guard is not None,
                'offline window lost the owned outage')
        with socket.socket() as probe:
            probe.settimeout(2)
            require(probe.connect_ex((host, 18082)) == errno.ECONNREFUSED, 'test port still accepts connections')

    def resume(record):
        nonlocal port_guard
        require(record['phase'] == 'offline' and instance_files() == record.get('instance_files'),
                'resume requires the original executable, config and database')
        if unit_state(record) == 'absent':
            guard = port_guard or reserve_port()
            guard.close()
            port_guard = None
            launch(record)
        await_ready(record)  # Also handles interruption after launch and before marking ready.

    def remove(record):
        removable(record)
        if api:
            require(unit_state(record) == 'absent', 'cleanup requires the API to be stopped')
            mark(record, 'retiring', os.XATTR_REPLACE)
            record = dict(record, phase='retiring')
        # A private mount namespace prevents later mount propagation into the deletion walk.
        # The child rechecks the frozen mount table and marker before unlinking any files.
        pid = os.fork()
        if pid == 0:
            try:
                import ctypes
                libc = ctypes.CDLL(None, use_errno=True)
                require(libc.unshare(0x00020000) == 0, 'cannot isolate mount namespace')  # CLONE_NEWNS
                cmd('mount', '--make-rprivate', '/')
                require(identity() == record, 'marker changed before deletion')
                if api:
                    require(shutil.rmtree.avoids_symlink_attacks, 'fd-safe rmtree unavailable')
                    shutil.rmtree(root)
                else:
                    for directory in target_dirs():
                        directory.rmdir()
                    if check_stamp(record):
                        stamp.unlink()
                    root.rmdir()
                os._exit(0)
            except BaseException:
                os._exit(1)
        require(os.waitpid(pid, 0)[1] == 0, 'directory cleanup refused/interrupted; inspect mounts and retry')

    try:
        init = json.loads(sys.stdin.readline())
        run, host = init['run'], init['host']
        require(re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_-]{0,63}', run) and host in ('192.168.5.211', '192.168.5.213'),
                'invalid run or host')
        require(os.geteuid() == 0 and os.environ.get('SSH_CONNECTION', '').split()[2:3] == [host],
                'wrong SSH destination or account')
        os.umask(0o077)
        api = host.endswith('.211')
        root = Path('/opt') / ('sp-web-' + run)
        require(root.parent.resolve(strict=True) == root.parent and root.parent.stat().st_uid == 0
                and not root.parent.stat().st_mode & 0o022, 'unsafe /opt parent')
        # Linux abstract sockets reserve only this run and disappear on process exit.
        lock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            lock.bind('\0stackpier.browser-env.' + run)
        except OSError:
            raise Unsafe('another operation holds this run; wait and retry')
        # Matches Smoke.slug('timer') in test/browser-smoke.py.
        tag = hashlib.sha256(run.encode()).hexdigest()[:10]
        timer_base = 'stackpier-web-timer-' + tag
        stamp = Path('/var/lib/systemd/timers') / ('stamp-' + timer_base + '.timer')
        attr = 'user.stackpier.browser-env.v1'
        unit = root.name + '.service'
        data = root / 'data'
        db = data / 'stackpier.db'
        port_guard = None
        reply(ok=True)
        for line in sys.stdin:
            req = json.loads(line)
            op = req['op']
            result = None
            if op == 'status':
                result = snapshot()
                if api and result['service'] == 'active':
                    result['healthy'] = health()
            elif op == 'preflight':
                preflight()
            elif op == 'claim':
                claim(req['token'])
            else:
                record = identity()
                require(record and record['token'] == req['token'], 'run marker changed')
                if op == 'start':
                    start(record, req)
                elif op == 'pause' and api:
                    port_guard = pause(record)
                elif op == 'offline-check' and api:
                    offline_check(record)
                elif op == 'resume' and api:
                    resume(record)
                elif op == 'target-clock' and not api:
                    require(record['phase'] == 'reserved', 'target reservation changed')
                    result = [Path('/proc/sys/kernel/random/boot_id').read_text().strip(), time.monotonic_ns() // 1000]
                elif op == 'update-source' and api:
                    require(record['phase'] == 'ready' and unit_state(record) == 'active', 'test service must be ready')
                    source = root / 'stackpier-smoke-input' / 'message.txt'
                    require(source.resolve(strict=True) == source and source.lstat().st_nlink == 1,
                            'unexpected mapping source')
                    require(source.read_text().strip() in ('smoke-v1', 'smoke-v2'), 'unexpected mapping content')
                    source.write_text('smoke-v2\n')
                elif op == 'check':
                    removable(record)
                elif op == 'quiesce' and api:
                    quiesce(record)
                elif op == 'remove':
                    remove(record)
                else:
                    raise Unsafe('unknown operation')
            reply(ok=True, result=result)
    except Unsafe as exc:
        reply(error=str(exc))
    except Exception as exc:
        # Never forward raw command output, JSON, SQLite errors or exception arguments.
        reply(error=type(exc).__name__ + ' during ' + locals().get('op', 'host/lock checks'))


class Peer:
    def __init__(self, stack, host, run, password):
        import paramiko
        self.host = host
        client = stack.enter_context(paramiko.SSHClient())
        client.load_system_host_keys()
        client.connect(host, username='root', password=password, allow_agent=False, look_for_keys=False,
                       timeout=10, banner_timeout=10, auth_timeout=10)
        bootstrap = "python3 -I -u -c 'import json,sys; exec(json.loads(sys.stdin.readline())); remote_worker()'"
        self.stdin, self.stdout, _ = client.exec_command(bootstrap, timeout=90)
        stack.callback(self.stdin.close)
        self.send(inspect.getsource(remote_worker))
        self.send({'host': host, 'run': run})
        self.receive()

    def send(self, obj):
        self.stdin.write(json.dumps(obj) + '\n')
        self.stdin.flush()

    def receive(self):
        line = self.stdout.readline(8192)
        if not line:
            raise Refused(f'{self.host} helper disconnected; check python3 and run status')
        msg = json.loads(line)
        if not msg.get('ok'):
            raise Refused(f"{self.host} {msg['error']}")
        return msg.get('result')

    def call(self, op, **args):
        self.send(dict(args, op=op))
        return self.receive()


def credentials():
    rows = {}
    path = TEST.parent / '.agents/test-backend.local.md'
    for line in path.read_text(encoding='utf-8-sig').splitlines():
        match = re.fullmatch(r'\|\s*(.*?)\s*\|\s*`([^`]+)`\s*\|\s*', line)
        if match:
            rows[match[1]] = match[2]
    if rows.get('SSH 用户') != 'root' or not all(rows.get(k) for k in ('当前后端 `master_key`', 'SSH 密码')):
        raise Refused('check the current master_key and root SSH rows in .agents/test-backend.local.md')
    return rows['SSH 密码'], rows['当前后端 `master_key`']


def fixtures():
    folder = TEST / 'mapping-source'
    files = {}
    for path in folder.iterdir():
        if path.is_symlink() or not path.is_file() or not re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9._-]*', path.name):
            raise Refused('unexpected entry in test/mapping-source')
        files[path.name] = base64.b64encode(path.read_bytes()).decode('ascii')
    if 'message.txt' not in files:
        raise Refused('missing test/mapping-source/message.txt')
    return files


def operate(action, run):
    password, key = credentials()
    with ExitStack() as stack:
        api, target = (Peer(stack, host, run, password) for host in (API, TARGET))
        if action == 'prepare':
            files = fixtures()
            token = secrets.token_hex(16)
            for peer in (api, target):
                peer.call('preflight')
            for peer in (api, target):
                peer.call('claim', token=token)
            api.call('start', token=token, key=key, fixtures=files)
        a, b = (peer.call('status') for peer in (api, target))
        root = '/opt/sp-web-' + run
        print(f"{API} {root} phase={a['phase']} service={a['service']} health={a.get('healthy', False)}")
        print(f"{TARGET} managed_root={root} phase={b['phase']}")
        if action == 'status' and a['phase'] == b['phase'] == 'absent':
            return 0
        if b['token'] and a['token'] != b['token']:
            raise Refused('two-host ownership mismatch; inspect both markers manually')
        if a['phase'] == 'offline':
            if b['phase'] != 'reserved':
                raise Refused('offline recovery requires the original target reservation')
            if action == 'resume':
                api.call('resume', token=a['token'])
                print(f'http://{API}:18082/')
                return 0
            print(f'Interrupted offline timer run. Recover with: python test/browser-env.py resume {run}')
            return 3
        if action == 'clean':
            if a['token']:
                for peer, state in ((api, a), (target, b)):
                    if state['token']:
                        peer.call('check', token=state['token'])
                api.call('quiesce', token=a['token'])
                if b['token']:
                    target.call('remove', token=b['token'])
                api.call('remove', token=a['token'])
            print('clean complete')
            return 0
        if a['phase'] == 'ready' and a.get('healthy') and b['phase'] == 'reserved':
            if action == 'update-source':
                api.call('update-source', token=a['token'])
                print('mapping source: smoke-v2')
            print(f'http://{API}:18082/')
            return 0
        if a['phase'] in ('ready', 'starting') and a['service'] == 'absent' and b['token']:
            print('If workload recovery is needed, verify the config and original DB first, then on .211 run:')
            print(f"systemd-run --collect --unit=sp-web-{run}.service --description=sp-web-{a['token']} "
                  f'--property=User=stackpier --property=WorkingDirectory={root} '
                  f'--property=Type=exec --property=UMask=0077 -- {root}/stackpier')
        return 3


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('action', choices=('prepare', 'status', 'update-source', 'resume', 'clean'))
    parser.add_argument('run', help='1–64 ASCII letters, digits, _ or -; start with a letter/digit')
    args = parser.parse_args()
    if not re.fullmatch(RUN, args.run):
        parser.error('invalid run identifier')
    try:
        return operate(args.action, args.run)
    except KeyboardInterrupt:
        return 130
    except Exception as exc:
        message = str(exc) if isinstance(exc, Refused) else type(exc).__name__
        print(f'{args.action} {args.run}: {message}', file=sys.stderr)
        print('Inspect with status, resolve the reported condition, then retry clean with the same run.', file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
