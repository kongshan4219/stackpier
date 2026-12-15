
# Appended to the project runtime. Each invocation accepts exactly one
# framed request. No output from a project program may enter this stream.
from contextlib import contextmanager, ExitStack
import fcntl
import pwd
import signal
import struct
import time


def require_export(test, reason='unsafe_entry'):
    if not test:
        raise Refused(reason)


def export_path(rel):
    require_export(rel and '\\' not in rel and all(s not in ('', '.', '..') for s in rel.split('/')))
    require_export(not re.search(r'[\x00-\x1f\x7f-\x9f]', rel) and len(rel.encode()) <= 4096)
    return rel


def mount_id(fd):
    for line in Path('/proc/self/fdinfo', str(fd)).read_text().splitlines():
        if line.startswith('mnt_id:'):
            return line.split()[1]
    raise Refused('mount_check_failed')


@contextmanager
def export_fd(parent, name, mount=None):
    # O_NONBLOCK also prevents a replaced FIFO from hanging the exporter.
    before = os.stat(name, dir_fd=parent, follow_symlinks=False)
    require_export(stat.S_ISDIR(before.st_mode) or (stat.S_ISREG(before.st_mode) and before.st_nlink == 1))
    fd = os.open(name, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=parent)
    try:
        require_export(os.path.samestat(before, os.fstat(fd)))
        if mount is not None:
            require_export(mount_id(fd) == mount, 'mount_boundary')
        yield fd
        after = os.stat(name, dir_fd=parent, follow_symlinks=False)
        require_export(os.path.samestat(before, after) and
                       (before.st_size, before.st_ctime_ns, before.st_mtime_ns) ==
                       (after.st_size, after.st_ctime_ns, after.st_mtime_ns), 'source_changed')
    finally:
        os.close(fd)


@contextmanager
def export_open(fd, rel, mount):
    first, _, more = export_path(rel).partition('/')
    with export_fd(fd, first, mount) as child:
        if more:
            with export_open(child, more, mount) as result:
                yield result
        else:
            yield child


def export_tree(base, method, target=None):
    entries, total = [], 0
    deadline = time.monotonic() + method['timeout_sec']
    declarations = method['outputs']

    def walk(fd, rel, mount):
        nonlocal total
        export_path(rel)
        st = os.fstat(fd)
        directory = stat.S_ISDIR(st.st_mode)
        typ = 'directory' if directory else 'file'
        require_export(len(entries) < method['max_entries'], 'entry_limit')
        require_export(any(rel == o['path'] or
                           (o['type'] == 'directory' and rel.startswith(o['path'] + '/')) or
                           (directory and o['path'].startswith(rel + '/')) for o in declarations), 'undeclared_output')
        item = dict(path=rel, type=typ, mode=stat.S_IMODE(st.st_mode) & 0o777, size=0, sha256='')
        entries.append(item)
        if directory:
            if target:
                (target / rel).mkdir(parents=True, exist_ok=True, mode=0o700)
            with os.scandir(fd) as iterator:
                names = set()
                for child in iterator:
                    names.add(child.name)
                    walk_child(fd, child.name, rel + '/' + child.name, mount)
            with os.scandir(fd) as iterator:
                require_export(all(c.name in names and names.remove(c.name) is None for c in iterator)
                               and not names, 'source_changed')
        else:
            total += st.st_size
            require_export(total <= method['max_bytes'], 'size_limit')
            digest = hashlib.sha256()
            dest = None
            if target:
                (target / rel).parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                dest = (target / rel).open('xb')
            try:
                while True:
                    require_export(time.monotonic() < deadline, 'timeout')
                    chunk = os.read(fd, 1024 * 1024)
                    if not chunk:
                        break
                    item['size'] += len(chunk)
                    require_export(item['size'] <= st.st_size, 'source_changed')
                    digest.update(chunk)
                    if dest:
                        dest.write(chunk)
                require_export(item['size'] == st.st_size, 'source_changed')
                item['sha256'] = digest.hexdigest()
            finally:
                if dest:
                    dest.close()
        if not target:
            os.fsync(fd)

    def walk_child(parent, name, rel, mount):
        with export_fd(parent, name, mount) as child:
            walk(child, rel, mount)

    with export_fd(None, base) as fd:
        mount = mount_id(fd)
        if target:
            for rel in method['sources']:
                with export_open(fd, rel, mount) as child:
                    walk(child, rel, mount)
        else:
            with os.scandir(fd) as iterator:
                for child in iterator:
                    walk_child(fd, child.name, child.name, mount)
            os.fsync(fd)
    indexed = {e['path']: e for e in entries}
    for output in declarations:
        rel = output['path']
        item = indexed.get(rel)
        require_export(item or not output['required'], 'missing_output')
        if item:
            require_export(item['type'] == output['type'], 'invalid_output')
            if not output['allow_empty']:
                require_export(item['size'] or any(k.startswith(rel + '/') for k in indexed), 'empty_output')
    require_export(entries, 'missing_output')
    return sorted(entries, key=lambda e: e['path'])


