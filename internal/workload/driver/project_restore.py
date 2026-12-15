# Executed with project_remote.py in the same one-shot, root-owned process.
import time


def restore_check(ok, reason='result_unknown'):
    if not ok:
        raise Refused(reason)


def restore_identity(p, typ):
    restore_check(kind(p) == typ, 'unsafe_target')
    st = p.lstat()
    return [st.st_dev, st.st_ino]


def restore_owner(owner):
    import pwd
    account = pwd.getpwnam(owner)
    return account.pw_uid, account.pw_gid


def restore_receipt(q, root):
    entry = record(root / 'state', 'restore.json')
    if entry:
        restore_check(entry.get('identity') == q['Identity'] and entry.get('id') == q.get('RestoreID')
                      and entry.get('backup_id') == q.get('RestoreBackupID'), 'identity_mismatch')
    return entry


def restore_paths(entries):
    index = {}
    for entry in entries:
        name = entry['path']
        restore_check(name and '\\' not in name and len(name.split('/')) <= 64 and
                      all(s not in ('', '.', '..') for s in name.split('/')) and
                      not re.search(r'[\x00-\x1f\x7f-\x9f]', name), 'unsafe_target')
        restore_check(name not in index and entry['type'] in ('file', 'directory'))
        index[name] = entry
    for key in list(index):
        for parent in Path(key).parents:
            name = parent.as_posix()
            if name != '.':
                restore_check(index.setdefault(name, dict(type='directory'))['type'] == 'directory')
    return index


def verify_restored(base, receipt, entries):
    restore_check(restore_identity(base, 'directory') == receipt['directory_id'])
    actual = inventory(base, set(entries))
    restore_check(len(actual) == len(entries))
    for item in actual:
        expected = entries.get(item['path'])
        restore_check(expected and expected['type'] == item['type'] and
                      (item['type'] == 'directory' or expected['sha256'] == item['sha256']))
    if receipt['format_id'] == 'mysql-full-sql':
        sql = base / 'all_databases.sql'
        restore_check(restore_identity(sql, 'file') == receipt['sql_id'] and sha(sql) == receipt['sql_sha'])


def restore_write(q, root, site):
    spec = q['Restore']
    project = root / 'project'
    state = root / 'state'
    name = spec['target']
    restore_check(name not in ('', '.', '..') and '/' not in name and '\\' not in name and
                  re.fullmatch('[0-9a-f-]{36}', spec['id']), 'unsafe_target')
    mysql = spec['format_id'] == 'mysql-full-sql'
    restore_check(site['unit_state'] == 'absent' and not site['release'] and not site['plan'] and
                  site['manifest']['version'] == spec['version'] and
                  all(e['path'].split('/')[0] != name for e in site['manifest']['entries']))
    if mysql:
        restore_check(name == 'sql' and not kind(project / 'data'), 'unsafe_target')
    target, stage = project / name, state / ('restore-' + spec['id'])
    keys = ('id', 'backup_id', 'version', 'revision', 'manifest_digest', 'target', 'format_id', 'mode')
    expected = {k: spec[k] for k in keys}
    expected['identity'] = q['Identity']
    receipt = record(state, 'restore.json')
    if receipt:
        restore_check(all(receipt.get(k) == v for k, v in expected.items()) and
                      receipt['phase'] in ('write_intent', 'written'))
    else:
        restore_check(not kind(target) and not kind(stage), 'unsafe_target')
    if spec['mode'] == 'application_managed':
        restore_check(not mysql and not kind(target) and not spec['entries'])
        receipt = dict(expected, phase='written', task_id=spec['task_id'])
        atomic(state / 'restore.json', receipt)
        return receipt
    restore_check(spec['mode'] == 'copy_before_start' and spec['entries'])
    entries = restore_paths(spec['entries'])
    if mysql:
        restore_check(set(entries) == {'all_databases.sql'} and entries['all_databases.sql']['size'] > 0)
    if not receipt:
        uid, gid = restore_owner(spec['owner'])
        mode = spec['permissions'] & 0o775
        total = sum(item.get('size', 0) for item in entries.values())
        restore_check(shutil.disk_usage(root).free >= total, 'insufficient_space')
        stage.mkdir(mode=0o700)
        try:
            for key in sorted(entries):
                item = entries[key]
                dest = safe_path(stage, key)
                if item['type'] == 'directory':
                    dest.mkdir(mode=0o700)
                else:
                    source = staged(Path(q['Stage']), item['sha256'])
                    restore_check(source.stat().st_size == item['size'], 'transfer_mismatch')
                    atomic(dest, source, mode & 0o666, item['sha256'])
                    os.chown(dest, uid, gid, follow_symlinks=False)
            for key in reversed(sorted(entries)):
                if entries[key]['type'] == 'directory':
                    dest = safe_path(stage, key)
                    os.chown(dest, uid, gid, follow_symlinks=False)
                    os.chmod(dest, mode)
                    sync_dir(dest)
            os.chown(stage, uid, gid, follow_symlinks=False)
            os.chmod(stage, mode)
            sync_dir(stage)
            receipt = dict(expected, task_id=spec['task_id'], phase='write_intent',
                           directory_id=restore_identity(stage, 'directory'))
            if mysql:
                receipt.update(sql_id=restore_identity(stage / 'all_databases.sql', 'file'),
                               sql_sha=entries['all_databases.sql']['sha256'])
            verify_restored(stage, receipt, entries)
            atomic(state / 'restore.json', receipt)
        except Exception:
            if not kind(state / 'restore.json'):
                shutil.rmtree(stage)
            raise
    if kind(stage):
        restore_check(not kind(target) and receipt['phase'] == 'write_intent')
        verify_restored(stage, receipt, entries)
        rename_new(stage, target)
        sync_dir(project)
        sync_dir(state)
    verify_restored(target, receipt, entries)
    receipt.update(task_id=spec['task_id'], phase='written')
    atomic(state / 'restore.json', receipt)
    return receipt


