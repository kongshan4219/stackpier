"""Run only inside the fresh, network-isolated nspawn guest from web/test/install-check.md."""
import grp
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import re
import socket
import sqlite3
import ssl
import stat
import subprocess
import sys
import threading
import time
import uuid


root = Path('/opt/stackpier-server')
asset = 'stackpier-linux-amd64'
url = '/api/v1/system/update'
work = Path('/root/bb')
units = ('stackpier.service', 'stackpier-update.socket', 'stackpier-update@.service')


def check_guest():
    if (sys.argv[1:] != ['--disposable-guest'] or not __debug__ or os.geteuid()
            or Path.cwd() != work or not socket.gethostname().startswith('spbb-')
            or subprocess.check_output(['systemd-detect-virt', '--container'], text=True).strip() != 'systemd-nspawn'
            or os.listdir('/sys/class/net') != ['lo'] or Path('/run/docker.sock').exists()
            or root.exists() or root.is_symlink() or Path('/etc/ssl/certs/ca-certificates.crt').exists()):
        sys.exit('Requires a new, disposable spbb nspawn guest with loopback only')


class GitHub(http.server.BaseHTTPRequestHandler):
    tag = 'v0.7.1'
    bad_checksum = False
    fault = None

    def do_GET(self):
        assert 'Authorization' not in self.headers
        if self.path == '/repos/kongshan4219/stackpier/releases/latest':
            body = json.dumps(dict(tag_name=self.tag, draft=False, prerelease=False,
                                   published_at='2026-12-01T00:00:00Z', body='Release notes',
                                   assets=[dict(name=n) for n in (asset, 'SHA256SUMS', 'install.sh')])).encode()
        else:
            prefix = '/kongshan4219/stackpier/releases/download/' + self.tag + '/'
            assert self.path in (prefix + asset, prefix + 'SHA256SUMS', prefix + 'install.sh')
            body = (work / asset).read_bytes()
            script = re.sub(r"^release_version='[^']*'$", "release_version='" + self.tag + "'",
                            (work / 'install.sh').read_text(), flags=re.M)
            script = script.replace('Description=StackPier', 'Description=' + self.tag + ' StackPier')
            # Only a newly launched copy of the target script can write this receipt.
            script = script.replace('install_stackpier() {', '''install_stackpier() {
if [[ $1 == --apply-update ]]; then
    test "$EUID" = 0
    test -f /opt/stackpier-server/.pending-upgrade
    test "$(readlink /proc/$PPID/exe)" = /opt/stackpier-server/stackpier-update
    echo "''' + self.tag + '''" >> /root/bb/script-runs
fi''')
            if self.fault == 'script':
                script = script.replace('        return\n', '        exit 17\n', 1)
            if self.fault == 'partial':
                script = script.replace('        write_units\n', '        write_units\n        rm stackpier-update.socket\n')
            if self.fault == 'worker':
                script = script.replace(' --serve-update\n', ' --unknown-action\n')
            if self.fault == 'service':
                script = script.replace('ExecStart=/opt/stackpier-server/stackpier\n', '')
            if self.fault == 'socket':
                script = script.replace('ListenStream=/opt/stackpier-server/update.sock\n', '')
            script = script.encode()
            if self.tag == 'v0.7.2':
                body += b'\nupdate fixture\n'
            if self.tag == 'v0.7.3':
                body = (b'#!/bin/sh\nif [ "$1" = "--probe-updater" ] && [ "$(id -u)" != 0 ]; then\n'
                        b'  echo stackpier-update/1; exit 0\nfi\necho changed > data/marker\nexit 1\n')
            if self.path.endswith('SHA256SUMS'):
                digest = '0' * 64 if self.bad_checksum else hashlib.sha256(script).hexdigest()
                body = (hashlib.sha256(body).hexdigest() + '  ' + asset + '\n' + digest + ' *install.sh\n').encode()
            elif self.path.endswith('install.sh'):
                body = script
            else:
                time.sleep(1)  # Keep the service available for a concurrent POST.
        self.send_response(200)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def start_fixture():
    # All changes, including the test CA and DNS entries, die with this guest.
    cert = Path('/etc/ssl/certs/ca-certificates.crt')
    cert.parent.mkdir(parents=True, exist_ok=True)
    with open('/etc/hosts', 'a') as hosts:
        hosts.write('\n127.0.0.1 github.com api.github.com\n')
    Path('openssl.cnf').write_text('''[req]
distinguished_name=dn
prompt=no
x509_extensions=extensions
[dn]
CN=StackPier guest
[extensions]
basicConstraints=critical,CA:TRUE
subjectAltName=DNS:github.com,DNS:api.github.com
''')
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                    '-keyout', 'key.pem', '-out', str(cert), '-config', 'openssl.cnf'], check=True,
                   stderr=subprocess.PIPE)
    cert.chmod(0o644)
    # The guest has a private /usr and /etc. Enable only its throwaway CA.
    ca = Path('/usr/share/ca-certificates/mozilla/StackPier_Guest.crt')
    ca.parent.mkdir(parents=True, exist_ok=True)
    ca.write_bytes(cert.read_bytes())
    ca.chmod(0o644)
    Path('/etc/ca-certificates.conf').write_text('mozilla/' + ca.name + '\n')
    Path('/etc/ca-certificates.conf').chmod(0o644)
    Path('leaf.cnf').write_text('basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\n'
                                'subjectAltName=DNS:guest.example.org\n')
    subprocess.run(['openssl', 'req', '-new', '-newkey', 'rsa:2048', '-nodes', '-config', 'openssl.cnf',
                    '-subj', '/CN=guest.example.org', '-keyout', 'leaf.key', '-out', 'leaf.csr'],
                   check=True, stderr=subprocess.PIPE)
    subprocess.run(['openssl', 'x509', '-req', '-in', 'leaf.csr', '-CA', str(cert), '-CAkey', 'key.pem',
                    '-set_serial', '2', '-days', '1', '-extfile', 'leaf.cnf', '-out', 'leaf.crt'],
                   check=True, stderr=subprocess.PIPE)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(str(cert), 'key.pem')
    server = http.server.ThreadingHTTPServer(('127.0.0.1', 443), GitHub)
    server.socket = ctx.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()