def group_alive(pid):
    try:
        os.killpg(pid, 0)
        return True
    except ProcessLookupError:
        return False


def run_export(q, project, out, lock):
    m = q['method']
    account = pwd.getpwnam(m['run_as'])

    def demote():
        if os.geteuid() == 0:
            os.initgroups(account.pw_name, account.pw_gid)
            os.setgid(account.pw_gid)
            os.setuid(account.pw_uid)

    if account.pw_uid != os.geteuid():
        os.chown(out, account.pw_uid, account.pw_gid)
    if m['kind'] == 'paths':
        if account.pw_uid == os.geteuid():
            export_tree(project, m, out)
            return
        pid = os.fork()
        if pid == 0:
            try:
                demote()
                export_tree(project, m, out)
            except Exception:
                os._exit(1)
            os._exit(0)
        require_export(os.waitpid(pid, 0)[1] == 0, 'export_failed')
        return
    command = []
    if m['kind'] == 'script':
        require_export(m['interpreter'] in ('/bin/sh', '/bin/bash', '/usr/bin/bash', '/usr/bin/python3', '/usr/bin/sh'))
        command.append(m['interpreter'])
    else:
        require_export(m['kind'] == 'program')
    entry = export_path(m['entry'])
    files = m.get('files') or []
    require_export(entry in [f['path'] for f in files])
    command.append(str(project / entry))
    env = q.get('env') or {}
    require_export(set(env) <= set(m.get('env_names') or []))
    env.update(PATH='/usr/local/bin:/usr/bin:/bin', HOME=account.pw_dir, LANG='C.UTF-8',
               STACKPIER_PROJECT_DIR=str(project), STACKPIER_BACKUP_DIR=str(out),
               STACKPIER_WORKLOAD_ID=q['identity']['workload_id'])
    if q.get('compose_project'):
        env['STACKPIER_COMPOSE_PROJECT'] = q['compose_project']

    # Execute only the verified bytes. The template entry may be replaced
    # after hashing, and files uploaded from Windows have no execute bit.
    with ExitStack() as stack:
        with tempfile.TemporaryFile(dir=out.parent) as program, export_fd(None, project) as fd:
            for f in files:
                with export_open(fd, f['path'], mount_id(fd)) as source:
                    st = os.fstat(source)
                    require_export(stat.S_ISREG(st.st_mode) and f['mode'] == stat.S_IMODE(st.st_mode)
                                   and not st.st_mode & 0o022, 'method_changed')
                    h = hashlib.sha256()
                    for chunk in iter(lambda: os.read(source, 1024 * 1024), b''):
                        h.update(chunk)
                        if f['path'] == entry:
                            program.write(chunk)
                    require_export(h.hexdigest() == f['sha256'], 'method_changed')
                    if f['path'] == entry and m['kind'] == 'program' and not st.st_mode & 0o111:
                        program.seek(0)
                        require_export(program.read(4) == b'\x7fELF', 'method_changed')
            program.flush()
            os.fchmod(program.fileno(), 0o555 if m['kind'] == 'program' else 0o444)
            verified = stack.enter_context(open('/proc/self/fd/' + str(program.fileno()), 'rb'))
        # Close every writable descriptor before exec. The kernel validates
        # a native executable and rejects incompatible formats.
        path = '/proc/self/fd/' + str(verified.fileno())
        executable = None
        if m['kind'] == 'script':
            command[-1] = path
        else:
            executable = path
        child = subprocess.Popen(command, executable=executable, cwd=project, env=env,
                                 stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                 stderr=subprocess.DEVNULL, start_new_session=True, preexec_fn=demote,
                                 pass_fds=(lock.fileno(), verified.fileno()))
    timed_out = False
    try:
        child.wait(timeout=m['timeout_sec'])
    except subprocess.TimeoutExpired:
        timed_out = True
        for sig in (signal.SIGTERM, signal.SIGKILL):
            if group_alive(child.pid):
                os.killpg(child.pid, sig)
            try:
                child.wait(timeout=2)
            except subprocess.TimeoutExpired:
                pass
    if group_alive(child.pid):
        raise Refused('process_unconfirmed')
    require_export(not timed_out, 'timeout')
    require_export(child.returncode == 0, 'export_failed')


