"""Single SSH request. All paths are derived from the validated namespace.
No input is executed as a command. Only manager-approved relative operations
are applied, and no filesystem traversal follows links.
"""
import ctypes
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile


class Refused(Exception):
    def __init__(self, reason, path='', service=''):
        self.service = service
        self.reason, self.path = reason, path


def kind(p):
    try:
        st = p.lstat()
    except FileNotFoundError:
        return None
    if stat.S_ISDIR(st.st_mode):
        return 'directory'
    if stat.S_ISREG(st.st_mode) and st.st_nlink == 1:
        return 'file'
    raise Refused('unsafe_entry', p.name)


def safe_path(base, rel):
    if not rel or '\\' in rel or any(c in ('', '.', '..') for c in rel.split('/')):
        raise Refused('invalid_path')
    p = base
    for part in rel.split('/')[:-1]:
        p = p / part
        if kind(p) != 'directory':
            raise Refused('unsafe_entry', rel)
    return base / rel


def check_host(root, unit):
    if os.geteuid() != 0:
        raise Refused('permission_denied')
    for dest in (root, unit.parent):
        for p in reversed([dest, *dest.parents]):
            if kind(p) not in (None, 'directory'):
                raise Refused('unsafe_entry', p.name)
            if p.exists() and (p.stat().st_uid != 0 or p.stat().st_mode & 0o022):
                raise Refused('unsafe_parent', p.name)
    # Include bind mounts, even when they have the same device number.
    mounts = Path('/proc/self/mountinfo').read_text().splitlines()
    if not mounts:
        raise Refused('mount_check_failed')
    for line in mounts:
        mount = Path(re.sub(r'\\([0-7]{3})', lambda m: chr(int(m[1], 8)), line.split()[4]))
        if mount in (root, unit) or root in mount.parents:
            raise Refused('mount_boundary', mount.name)


def rename_new(src, dst):
    # RENAME_NOREPLACE works for an empty destination directory too.
    libc = ctypes.CDLL(None, use_errno=True)
    if not hasattr(libc, 'renameat2'):
        raise Refused('atomic_move_unsupported')
    if libc.renameat2(-100, os.fsencode(src), -100, os.fsencode(dst), 1):
        raise Refused('namespace_occupied')