class MigrationPending(Exception):
    pass


def request(path=url, status=200, post=False, auth=True, method="GET", version=None, timeout=15, data=None):
    cfg = json.loads((root / 'config.json').read_text())
    client = http.client.HTTPConnection(cfg['listen_addr'], timeout=timeout)
    headers = {'Authorization': 'Bearer ' + cfg['master_key']} if auth else {}
    if post or version or data is not None:
        method = "POST"
        headers['Content-Type'] = 'application/json'
    if data is not None:
        headers['Idempotency-Key'] = str(uuid.uuid4())
    try:
        body = json.dumps(data if data is not None else {'version': version or GitHub.tag}) if method == 'POST' else None
        client.request(method, path, body, headers)
        response = client.getresponse()
        body = response.read()
        if (method == "GET" and path == url and status == 200 and response.status == 503
                and body == "项目模板正在迁移，请稍后重试\n".encode()):
            raise MigrationPending()
        assert response.status == status, (path, response.status, status, body[:300])
        return json.loads(body)['data'] if status < 300 and path != '/' else body
    finally:
        client.close()


def import_certificate():
    endpoint = '/api/v1/certificates/import'
    data = dict(name='guest', fullchain_pem=Path('leaf.crt').read_text(), private_key_pem=Path('leaf.key').read_text())
    preview = request(endpoint + '/preview', data=data)
    assert not preview['blockers']
    receipt = request(endpoint, status=202, data=dict(data, confirm_token=preview['confirm_token']))
    for _ in range(100):
        run = request('/api/v1/certificate-runs/' + receipt['run_id'])
        if run['status'] == 'succeeded':
            return receipt['resource_id']
        assert run['status'] in ('pending', 'running'), run['status']
        time.sleep(.1)
    raise TimeoutError('Guest certificate publication timed out')