def export_once(q, project, work, lock):
    out = work / 'out'
    out.mkdir(mode=0o700)
    try:
        m = q['method']
        require_export(shutil.disk_usage(work).free >= m['max_bytes'], 'insufficient_space')
        run_export(q, project, out, lock)
        if os.geteuid() == 0:
            os.chown(out, 0, 0)
            os.chmod(out, 0o700)
        entries = export_tree(out, m)
        manifest = json.dumps(entries, separators=(',', ':'), ensure_ascii=False)
        require_export(len(manifest.encode()) <= 64 * 1024 * 1024, 'manifest_limit')
        atomic(work / 'manifest.json', manifest)
        result = dict(status='sealed', manifest_digest=sha(work / 'manifest.json'))
    except Refused as exc:
        if exc.reason == 'process_unconfirmed':
            return dict(status='unknown', reason=exc.reason)
        result = dict(status='failed', reason=exc.reason)
    except (KeyError, OSError, subprocess.SubprocessError):
        result = dict(status='failed', reason='export_failed')
    atomic(work / 'result.json', result)
    return result


def send_export(q, result, fd=None, length=0, digest=''):
    head = {k: q.get(k) for k in ('protocol', 'action', 'attempt_id', 'request_id')}
    head.update(result, length=length, sha256=digest)
    encoded = json.dumps(head, separators=(',', ':')).encode()
    require_export(len(encoded) <= 65536)
    sys.stdout.buffer.write(struct.pack('>I', len(encoded)) + encoded)
    while length:
        block = os.read(fd, min(length, 1024 * 1024))
        require_export(block, 'short_read')
        sys.stdout.buffer.write(block)
        length -= len(block)
    sys.stdout.buffer.flush()


