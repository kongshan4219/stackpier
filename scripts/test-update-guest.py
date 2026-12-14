"""Run only inside the fresh, network-isolated nspawn guest from web/test/install-check.md."""
import grp
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import socket
import ssl
import stat
import subprocess
import sys
import threading
import time


root = Path('/opt/stackpier-server')
asset = 'stackpier-linux-amd64'
url = '/api/v1/system/update'
work = Path('/root/bb')


def check_guest():
    if (sys.argv[1:] != ['--disposable-guest'] or not __debug__ or os.geteuid()
            or Path.cwd() != work or not socket.gethostname().startswith('spbb-')
            or subprocess.check_output(['systemd-detect-virt', '--container'], text=True).strip() != 'systemd-nspawn'
            or os.listdir('/sys/class/net') != ['lo'] or Path('/run/docker.sock').exists()
            or root.exists() or root.is_symlink() or Path('/etc/ssl/certs/ca-certificates.crt').exists()):
        sys.exit('Requires a new, disposable spbb nspawn guest with loopback only')


class GitHub(http.server.BaseHTTPRequestHandler):
    tag = 'v0.3.1'
    bad_checksum = False

    def do_GET(self):
        assert 'Authorization' not in self.headers
        if self.path == '/repos/kongshan4219/stackpier/releases/latest':
            body = json.dumps(dict(tag_name=self.tag, draft=False, prerelease=False,
                                   published_at='2026-12-01T00:00:00Z', body='Release notes',
                                   assets=[dict(name=asset), dict(name='SHA256SUMS')])).encode()
        else:
            prefix = '/kongshan4219/stackpier/releases/download/' + self.tag + '/'
            assert self.path in (prefix + asset, prefix + 'SHA256SUMS')
            body = (work / asset).read_bytes()
            if self.tag == 'v0.3.2':
                body += b'\nupdate fixture\n'
            if self.tag == 'v0.3.3':
                body = b'#!/bin/sh\necho changed > data/marker\nexit 1\n'
            if self.path.endswith('SHA256SUMS'):
                digest = '0' * 64 if self.bad_checksum else hashlib.sha256(body).hexdigest()
                body = (digest + '  ' + asset + '\n').encode()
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
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(str(cert), 'key.pem')
    server = http.server.ThreadingHTTPServer(('127.0.0.1', 443), GitHub)
    server.socket = ctx.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()


def request(path=url, status=200, post=False, auth=True):
    cfg = json.loads((root / 'config.json').read_text())
    client = http.client.HTTPConnection(cfg['listen_addr'], timeout=15)
    headers = {'Authorization': 'Bearer ' + cfg['master_key']} if auth else {}
    if post:
        headers['Content-Type'] = 'application/json'
    try:
        client.request('POST' if post else 'GET', path, json.dumps({'version': GitHub.tag}) if post else None, headers)
        response = client.getresponse()
        body = response.read()
        assert response.status == status, (path, response.status, status, body[:300])
        return json.loads(body)['data'] if status < 300 and path != '/' else body
    finally:
        client.close()


def exercise(target, expected, version):
    GitHub.tag = target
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
    if expected != 'failed':
        backup = Path(op['backup'])
        assert (backup / 'templates/artifacts/.fixture').read_text() == 'template'
        assert not (backup / 'data/artifacts').exists()
        assert (backup / 'data/marker').read_text() == 'old'
        assert (backup / 'VERSION').read_text().strip() == op['previous_version']
        assert (backup / 'config.json').read_bytes() == config
    assert (root / 'data/marker').read_text() == 'old'
    assert (root / 'data/artifacts/.fixture').read_text() == 'template'
    assert (root / 'config.json').read_bytes() == config
    assert not (root / '.pending-upgrade').exists()
    local = request()
    assert local['current_version'] == version and local['operation']['status'] == expected, local
    assert b'StackPier' in request('/')
    assert request('/api/v1/workloads') == workloads


if __name__ == '__main__':
    check_guest()
    start_fixture()
    for _ in range(2):
        subprocess.run(['bash', 'install.sh', '--version', GitHub.tag], check=True)
    config = (root / 'config.json').read_bytes()
    sock = (root / 'update.sock').stat()
    assert stat.S_ISSOCK(sock.st_mode) and stat.S_IMODE(sock.st_mode) == 0o660
    assert sock.st_uid == 0 and grp.getgrgid(sock.st_gid).gr_name == 'stackpier'
    request(auth=False, status=401)
    assert request()['enabled']
    workloads = request('/api/v1/workloads')
    (root / 'data/artifacts/.fixture').write_text('template')
    (root / 'data/marker').write_text('old')
    for name in ('marker', 'artifacts/.fixture'):
        os.chown(root / 'data' / name, (root / 'data').stat().st_uid, sock.st_gid)
    GitHub.bad_checksum = True
    exercise('v0.3.2', 'failed', 'v0.3.1')
    GitHub.bad_checksum = False
    exercise('v0.3.2', 'succeeded', 'v0.3.2')
    saved = (root / 'stackpier').read_bytes()
    assert saved.endswith(b'update fixture\n')
    exercise('v0.3.3', 'rolled_back', 'v0.3.2')
    assert (root / 'stackpier').read_bytes() == saved
    print('System update guest tests passed')