def check_certificate():
    detail = request('/api/v1/certificates/' + certificate_id)
    assert detail['directory_state'] == 'consistent'
    current = root / 'data/cert/guest.example.org'
    assert (current / 'fullchain.pem').read_bytes() == Path('leaf.crt').read_bytes()
    for file, mode in [(current, 0o700), (current / 'privkey.pem', 0o600), (root / 'data/.certificate.key', 0o600),
                       *((current / name, 0o644) for name in ('cert.pem', 'chain.pem', 'fullchain.pem'))]:
        assert file.owner() == file.group() == 'stackpier' and not file.is_symlink()
        assert stat.S_IMODE(file.stat().st_mode) == mode
    print('Verified guest certificate', current.stat().st_ino, detail['current_version']['fingerprint_sha256'][:16])


def settled_update(op):
    # The restored service observes marker removal on the next 100 ms tick.
    assert op['status'] in ('succeeded', 'rolled_back', 'failed'), op
    deadline = time.monotonic() + 2
    while True:
        assert not (root / '.pending-upgrade').exists()
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError('Project template migration did not finish after update')
        try:
            return request(timeout=remaining)
        except MigrationPending:
            time.sleep(min(.1, remaining))


def exercise(target, expected, version, template='template'):
    GitHub.tag = target
    receipt = work / 'script-runs'
    initial = receipt.read_text() if receipt.exists() else ''
    release = request(url + '/latest')
    assert release['version'] == target and release['newer'] and release['installable']
    assert release['notes'] == 'Release notes'
    assert request(status=202, post=True)['status'] == 'downloading'
    request(status=409, post=True)
    previous = None
    for _ in range(180):
        op = json.loads((root / 'update-status.json').read_text())
        if op['status'] != previous:
            previous = op['status']
            print(target, previous, flush=True)
        if previous in ('failed', 'succeeded', 'rolled_back', 'recovery_required'):
            break
        time.sleep(.5)
    assert previous == expected, op
    if expected == 'failed':
        assert not receipt.exists() or receipt.read_text() == initial
    else:
        assert receipt.read_text() == initial + target + '\n'
    if expected != 'failed':
        backup = Path(op['backup'])
        assert (backup / 'templates/artifacts/.fixture').read_text() == template
        assert not (backup / 'data/artifacts').exists()
        assert not (backup / 'workload-backups').exists()
        assert not (backup / 'data/.stackpier-backup-used').exists()
        assert (backup / 'data/marker').read_text() == 'old'
        assert (backup / 'VERSION').read_text().strip() == op['previous_version']
        assert (backup / 'config.json').read_bytes() == config
    assert (root / 'data/marker').read_text() == 'old'
    assert (root / 'data/artifacts/.fixture').read_text() == template
    assert (root / 'config.json').read_bytes() == config
    local = settled_update(op)
    assert local['current_version'] == version and local['operation']['status'] == expected, local
    assert local['self_update'] and local['enabled']
    assert b'StackPier' in request('/')
    assert request('/api/v1/workloads') == workloads
    check_certificate()