def do_export(q):
    action = q['action']
    require_export(q['protocol'] == 1 and re.fullmatch(r'[a-zA-Z0-9_-]{1,100}', q['attempt_id']))
    root = Path(q['dir'])
    require_export(root.is_absolute() and '..' not in root.parts)
    check_host(root, Path('/etc/systemd/system/stackpier.service'))
    require_export(kind(root / 'state') == 'directory' and kind(root / 'project') == 'directory')
    require_export(record(root / 'state', 'identity.json') == q['identity'], 'identity_mismatch')
    release = record(root / 'state', 'release.json')
    same_release = (release and release['workload_id'] == q['identity']['workload_id'] and
                    release['task_id'] == q['release_task'] and release['version'] == q['version'] and
                    release['config_revision'] == q['revision'])
    intent = {k:q[k] for k in ('attempt_id', 'request_id', 'identity', 'version', 'revision', 'release_task', 'approval_digest')}
    parent = root / 'backup'
    work = parent / q['attempt_id']
    created = False
    if kind(parent) is not None:
        require_export(kind(parent) == 'directory' and parent.stat().st_uid == os.geteuid()
                       and not parent.stat().st_mode & 0o022)
    if not same_release or action == 'begin' and (release != q['release'] or
                                                 not kind(root / '.env') or sha(root / '.env') != q['env_sha']):
        # A fresh, explicitly refused begin is evidence of no execution.
        # A missing directory on a later probe cannot give that guarantee.
        if action == 'begin' and kind(work) is None:
            return send_export(q, dict(status='not_started', reason='release_changed'))
        raise Refused('release_changed')
    if action == 'begin':
        parent.mkdir(mode=0o711, exist_ok=True)
        sync_dir(root)
    if kind(parent) is None or (kind(parent) == 'directory' and kind(work) is None):
        if action in ('ack', 'discard'):
            return send_export(q, dict(status='acknowledged'))
        require_export(action == 'begin', 'attempt_missing')
    require_export(kind(parent) == 'directory' and parent.stat().st_uid == os.geteuid()
                   and not parent.stat().st_mode & 0o022)
    if action == 'begin':
        try:
            work.mkdir(mode=0o711)
            sync_dir(parent)
            created = True
        except FileExistsError:
            pass
    require_export(kind(work) == 'directory' and work.stat().st_uid == os.geteuid()
                   and not work.stat().st_mode & 0o022)
    # Query and retrieval requests omit variables. Bind a repeated begin to
    # all original input, without retaining any environment values.
    if action == 'begin':
        encoded = json.dumps(q, sort_keys=True, separators=(',', ':')).encode()
        intent['input_digest'] = hashlib.sha256(encoded).hexdigest()
    if created:
        atomic(work / 'request.json', intent)
    saved = record(work, 'request.json')
    require_export(saved and saved.get('input_digest'), 'attempt_mismatch')
    if action != 'begin':
        saved.pop('input_digest')
    require_export(saved == intent, 'attempt_mismatch')
    require_export(kind(work / 'lock') == (None if created else 'file'))
    with (work / 'lock').open('xb' if created else 'rb') as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return send_export(q, dict(status='running'))
        result = export_once(q, root / 'project', work, lock) if created else record(work, 'result.json')
        if not result and action in ('status', 'discard') and kind(work / 'manifest.json') is None:
            out = work / 'out'
            if kind(out) is None or (kind(out) == 'directory' and not any(out.iterdir())):
                if action == 'status':
                    return send_export(q, dict(status='unknown', reason='stopped_no_output'))
                result = dict(status='failed', reason='discarded')
                action = 'ack'
        require_export(result, 'missing_result')
        if action in ('begin', 'status'):
            return send_export(q, result)
        digest = result.get('manifest_digest', '')
        require_export(digest == q.get('manifest_digest', ''), 'manifest_mismatch')
        if action == 'ack':
            require_export((digest and q.get('backup_id') and result['status'] == 'sealed') or
                           (not digest and result['status'] == 'failed'))
            require_export({p.name for p in work.iterdir()} <=
                           {'out', 'result.json', 'manifest.json', 'request.json', 'lock'})
            require_export(shutil.rmtree.avoids_symlink_attacks)
            shutil.rmtree(work)
            sync_dir(parent)
            if not any(parent.iterdir()):
                parent.rmdir()
                sync_dir(root)
            return send_export(q, dict(status='acknowledged'))
        manifest = work / 'manifest.json'
        require_export(result['status'] == 'sealed' and digest and sha(manifest) == digest, 'manifest_mismatch')
        if action == 'manifest':
            with export_fd(None, manifest) as fd:
                return send_export(q, result, fd, os.fstat(fd).st_size, digest)
        require_export(action == 'fetch' and q.get('index', 0) >= 0)
        entry = json.loads(manifest.read_bytes())[q.get('index', 0)]
        require_export(entry['type'] == 'file')
        with export_fd(None, work / 'out') as base:
            with export_open(base, entry['path'], mount_id(base)) as fd:
                require_export(os.fstat(fd).st_size == entry['size'])
                send_export(q, result, fd, entry['size'], entry['sha256'])


if __name__ == '__main__':
    os.umask(0o066)
    signal.signal(signal.SIGHUP, signal.SIG_IGN)
    n = struct.unpack('>I', sys.stdin.buffer.read(4))[0]
    if not 0 < n <= 65536:
        sys.exit(2)
    req = json.loads(sys.stdin.buffer.read(n))
    try:
        do_export(req)
    except (Refused, OSError, KeyError, IndexError, ValueError, TypeError, RecursionError) as exc:
        send_export(req, dict(status='unknown', reason=exc.reason if isinstance(exc, Refused) else 'unconfirmed'))