def sync_dir(p):
    fd = os.open(p, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def atomic(p, data, mode=0o600, expected=None):
    if kind(p) not in (None, 'file'):
        raise Refused('unsafe_entry', p.name)
    with tempfile.NamedTemporaryFile(dir=p.parent, delete=False) as output:
        tmp = Path(output.name)
        try:
            if isinstance(data, Path):
                with data.open('rb') as src:
                    shutil.copyfileobj(src, output)
            else:
                output.write(data.encode() if isinstance(data, str) else json.dumps(data).encode())
            output.flush()
            os.chmod(tmp, mode & 0o777)
            os.fsync(output.fileno())
        except Exception:
            output.close()
            tmp.unlink()
            raise
    try:
        if expected and sha(tmp) != expected:
            raise Refused('transfer_mismatch', p.name)
        os.replace(tmp, p)
        sync_dir(p.parent)
    finally:
        if tmp.exists():
            tmp.unlink()


def sha(p):
    if kind(p) != 'file':
        raise Refused('unsafe_entry', p.name)
    h = hashlib.sha256()
    with p.open('rb') as f:
        for block in iter(lambda: f.read(1024 * 1024), b''):
            h.update(block)
    return h.hexdigest()


def system(action, unit):
    def run(*args):
        return subprocess.run(['systemctl', *args], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              stdin=subprocess.DEVNULL, text=True, timeout=240)
    if action == 'status':
        r = run('show', '--all', '-p', 'Id,LoadState,ActiveState,FragmentPath,UnitFileState,DropInPaths,NeedDaemonReload', unit.name)
        meta = dict(line.split('=', 1) for line in r.stdout.splitlines() if '=' in line)
        if meta.get('Id') != unit.name or meta.get('DropInPaths'):
            raise Refused('unit_identity')
        if meta.get('LoadState') == 'not-found' and meta.get('FragmentPath') == '' and not unit.exists():
            return 'absent', False
        if r.returncode or meta.get('FragmentPath') != str(unit) or meta.get('LoadState') != 'loaded':
            raise Refused('unit_identity')
        state = {'active': 'running', 'inactive': 'stopped', 'failed': 'failed'}.get(meta.get('ActiveState'), 'unknown')
        return state, meta.get('UnitFileState') == 'enabled'
    if action in ('start', 'restart'):
        loaded = run('show', '-p', 'NeedDaemonReload', '--value', unit.name)
        if loaded.returncode or loaded.stdout.strip() != 'no':
            raise Refused('unit_reload_required')
    if action == 'reload':
        result = run('daemon-reload')
    else:
        result = run(action, unit.name)
    if result.returncode:
        raise Refused(action + '_failed')


def logs(unit, identity, lines):
    # A slug can be reused after the old server and its redaction history
    # have been deleted. Filter the journal before taking the requested tail.
    r = subprocess.run(['journalctl', '--no-pager', '--quiet', '-n', str(lines),
                        '_SYSTEMD_UNIT=' + unit.name, 'STACKPIER_WORKLOAD_ID=' + identity['workload_id']],
                       stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL, timeout=20)
    if r.returncode:
        raise Refused('logs_failed')
    return r.stdout[-524288:].decode(errors='replace')


def record(state, name):
    p = state / name
    if not kind(p):
        return None
    try:
        if kind(p) != 'file':
            raise ValueError()
        data = json.loads(p.read_bytes())
        if not isinstance(data, dict):
            raise ValueError()
        return data
    except ValueError:
        raise Refused('record_corrupt', 'state/' + name)


def inventory(project, owned):
    result = []

    def visit(parent):
        for p in sorted(parent.iterdir()):
            rel = p.relative_to(project).as_posix()
            typ = kind(p)
            if not typ:
                raise Refused('content_changed', rel)
            entry = dict(path=rel, type=typ, mode=p.stat().st_mode & 0o777)
            result.append(entry)
            if rel.split('/')[0] not in owned:
                continue
            if typ == 'directory':
                visit(p)
            else:
                entry['sha256'] = sha(p)

    visit(project)
    return result


def check_calendar(expr):
    try:
        result = subprocess.run(['systemd-analyze', 'calendar', '--', expr], stdin=subprocess.DEVNULL,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=15)
    except (OSError, subprocess.TimeoutExpired):
        raise Refused('calendar_unavailable')
    if result.returncode:
        raise Refused('invalid_calendar')


def owned_unit(unit, identity, exists):
    if kind(unit):
        if not exists or kind(unit) != 'file':
            raise Refused('unit_identity', unit.name)
        with unit.open('rb') as f:
            if f.readline(256) != ('# StackPier workload ' + identity['workload_id'] + '\n').encode():
                raise Refused('unit_identity', unit.name)
    status, enabled = system('status', unit)
    if not exists and status != 'absent':
        raise Refused('namespace_occupied', unit.name)
    return status, enabled


def inspect(root, unit, identity):
    check_host(root, unit)
    exists = kind(root) == 'directory'
    state = root / 'state'
    if exists:
        if kind(state) != 'directory' or record(state, 'identity.json') != identity:
            raise Refused('identity_mismatch', 'state/identity.json')
        if kind(root / 'project') != 'directory':
            raise Refused('unsafe_entry', 'project')
    compose = identity['type'] == 'docker_compose'
    status, enabled = ('absent', False) if compose else owned_unit(unit, identity, exists)
    service_state, timer_sha = status, ''
    if identity['type'] == 'systemd_timer':
        timer = unit.with_suffix('.timer')
        check_host(root, timer)
        status, enabled = owned_unit(timer, identity, exists)
        status = {'running': 'enabled', 'stopped': 'disabled'}.get(status, status)
        if timer.exists():
            timer_sha = sha(timer)
    plan = record(state, 'sync-plan.json')
    manifest = record(state, 'version.json')
    release = record(state, 'release.json')
    for data in (plan, manifest, release):
        if data is not None and (data.get('workload_id') != identity['workload_id'] or not data.get('task_id')):
            raise Refused('record_corrupt')
    owned = {e['path'].split('/')[0] for e in (manifest or {}).get('entries', [])}
    owned.update(e['path'].split('/')[0] for e in (plan or {}).get('operations', []))
    env = root / '.env'
    return dict(exists=exists, entries=inventory(root / 'project', owned) if exists else [],
                manifest=manifest, plan=plan, release=release, unit_state=status, enabled=enabled,
                timer_sha=timer_sha, service_state=service_state,
                unit_sha=sha(unit) if not compose and unit.exists() else '', env_sha=sha(env) if kind(env) else '')


def establish(root, identity):
    root.parent.mkdir(parents=True, exist_ok=True, mode=0o755)
    with tempfile.TemporaryDirectory(dir=root.parent) as scratch:
        new = Path(scratch) / 'instance'
        new.mkdir(mode=0o755)
        (new / 'state').mkdir(mode=0o700)
        (new / 'project').mkdir(mode=0o755)
        atomic(new / 'state/identity.json', identity)
        sync_dir(new)
        rename_new(new, root)
        sync_dir(root.parent)


def staged(stage, checksum):
    if not re.fullmatch('[a-f0-9]{64}', checksum) or kind(stage) != 'directory':
        raise Refused('invalid_stage')
    src = stage / checksum
    if sha(src) != checksum:
        raise Refused('transfer_mismatch')
    return src


def matches(project, entries):
    paths = {e['path']: e for e in entries}
    actual = {e['path']: e for e in inventory(project, set(paths)) if e['path'].split('/')[0] in paths}
    return paths.keys() == actual.keys() and all(e['type'] == actual[p]['type'] and
        e.get('sha256') == actual[p].get('sha256') for p, e in paths.items())


def apply_files(q, project, site):
    before = {e['path']: e for e in site['entries']}
    after = {e['path']: e for e in q['Manifest']['entries']}
    extras = set(q.get('ExtraDeletes') or [])
    for op in q['Plan']['operations']:
        rel = op['path']
        optional = op['action'] == 'delete' and rel in extras
        if optional and rel not in before:
            continue
        p = safe_path(project, rel)
        prior = before.get(rel, {})
        if optional and kind(p) is None:
            continue
        if kind(p) != prior.get('type') or kind(p) == 'file' and sha(p) != prior.get('sha256'):
            raise Refused('preview_stale', rel)
        if op['action'] == 'delete':
            if kind(p) == 'directory':
                p.rmdir()
            else:
                p.unlink()
            before.pop(rel)
        elif op['type'] == 'directory':
            p.mkdir(mode=0o755)
        else:
            src = staged(Path(q['Stage']), op['sha256'])
            atomic(p, src, after[rel]['mode'], op['sha256'])
        sync_dir(p.parent)
    if not matches(project, list(after.values())):
        raise Refused('verification_failed')
    for e in reversed(list(after.values())):
        p = safe_path(project, e['path'])
        mode = e['mode'] | (0o111 if e['path'] == q['Executable'] else 0)
        if p.stat().st_mode & 0o777 != mode:
            os.chmod(p, mode)
            sync_dir(p.parent)


def removal_inventory(root, site, full):
    state, project = root / 'state', root / 'project'
    if any(p.name not in ('state', 'project', '.env') for p in root.iterdir()):
        raise Refused('unknown_instance_content')
    if any(p.name not in ('identity.json', 'version.json', 'sync-plan.json', 'release.json') for p in state.iterdir()):
        raise Refused('unknown_state')
    owned = {e['path'].split('/')[0] for e in (site['manifest'] or {}).get('entries', [])}
    owned.update(e['path'].split('/')[0] for e in (site['plan'] or {}).get('operations', []))
    if full:
        owned.update(p.name for p in project.iterdir())
    return inventory(project, owned), owned


def remove_files(root, site, full):
    state, project = root / 'state', root / 'project'
    entries, owned = removal_inventory(root, site, full)
    for entry in reversed(entries):
        if entry['path'].split('/')[0] not in owned:
            continue
        p = safe_path(project, entry['path'])
        if kind(p) == 'directory':
            p.rmdir()
        else:
            p.unlink()
    for p in (root / '.env', state / 'release.json', state / 'sync-plan.json', state / 'version.json'):
        if kind(p):
            p.unlink()
    sync_dir(state)
    sync_dir(project)
    if full:
        project.rmdir()
        (state / 'identity.json').unlink()
        state.rmdir()
        root.rmdir()
    sync_dir(root.parent)


def job_busy(site):
    # Includes activating, deactivating and any indeterminate service state.
    return site['service_state'] not in ('absent', 'stopped', 'failed')


def stop_schedule(timer):
    system('stop', timer)
    system('disable', timer)
    if system('status', timer) != ('stopped', False):
        raise Refused('stop_failed', timer.name)


def pause_schedule(root, unit, ident, before):
    if job_busy(before):
        raise Refused('timer_running')
    timer = unit.with_suffix('.timer')
    if before['unit_state'] == 'absent':
        return before
    try:
        stop_schedule(timer)
        paused = inspect(root, unit, ident)
        if job_busy(paused):
            raise Refused('timer_running')
        if paused['entries'] != before['entries']:
            raise Refused('preview_stale')
        return paused
    except Exception:
        restore_schedule(root, unit, ident, before, before['unit_state'], before['enabled'])
        raise


def restore_schedule(root, unit, ident, before, prior, autostart):
    # Only before the first formal write. Never stop an in-flight job.
    timer = unit.with_suffix('.timer')
    try:
        now = inspect(root, unit, ident)
        if any(now[k] != before[k] for k in ('timer_sha', 'unit_sha', 'env_sha', 'manifest', 'plan', 'release')):
            raise Refused('unit_identity')
        if autostart and not now['enabled']:
            system('enable', timer)
        if prior == 'enabled' and now['unit_state'] != 'enabled':
            system('start', timer)
        restored = inspect(root, unit, ident)
        if (restored['unit_state'], restored['enabled']) != (prior, autostart):
            raise Refused('timer_restore_failed')
    except Exception:
        raise Refused('timer_restore_failed')


def sync_ready(site, timer):
    if timer:
        if job_busy(site):
            raise Refused('timer_running')
        if site['unit_state'] not in ('disabled', 'absent') or site['enabled']:
            raise Refused('timer_active')
    elif site['unit_state'] not in ('stopped', 'absent'):
        raise Refused('unit_running')


def publish_file(path, content, mode, reason):
    try:
        atomic(path, content, mode)
    except OSError:
        raise Refused(reason, path.name)


def publish(q, root, unit, timer, site):
    project = root / 'project'
    sync_ready(site, timer)
    if site['plan'] or not site['manifest'] or not matches(project, site['manifest']['entries']):
        raise Refused('verification_failed')
    publish_file(root / '.env', q['Env'], 0o600, 'env_write_failed')
    publish_file(unit, q['Unit'], 0o644, 'unit_write_failed')
    if timer:
        publish_file(timer, q['Timer'], 0o644, 'timer_write_failed')
    system('reload', unit)
    active = q['Desired'] in ('running', 'enabled')
    target = timer or unit
    if active:
        q['_activation_attempted'] = True
        system('enable', target)
        system('start', target)
    else:
        system('disable', target)
    ready = inspect(root, unit, q['Identity'])
    if ready['unit_state'] != q['Desired'] or ready['enabled'] != active:
        raise Refused('release_unverified')
    for key, field in [('unit_sha', 'Unit'), ('env_sha', 'Env'), ('timer_sha', 'Timer')]:
        if field == 'Timer' and not timer:
            continue
        if ready[key] != hashlib.sha256(q[field].encode()).hexdigest():
            raise Refused('release_unverified')
    publish_file(root / 'state/release.json', q['Release'], 0o600, 'receipt_write_failed')


def timer_failure(q, root, unit):
    # A committed release may have lost its reply. Do not replay or reverse
    # that publication. Only disable a verified matching timer on failure.
    try:
        site = inspect(root, unit, q['Identity'])
        if site['release'] == q['Release']:
            return 'unconfirmed'
        if site['unit_state'] in ('disabled', 'absent') and not site['enabled']:
            return 'disabled'
        if not q.get('_activation_attempted') or site['timer_sha'] != hashlib.sha256(q['Timer'].encode()).hexdigest():
            return 'unconfirmed'
        stop_schedule(unit.with_suffix('.timer'))
        now = inspect(root, unit, q['Identity'])
        if now['unit_state'] == 'disabled' and not now['enabled']:
            return 'disabled'
    except Exception:
        pass
    return 'unconfirmed'


def stage_owned(stage, marker):
    return (stage.stat().st_uid == marker.stat().st_uid == os.geteuid()
            and stat.S_IMODE(stage.stat().st_mode) == 0o700)


def check_stage(stage, owner, discard):
    if not re.fullmatch(r'stackpier-stage-[0-9a-f-]+', stage.name) or not re.fullmatch('[0-9a-f]{32}', owner):
        raise Refused('invalid_stage')
    if kind(stage) is None:
        return
    marker = stage / ('.owner-' + owner)
    if kind(stage) != 'directory' or kind(marker) != 'file' or marker.stat().st_size or not stage_owned(stage, marker):
        raise Refused('invalid_stage')
    files = [p for p in stage.iterdir() if p != marker]
    if any(not re.fullmatch('[0-9a-f]{64}', p.name) or kind(p) != 'file' for p in files):
        raise Refused('invalid_stage')
    if not discard:
        return
    for p in files:
        p.unlink()
    marker.unlink()
    stage.rmdir()


def perform(q, root, unit):
    action, ident = q['Op'], q['Identity']
    if action in ('check_stage', 'discard_stage'):
        check_stage(Path(q['Stage']), q['StageOwner'], action == 'discard_stage')
        return {}
    state, project = root / 'state', root / 'project'
    site = inspect(root, unit, ident)
    compose = ident['type'] == 'docker_compose'
    if compose:
        site = compose_view(q, root, site)
    timer = unit.with_suffix('.timer') if ident['type'] == 'systemd_timer' else None
    if action == 'inspect':
        if timer and q.get('Calendars'):
            if job_busy(site):
                raise Refused('timer_running')
            for expr in q['Calendars']:
                check_calendar(expr)
        return site
    if action == 'verify':
        for h in q['Hashes'] or []:
            staged(Path(q['Stage']), h)
        return site
    if action == 'logs' and compose:
        return compose_control(q, root, unit, site)
    if action == 'logs':
        if not site['exists'] or not site['unit_sha']:
            raise Refused('unit_identity')
        return {'logs': logs(unit, ident, q['Lines']), 'unit_sha': site['unit_sha'], 'timer_sha': site['timer_sha']}
    expected = q.get('Expected')
    if not expected or any(expected.get(k) != site[k] for k in
                           ('exists', 'manifest', 'plan', 'release', 'unit_sha', 'timer_sha', 'env_sha')):
        raise Refused('preview_stale')
    if action == 'migrate_identity':
        if (not site['exists'] or 'template_name' not in ident or 'template_id' in ident
                or not q.get('NewTemplateID') or record(state, 'identity.json') != ident):
            raise Refused('identity_mismatch', 'state/identity.json')
        new = dict(ident, template_id=q['NewTemplateID'])
        del new['template_name']
        atomic(state / 'identity.json', new)
        result = inspect(root, unit, new)
        return compose_view(q, root, result) if compose else result
    if action == 'precheck':
        if timer and job_busy(site):
            raise Refused('timer_running')
        removal_inventory(root, site, q['Mode'] == 'full')
        return site
    try:
        if action in ('pause', 'sync', 'publish', 'start', 'restart', 'trigger', 'establish') and site['entries'] != expected['entries']:
            previous = {e['path']: e for e in expected['entries']}
            actual = {e['path']: e for e in site['entries']}
            extras = set(q.get('ExtraDeletes') or []) if action in ('pause', 'sync') else set()
            changed = sorted(p for p in previous.keys() | actual.keys()
                             if previous.get(p) != actual.get(p) and (p in actual or p not in extras))
            if changed:
                raise Refused('preview_stale', changed[0])
        if action == 'sync':
            if compose:
                if q['Plan']['operations'] and running(site):
                    raise Refused('unit_running')
            else:
                sync_ready(site, timer)
    except Refused:
        # The unit and deployment records still match the pause receipt.
        # Subsequent steps and recovery never include a resume request.
        if action == 'sync' and not site['plan']:
            prior = q['ResumeState']
            if timer and prior in ('enabled', 'disabled'):
                restore_schedule(root, unit, ident, site, prior, q['ResumeEnabled'])
            elif not timer and prior == 'running' and site['unit_state'] == 'stopped':
                if compose:
                    compose_control(dict(q, Op='start'), root, unit, site)
                else:
                    system('start', unit)
        raise
    if compose and action == 'images':
        return compose_control(q, root, unit, site)
    if action == 'establish':
        if site['exists']:
            raise Refused('namespace_occupied')
        establish(root, ident)
        return inspect(root, unit, ident)
    if not site['exists']:
        raise Refused('identity_mismatch')
    if compose and action not in ('sync', 'settle'):
        return compose_control(q, root, unit, site)
    if action == 'pause':
        if timer:
            return pause_schedule(root, unit, ident, site)
        if site['unit_state'] not in ('stopped', 'absent'):
            system('stop', unit)
        site = inspect(root, unit, ident)
        if site['unit_state'] not in ('stopped', 'absent'):
            raise Refused('stop_failed')
        return site
    if action == 'settle':
        if not compose:
            sync_ready(site, timer)
        if (not site['plan'] or not site['manifest'] or site['plan']['task_id'] != site['manifest']['task_id']
                or not matches(project, site['manifest']['entries'])):
            raise Refused('sync_unverified')
        (state / 'sync-plan.json').unlink()
        sync_dir(state)
    elif action == 'sync':
        atomic(state / 'sync-plan.json', q['Plan'])
        apply_files(q, project, site)
        atomic(state / 'version.json', q['Manifest'])
        (state / 'sync-plan.json').unlink()
        sync_dir(state)
    elif action == 'publish':
        publish(q, root, unit, timer, site)
    elif timer and action in ('start', 'stop', 'trigger'):
        if site['unit_state'] == 'absent':
            raise Refused('unit_missing')
        if action == 'trigger':
            if job_busy(site):
                raise Refused('timer_running')
            system('start', unit)
        elif action == 'start':
            system('enable', timer)
            system('start', timer)
        else:
            stop_schedule(timer)
    elif not timer and action in ('start', 'stop', 'restart'):
        if site['unit_state'] == 'absent':
            raise Refused('unit_missing')
        if action != 'stop' and q['Executable']:
            executable = safe_path(project, q['Executable'])
            if kind(executable) != 'file' or not os.access(executable, os.X_OK):
                raise Refused('release_unverified', q['Executable'])
        system(action, unit)
    elif action == 'remove':
        removal_inventory(root, site, q['Mode'] == 'full')
        if timer and site['timer_sha']:
            stop_schedule(timer)
        if site['unit_sha']:
            system('stop', unit)
            if not timer:
                system('disable', unit)
        stopped = inspect(root, unit, ident)
        if (stopped['service_state'] not in ('stopped', 'absent') or stopped['enabled']
                or timer and stopped['unit_state'] not in ('disabled', 'absent')
                or any(stopped[k] != site[k] for k in ('unit_sha', 'timer_sha', 'env_sha'))):
            raise Refused('stop_failed')
        if site['timer_sha']:
            timer.unlink()
        if site['unit_sha']:
            unit.unlink()
        if site['timer_sha'] or site['unit_sha']:
            sync_dir(unit.parent)
            system('reload', unit)
        current = inspect(root, unit, ident)
        if current['unit_state'] != 'absent' or current['service_state'] != 'absent' or any(current[k] != site[k] for k in ('manifest', 'plan', 'release')):
            raise Refused('identity_mismatch')
        remove_files(root, current, q['Mode'] == 'full')
    else:
        raise Refused('unsupported_operation')
    return inspect(root, unit, ident)


def reply(q, root, unit):
    try:
        return perform(q, root, unit)
    except Refused as exc:
        result = {'error': exc.reason, 'path': exc.path, 'service': exc.service}
    except PermissionError:
        result = {'error': 'permission_denied'}
    except Exception:
        result = {'error': 'remote_verification_failed'}
    if q['Identity']['type'] == 'docker_compose':
        return result
    if q['Op'] == 'publish' and q['Identity']['type'] == 'systemd_timer':
        result['timer_shutdown'] = timer_failure(q, root, unit)
    if q['Op'] in ('publish', 'trigger') and result['error'] != 'timer_running':
        try:
            current = inspect(root, unit, q['Identity'])
            prior = q['Expected']['unit_sha']
            intended = hashlib.sha256(q['Unit'].encode()).hexdigest() if q['Unit'] else ''
            if current['unit_sha'] and current['unit_sha'] in (prior, intended):
                result['logs'] = logs(unit, q['Identity'], 50)
        except Exception:
            pass
    return result


if __name__ == '__main__':
    os.environ.clear()
    os.environ.update(PATH='/usr/sbin:/usr/bin:/sbin:/bin', LC_ALL='C')
    request = json.loads(sys.stdin.buffer.readline())
    slug = request['Identity']['slug']
    directory = Path(request['Dir'])
    if not re.fullmatch('[a-z0-9][a-z0-9-]{0,47}', slug) or directory.name != slug or directory.parent.name != 'workloads':
        raise SystemExit(1)
    print(json.dumps(reply(request, directory, Path('/etc/systemd/system') / ('stackpier-' + slug + '.service'))))