def exercise_backups():
    endpoint = url + '/backups'
    request(endpoint, auth=False, status=401)
    old = next((root/'backups').glob('backup-v0.7.1-*'))
    digest = old/'platform.sha256'
    original = digest.read_bytes()
    digest.write_text('0'*64)
    damaged = next(b for b in request(endpoint) if b['version'] == 'v0.7.1')
    assert not damaged['can_restore'], damaged
    request(endpoint + '/' + damaged['id'] + '/restore', version='v0.7.1', status=409)
    digest.unlink()
    missing = next(b for b in request(endpoint) if b['version'] == 'v0.7.1')
    assert not missing['can_restore'], missing
    request(endpoint + '/' + missing['id'] + '/restore', version='v0.7.1', status=409)
    digest.write_bytes(original)
    digest.chmod(0o600)
    def refused():
        item = next(b for b in request(endpoint) if b['version'] == 'v0.7.1')
        assert not item['can_restore'] and item['reason'] == 'certificate_snapshot_invalid', item
        request(endpoint + '/' + item['id'] + '/restore', version='v0.7.1', status=409)
    for folder in (old, root):
        key = folder/'data/.certificate.key'
        key.rename(folder/'data/.withheld-key')
        try:
            refused()
            assert not key.exists()
        finally:
            (folder/'data/.withheld-key').rename(key)
    # Simulate a v6 platform snapshot with a plausible version label. The
    # original data is kept untouched and reinstated before a real restore.
    (old/'data').rename(old/'saved-data')
    try:
        (old/'data').mkdir()
        legacy = old/'data/stackpier.db'
        legacy.write_bytes((old/'saved-data/stackpier.db').read_bytes())
        with sqlite3.connect(legacy) as db:
            db.execute('PRAGMA foreign_keys=OFF')
            for name, in db.execute("SELECT name FROM sqlite_schema WHERE type='table' AND "
                                    "(name LIKE 'certificate%' OR name='cloudflare_credentials')").fetchall():
                db.execute('DROP TABLE "' + name + '"')
            db.execute('UPDATE stackpier_metadata SET schema_version=6')
        db.close()
        refused()
    finally:
        for file in (old/'data').iterdir():
            file.unlink()
        (old/'data').rmdir()
        (old/'saved-data').rename(old/'data')
    source = next(b for b in request(endpoint) if b['version'] == 'v0.7.1')
    assert damaged['id'] != source['id']
    request(endpoint + '/' + damaged['id'], method='DELETE', status=404)
    assert source['can_delete'] and source['can_restore'] and source['has_templates'] and source['size_bytes'] > 0
    action = endpoint + '/' + source['id']
    target = action + '/restore'
    request(action, method='DELETE', auth=False, status=401)
    request(target, version='v0.7.1', auth=False, status=401)
    request(target, version='v0.7.2', status=409)
    request(endpoint + '/bad', method='DELETE', status=400)
    request(endpoint + '/' + '0'*32, method='DELETE', status=404)
    alias = root/'backups/backup-v0.7.1-abcdefgh'
    alias.symlink_to(old)
    assert len(request(endpoint)) == 2
    alias.unlink()
    pending = root/'.pending-upgrade'
    pending.write_text(old.name + '\n' + Path('/proc/sys/kernel/random/boot_id').read_text())
    try:
        request(action, method='DELETE', status=409)
        request(target, version='v0.7.1', status=409)
    finally:
        pending.unlink()
    marker = root/'data/marker'
    template = root/'data/artifacts/.fixture'
    marker.write_text('new')
    template.write_text('keep this template')
    config = (root/'config.json').read_bytes()
    op = request(target, version='v0.7.1', status=202)
    assert op['kind'] == 'restore' and op['version'] == 'v0.7.1'
    for _ in range(150):
        op = json.loads((root/'update-status.json').read_bytes())
        if op['status'] in ('succeeded','failed','rolled_back','recovery_required'):
            break
        time.sleep(.5)
    assert op['status'] == 'succeeded', op
    assert settled_update(op)['current_version'] == 'v0.7.1'
    check_certificate()
    assert (root/'stackpier').read_bytes() == (work/asset).read_bytes()
    assert marker.read_text() == 'old' and template.read_text() == 'keep this template'
    assert (root/'config.json').read_bytes() == config
    safe = Path(op['backup'])
    assert (safe/'data/marker').read_text() == 'new'
    assert (safe/'templates/artifacts/.fixture').read_text() == 'keep this template'
    assert request(action, method='DELETE')['id'] == source['id']
    assert safe.exists() and not old.exists() and template.read_text() == 'keep this template'
    request(action, method='DELETE', status=404)
    assert request('/api/v1/workloads') == workloads
    print('Backup list, protection, restore and deletion passed')


def installed_files():
    return {name: (root / name).read_bytes() for name in ('stackpier', 'VERSION', 'stackpier-update', *units)}


def settings_req(method, path='/api/v1/system/settings', status=200, body=None, token=None, addr=None, timeout=15):
    cfg = json.loads((root / 'config.json').read_text())
    client = http.client.HTTPConnection(addr or cfg['listen_addr'], timeout=timeout)
    headers = {}
    key = cfg['master_key'] if token is None else token
    if key:
        headers['Authorization'] = 'Bearer ' + key
    raw = None
    if body is not None:
        headers['Content-Type'] = 'application/json'
        raw = json.dumps(body).encode()
    try:
        client.request(method, path, raw, headers)
        response = client.getresponse()
        payload = response.read()
        assert response.status == status, (method, path, response.status, status, payload[:300])
        return json.loads(payload)['data'] if status < 300 else payload
    finally:
        client.close()


