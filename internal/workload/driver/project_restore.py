# Executed with project_remote.py in the same one-shot, root-owned process.
# v2 restore receipt guard only: upload, restore.sh execution, and safe
# extraction are executed by the control plane in pure Go (driver/restore.go).


def restore_check(ok, reason='result_unknown'):
    if not ok:
        raise Refused(reason)


def restore_receipt(q, root):
    entry = record(root / 'state', 'restore.json')
    if entry:
        restore_check(entry.get('identity') == q['Identity'] and
                      (not q.get('RestoreID') or entry.get('id') == q.get('RestoreID')) and
                      (not q.get('RestoreBackupID') or entry.get('backup_id') == q.get('RestoreBackupID')),
                      'identity_mismatch')
    return entry


def restore_before_publish(q, root, site, receipt):
    release = q.get('Release')
    restore_check(receipt and release and receipt.get('phase') == 'restored' and
                  receipt.get('task_id') == release['task_id'] and
                  receipt.get('version') == release['version'] and
                  receipt.get('revision') == release['config_revision'] and
                  not site['release'] and not site['plan'])
    receipt['phase'] = 'publish_intent'
    atomic(root / 'state/restore.json', receipt)


def restore_finish(root, receipt, stopped):
    receipt.update(phase='consumed', awaiting_start=bool(stopped))
    atomic(root / 'state/restore.json', receipt)
    return receipt


def perform(q, root, unit):
    op = q['Op']
    if op in ('check_stage', 'discard_stage', 'establish', 'logs', 'verify', 'images'):
        return project_action(q, root, unit)
    if op not in ('inspect', 'restore_status', 'restore_reconcile',
                  'remove', 'down', 'precheck', 'publish', 'start', 'restart', 'trigger'):
        return project_action(q, root, unit)
    check_host(root, unit)
    if kind(root) is None:
        return project_action(q, root, unit)
    restore_check(kind(root / 'state') == 'directory' and record(root / 'state', 'identity.json') == q['Identity'],
                  'identity_mismatch')
    receipt = restore_receipt(q, root)
    if op in ('restore_status', 'restore_reconcile'):
        inspect_req = dict(q, Op='inspect', Calendars=[])
        site = project_action(inspect_req, root, unit)
        if op == 'restore_reconcile' and receipt and receipt.get('phase') == 'publish_intent':
            release = site.get('release')
            if (release and release['task_id'] == receipt['task_id'] and
                    release['version'] == receipt['version'] and
                    release['config_revision'] == receipt['revision'] and
                    site['unit_state'] in ('stopped', 'running', 'enabled', 'disabled')):
                receipt = restore_finish(root, receipt, site['unit_state'] in ('stopped', 'disabled'))
        site['restore'] = receipt
        return site
    if op in ('start', 'restart', 'trigger', 'publish'):
        if q.get('RestoreID') and op == 'publish' and not receipt:
            raise Refused('result_unknown')
        if receipt and receipt.get('phase') != 'consumed':
            restore_check(op == 'publish' and q.get('Restore'))
            site = project_action(dict(q, Op='inspect'), root, unit)
            restore_before_publish(q, root, site, receipt)
    result = project_action(q, root, unit)
    if receipt and op in ('start', 'restart', 'trigger', 'publish'):
        if receipt.get('phase') == 'publish_intent' or receipt.get('awaiting_start'):
            receipt = restore_finish(root, receipt, q.get('Desired') in ('stopped', 'disabled'))
    if op not in ('remove', 'down') or result.get('exists'):
        result['restore'] = receipt
    return result