def restore_clean(root, receipt, remove):
    restore_check(receipt and receipt['phase'] == 'consumed' and receipt['format_id'] == 'mysql-full-sql' and
                  receipt['target'] == 'sql' and not receipt.get('cleaned') and not receipt.get('awaiting_start'))
    project = root / 'project'
    target = project / 'sql'
    sql = target / 'all_databases.sql'
    restore_check(restore_identity(target, 'directory') == receipt['directory_id'] and
                  restore_identity(sql, 'file') == receipt['sql_id'] and sha(sql) == receipt['sql_sha'] and
                  restore_identity(project / 'data', 'directory') == receipt.get('data_id') and
                  kind(project / 'data/mysql') == 'directory')
    if remove:
        restore_check(restore_identity(sql, 'file') == receipt['sql_id'])
        sql.unlink()
        sync_dir(target)
        receipt['cleaned'] = True
        atomic(root / 'state/restore.json', receipt)
    return receipt


def restore_start_guard(root, receipt, starting):
    if receipt.get('format_id') != 'mysql-full-sql':
        return
    data = root / 'project/data'
    restore_check(restore_identity(data, 'directory') == receipt.get('data_id'), 'unsafe_target')
    if not receipt.get('awaiting_start'):
        restore_check(kind(data / 'mysql') == 'directory', 'unsafe_target')
        return
    target = root / 'project/sql'
    sql = target / 'all_databases.sql'
    restore_check(not any(data.iterdir()) and not receipt.get('start_intent') and
                  restore_identity(target, 'directory') == receipt['directory_id'] and
                  restore_identity(sql, 'file') == receipt['sql_id'] and sha(sql) == receipt['sql_sha'])
    if starting:
        receipt['start_intent'] = True
        atomic(root / 'state/restore.json', receipt)


def restore_finish(root, receipt, stopped, deadline=0):
    if receipt.get('format_id') == 'mysql-full-sql':
        data = root / 'project/data'
        data_id = restore_identity(data, 'directory')
        restore_check(receipt.get('data_id', data_id) == data_id, 'unsafe_target')
        if not stopped:
            # Compose may report a container without a healthcheck as running
            # before the entrypoint creates the MySQL system directory.
            while kind(data / 'mysql') is None:
                remaining = deadline - time.monotonic()
                restore_check(remaining > 0, 'mysql_initialization_unverified')
                time.sleep(min(0.2, remaining))
            restore_check(restore_identity(data, 'directory') == data_id and
                          kind(data / 'mysql') == 'directory', 'unsafe_target')
        receipt['data_id'] = data_id
    receipt.update(phase='consumed', awaiting_start=stopped)
    receipt.pop('start_intent', None)
    atomic(root / 'state/restore.json', receipt)
    return receipt