def wait_settings_op(expected_status, timeout=60, token=None):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            d = settings_req('GET', token=token)
            op = d.get('last_operation')
            if op and op['status'] != 'restarting':
                assert op['status'] == expected_status, op
                return d
        except Exception:
            pass
        time.sleep(0.5)
    raise TimeoutError(f'Timed out waiting for config operation status={expected_status}')


def check_config_perm():
    st = (root / 'config.json').stat()
    assert st.st_uid == 0 and grp.getgrgid(st.st_gid).gr_name == 'stackpier'
    assert stat.S_IMODE(st.st_mode) == 0o640


def exercise_system_settings():
    settings_req('GET', token='', status=401)
    d = settings_req('GET')
    assert d['mode'] == 'managed' and d['can_write'] and d['can_restart'] and not d['restart_required']
    cfg_before = json.loads((root / 'config.json').read_text())
    assert cfg_before['master_key'] not in json.dumps(d)

    # 1. Save without restart (writes 0640 root:stackpier via updater)
    edit = dict(d['settings'], monitor_retention_days=14)
    d1 = settings_req('PUT', body={'revision': d['revision'], 'restart': False, 'settings': edit})
    assert d1['restart_required'] and 'monitor_retention_days' in d1['pending_fields']
    check_config_perm()
    # Stale revision rejected
    settings_req('PUT', status=409, body={'revision': d['revision'], 'restart': False, 'settings': edit})

    # 2. Save with restart -> applies and passes health+auth check
    pid_before = subprocess.check_output(['systemctl', 'show', 'stackpier.service', '-p', 'MainPID', '--value'], text=True).strip()
    edit2 = dict(d1['settings'], monitor_default_interval_sec=45)
    settings_req('PUT', status=202, body={'revision': d1['revision'], 'restart': True, 'settings': edit2})
    d2 = wait_settings_op('succeeded', timeout=45)
    pid_after = subprocess.check_output(['systemctl', 'show', 'stackpier.service', '-p', 'MainPID', '--value'], text=True).strip()
    assert pid_after != pid_before and not d2['restart_required']
    assert d2['settings']['monitor_retention_days'] == 14 and d2['settings']['monitor_default_interval_sec'] == 45
    check_config_perm()

    # 3. Unbindable listen_addr with restart -> automatic rollback to previous valid config
    bad_edit = dict(d2['settings'], listen_addr='203.0.113.1:8089')
    settings_req('PUT', status=202, body={'revision': d2['revision'], 'restart': True, 'settings': bad_edit})
    d3 = wait_settings_op('rolled_back', timeout=60)
    assert d3['settings']['listen_addr'] == d2['settings']['listen_addr']
    assert not d3['restart_required']
    check_config_perm()

    # 4. Master key rotation with restart -> old key rejected, new key active
    old_key = cfg_before['master_key']
    new_key = hashlib.sha256(b'guest-rotated-master-key-0.8.1').hexdigest()
    settings_req('POST', '/api/v1/system/settings/master-key', status=202,
                 body={'revision': d3['revision'], 'new_master_key': new_key, 'restart': True})
    d4 = wait_settings_op('succeeded', timeout=45, token=new_key)
    assert not d4['restart_required'] and not d4['master_key_changed_pending']
    settings_req('GET', '/api/v1/auth/verify', status=401, token=old_key)
    settings_req('GET', '/api/v1/auth/verify', status=200, token=new_key)
    check_config_perm()

    # 5. Standalone restart endpoint
    pid_r1 = subprocess.check_output(['systemctl', 'show', 'stackpier.service', '-p', 'MainPID', '--value'], text=True).strip()
    settings_req('POST', '/api/v1/system/settings/restart', status=202, token=new_key)
    wait_settings_op('succeeded', timeout=45, token=new_key)
    pid_r2 = subprocess.check_output(['systemctl', 'show', 'stackpier.service', '-p', 'MainPID', '--value'], text=True).strip()
    assert pid_r2 != pid_r1
    print('Managed system settings, restart, master_key rotation and auto-rollback passed')


def check_units(version):
    pid = subprocess.check_output(['systemctl', 'show', 'stackpier.service', '-p', 'MainPID', '--value'], text=True).strip()
    assert Path('/proc', pid).owner() == 'stackpier'
    assert (root / 'stackpier-update').owner() == 'root'
    assert not list(root.glob('.download-*'))
    for name in units:
        assert 'Description=' + version + ' StackPier' in (root / name).read_text()
    assert not (root / 'update.py').exists()
    assert 'ExecStart=/opt/stackpier-server/stackpier-update --serve-update' in (root / units[2]).read_text()
    for name in units[:2]:
        desc = subprocess.check_output(['systemctl', 'show', name, '-p', 'Description', '--value'], text=True)
        assert desc.startswith(version + ' StackPier'), desc
    assert request()['self_update']


if __name__ == '__main__':
    check_guest()
    start_fixture()
    assert 'python' not in (work / 'install.sh').read_text().lower()
    for _ in range(2):
        subprocess.run(['bash', 'install.sh', '--version', GitHub.tag], check=True)
        assert not (root / 'update.py').exists()
    config = (root / 'config.json').read_bytes()
    sock = (root / 'update.sock').stat()
    storage = root / 'workload-backups'
    assert storage.is_dir() and storage.owner() == 'stackpier' and stat.S_IMODE(storage.stat().st_mode) == 0o700
    assert not (root / 'data/.stackpier-backup-used').exists()
    assert stat.S_ISSOCK(sock.st_mode) and stat.S_IMODE(sock.st_mode) == 0o660
    assert sock.st_uid == 0 and grp.getgrgid(sock.st_gid).gr_name == 'stackpier'
    request(auth=False, status=401)
    assert request()['enabled'] and request()['self_update']
    workloads = request('/api/v1/workloads')
    certificate_id = import_certificate()
    check_certificate()
    (root / 'data/artifacts/.fixture').write_text('template')
    (root / 'data/marker').write_text('old')
    for name in ('marker', 'artifacts/.fixture'):
        os.chown(root / 'data' / name, (root / 'data').stat().st_uid, sock.st_gid)
    GitHub.bad_checksum = True
    exercise('v0.7.2', 'failed', 'v0.7.1')
    GitHub.bad_checksum = False
    exercise('v0.7.2', 'succeeded', 'v0.7.2')
    check_units('v0.7.2')
    previous = installed_files()
    saved = (root / 'stackpier').read_bytes()
    assert saved.endswith(b'update fixture\n')
    exercise('v0.7.3', 'rolled_back', 'v0.7.2')
    assert (root / 'stackpier').read_bytes() == saved
    assert installed_files() == previous
    check_units('v0.7.2')
    exercise_backups()
    check_units('v0.7.2')  # Manual restore preserves the current updater and units.
    assert (root / 'stackpier-update').read_bytes() == previous['stackpier-update']
    assert not (root / 'stackpier-update').samefile(root / 'stackpier')
    for version in ('v0.7.4', 'v0.7.5'):
        exercise(version, 'succeeded', version, 'keep this template')
        check_units(version)
    previous = installed_files()
    for fault in ('partial', 'script', 'worker', 'socket', 'service'):
        GitHub.fault = fault
        print('Injecting fault:', fault)
        exercise('v0.7.6', 'rolled_back', 'v0.7.5', 'keep this template')
        assert installed_files() == previous
        check_units('v0.7.5')
        assert request(url + '/backups')[0]['can_restore']
    # A rejected platform snapshot must restart the old service without
    # executing the installer or claiming an incomplete backup is usable.
    GitHub.fault = None
    invalid = root / 'data/bad-snapshot-link'
    invalid.symlink_to('marker')
    try:
        exercise('v0.7.6', 'failed', 'v0.7.5', 'keep this template')
        assert installed_files() == previous
        assert not request(url + '/backups')[0]['can_restore']
    finally:
        invalid.unlink()
    print('Consecutive updater upgrades and failed activation rollback passed')
    exercise_system_settings()
    print('System update guest tests passed')