def restore_before_publish(q, root, site, receipt):
    release = q['Release']
    restore_check(receipt and receipt['phase'] == 'written' and receipt['task_id'] == release['task_id'] and
                  receipt['version'] == release['version'] and receipt['revision'] == release['config_revision'] and
                  not site['release'] and not site['plan'])
    if receipt['mode'] == 'copy_before_start':
        verify_restored(root / 'project' / receipt['target'], receipt, restore_paths(q['Restore']['entries']))
    if receipt['format_id'] == 'mysql-full-sql':
        restore_check(not kind(root / 'project/data'), 'unsafe_target')
    receipt['phase'] = 'publish_intent'
    atomic(root / 'state/restore.json', receipt)


def perform(q, root, unit):
    op = q['Op']
    if op in ('check_stage', 'discard_stage', 'establish', 'logs', 'verify', 'images'):
        return project_action(q, root, unit)
    # Check the service, root and ownership before looking at the receipt.
    if op not in ('inspect', 'restore_write', 'restore_status', 'restore_cleanup', 'restore_cleanup_preview',
                  'restore_reconcile', 'remove', 'down', 'precheck', 'publish', 'start', 'restart', 'trigger'):
        return project_action(q, root, unit)
    check_host(root, unit)
    if kind(root) is None:
        return project_action(q, root, unit)
    restore_check(kind(root / 'state') == 'directory' and record(root / 'state', 'identity.json') == q['Identity'],
                  'identity_mismatch')
    receipt = restore_receipt(q, root)
    if op in ('restore_write', 'restore_status', 'restore_cleanup', 'restore_cleanup_preview', 'restore_reconcile'):
        inspect_req = dict(q, Op='inspect', Calendars=[])
        site = project_action(inspect_req, root, unit)
        if op == 'restore_write':
            receipt = restore_write(q, root, site)
            site = project_action(inspect_req, root, unit)
        elif op in ('restore_cleanup', 'restore_cleanup_preview'):
            restore_check(receipt == q.get('ExpectedRestore'))
            if op == 'restore_cleanup':
                expected = q.get('Expected')
                restore_check(expected and all(expected.get(k) == site.get(k) for k in
                              ('exists', 'manifest', 'plan', 'release', 'unit_sha', 'timer_sha', 'env_sha')),
                              'preview_stale')
                proof = (site.get('compose') or {}).get('Proof') or {}
                previous = (expected.get('compose') or {}).get('Proof') or {}
                restore_check(proof.get('IDs') and proof.get('MountSHA') and all(
                    proof[k] == previous.get(k) for k in ('IDs', 'MountSHA')), 'preview_stale')
            receipt = restore_clean(root, receipt, op == 'restore_cleanup')
        elif op == 'restore_reconcile' and not receipt:
            restore_check(q.get('RestoreID') and not kind(root / 'state' / ('restore-' + q['RestoreID'])))
        elif op == 'restore_reconcile' and receipt and receipt['phase'] == 'publish_intent':
            release = site['release']
            restore_check(release and release['task_id'] == receipt['task_id'] and
                          release['version'] == receipt['version'] and release['config_revision'] == receipt['revision'] and
                          site['unit_state'] in ('stopped', 'running', 'enabled', 'disabled'))
            receipt = restore_finish(root, receipt, site['unit_state'] in ('stopped', 'disabled'))
        elif op == 'restore_reconcile' and receipt and receipt['phase'] == 'consumed' and receipt.get('awaiting_start'):
            if receipt.get('start_intent') and site['unit_state'] == 'running' and site['release']:
                receipt = restore_finish(root, receipt, False)
        site['restore'] = receipt
        return site
    if op in ('start', 'restart', 'trigger', 'publish'):
        if q.get('RestoreID') and not receipt:
            raise Refused('result_unknown')
        if receipt and receipt['phase'] == 'consumed':
            restore_start_guard(root, receipt, q.get('Desired') not in ('stopped', 'disabled'))
        elif receipt:
            restore_check(op == 'publish' and q.get('Restore'))
            site = project_action(dict(q, Op='inspect'), root, unit)
            restore_before_publish(q, root, site, receipt)
    deadline = time.monotonic() + (q.get('Compose') or {}).get('Wait', 0)
    result = project_action(q, root, unit)
    if receipt and op in ('start', 'restart', 'trigger', 'publish'):
        if receipt['phase'] == 'publish_intent' or receipt.get('awaiting_start'):
            receipt = restore_finish(root, receipt, q.get('Desired') in ('stopped', 'disabled'), deadline)
    if op not in ('remove', 'down') or result.get('exists'):
        result['restore'] = receipt
    return result
