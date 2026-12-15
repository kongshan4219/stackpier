"""Linux protocol tests. Run with python3 -B backup_remote_test.py."""
from pathlib import Path
import hashlib
import json
import os
import struct
import subprocess
import sys
import tempfile
import unittest
import uuid


class RemoteExport(unittest.TestCase):
    def setUp(self):
        base = Path(__file__).parent
        self.src = (base / 'project_remote.py').read_text().split("if __name__ ==")[0]
        self.src += (base / 'backup_remote.py').read_text()
        self.tmp = tempfile.TemporaryDirectory(dir='/root' if os.getuid() == 0 else None)
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        if os.getuid() != 0:
            self.src = self.src.replace('def check_host(root, unit):', 'def check_host(root, unit):\n    return')
        self.project = self.root / 'project'
        self.project.mkdir()
        state = self.root / 'state'
        state.mkdir()
        identity = dict(workload_id='w1', server_id='s1', template_id='t1')
        (state / 'identity.json').write_text(json.dumps(identity))
        release = dict(workload_id='w1', version=2, config_revision=3, task_id='release', released_at='now')
        (state / 'release.json').write_text(json.dumps(release))
        (self.root / '.env').write_bytes(b'FOO=private')
        self.q = dict(protocol=1, attempt_id=str(uuid.uuid4()), request_id=str(uuid.uuid4()), dir=str(self.root),
                      identity=identity, version=2, revision=3, release_task='release', approval_digest='d',
                      release=release, env_sha=hashlib.sha256(b'FOO=private').hexdigest())
        self.method = dict(kind='paths', sources=['data'], max_entries=6, timeout_sec=3, max_bytes=1024,
                           run_as='root' if os.getuid() == 0 else os.environ['USER'],
                           outputs=[dict(path='data', type='directory', required=True, allow_empty=False)])
        (self.project / 'data').mkdir()
        self.file = self.project / 'data/all.sql'
        self.file.write_bytes(b'ABC')

    def call(self, action, status, **kw):
        data = json.dumps(dict(self.q, action=action, **kw)).encode()
        proc = subprocess.run([sys.executable, '-c', self.src], input=struct.pack('>I', len(data))+data,
                              capture_output=True, timeout=8, check=True)
        self.assertEqual(proc.stderr, b'')
        n = struct.unpack('>I', proc.stdout[:4])[0]
        head = json.loads(proc.stdout[4:4+n])
        body = proc.stdout[4+n:]
        self.assertEqual(head['status'], status, head)
        self.assertEqual(head['length'], len(body))
        if body:
            self.assertEqual(head['sha256'], hashlib.sha256(body).hexdigest())
        self.assertEqual(head['attempt_id'], self.q['attempt_id'])
        return head, body

    def test_resume(self):
        self.call('status', 'unknown')
        head, _ = self.call('begin', 'sealed', method=self.method)
        self.file.write_bytes(b'changed')
        self.call('begin', 'sealed', method=self.method)
        self.call('begin', 'unknown', method=dict(self.method, sources=['other']))
        self.call('begin', 'unknown', method=self.method, env={'FOO': 'mismatch'})
        self.call('status', 'unknown', request_id='mismatch')
        self.call('status', 'sealed')
        self.q.update(manifest_digest=head['manifest_digest'])
        _, manifest = self.call('manifest', 'sealed')
        self.assertEqual(self.q['manifest_digest'], hashlib.sha256(manifest).hexdigest())
        self.assertEqual([e['path'] for e in json.loads(manifest)], ['data', 'data/all.sql'])
        self.assertEqual(self.call('fetch', 'sealed', index=1)[1], b'ABC')
        self.call('ack', 'unknown', manifest_digest='bad', backup_id='b')
        self.call('ack', 'acknowledged', backup_id='b')
        self.call('ack', 'acknowledged', backup_id='b')
        self.assertFalse((self.root / 'backup').exists())

    def test_refuses_aliases(self):
        os.link(self.file, self.project / 'alias')
        self.call('begin', 'failed', method=self.method)
        self.call('status', 'failed')
        self.call('ack', 'acknowledged')
        self.q.update(attempt_id=str(uuid.uuid4()))
        (self.project / 'alias').unlink()
        (self.project / 'data/escape').symlink_to('/etc/passwd')
        self.call('begin', 'failed', method=self.method)

    def test_replaced_publication(self):
        self.call('begin', 'not_started', method=self.method, release=dict(self.q['release'], released_at='later'))
        (self.root / '.env').write_text('changed')
        self.call('begin', 'not_started', method=self.method)
        self.call('status', 'unknown')
        self.assertFalse((self.root / 'backup').exists())
        (self.root / '.env').write_bytes(b'FOO=private')
        self.call('begin', 'sealed', method=self.method)
        (self.root / '.env').write_text('changed')
        self.call('begin', 'unknown', method=self.method)
        self.call('status', 'sealed')

    def test_controlled_program(self):
        program = self.project / 'save.sh'
        program.write_text('mkdir "$STACKPIER_BACKUP_DIR/data"\necho "$FOO" >"$STACKPIER_BACKUP_DIR/data/result"\necho "$FOO" >&2\n')
        program.chmod(0o644)
        self.method.update(kind='script', entry='save.sh', interpreter='/bin/sh', sources=[], env_names=['FOO'],
                           files=[dict(path='save.sh', type='file', mode=0o644, sha256=hashlib.sha256(program.read_bytes()).hexdigest())])
        head, _ = self.call('begin', 'sealed', method=self.method, env={'FOO':'private'})
        self.assertNotIn('private', (self.root / 'backup' / self.q['attempt_id'] / 'request.json').read_text())
        self.assertEqual(self.call('fetch', 'sealed', index=1, manifest_digest=head['manifest_digest'])[1], b'private\n')
        self.q.update(attempt_id=str(uuid.uuid4()))
        program.write_text('touch unexpected')
        self.call('begin', 'failed', method=self.method)
        self.assertFalse((self.project / 'unexpected').exists())

    def test_executable_entry(self):
        app = self.project / 'exporter'
        app.write_text('#!/bin/sh\nmkdir "$STACKPIER_BACKUP_DIR/data"\necho ok >"$STACKPIER_BACKUP_DIR/data/result"\n')
        app.chmod(0o755)
        self.method.update(kind='program', entry='exporter', sources=[],
                           files=[dict(path='exporter', type='file', mode=0o755,
                                       sha256=hashlib.sha256(app.read_bytes()).hexdigest())])
        head, _ = self.call('begin', 'sealed', method=self.method)
        self.assertEqual(self.call('fetch', 'sealed', index=1, manifest_digest=head['manifest_digest'])[1], b'ok\n')
        self.q.update(attempt_id=str(uuid.uuid4()))
        app.chmod(0o644)
        self.call('begin', 'failed', method=self.method)
        self.q.update(attempt_id=str(uuid.uuid4()))
        app.write_bytes(Path('/bin/true').read_bytes())
        self.method['files'][0].update(sha256=hashlib.sha256(app.read_bytes()).hexdigest(), mode=0o644)
        # true exits successfully but does not generate any declared output.
        result, _ = self.call('begin', 'failed', method=self.method)
        self.assertEqual(result['reason'], 'missing_output')
        self.assertEqual(app.stat().st_mode & 0o777, 0o644)


if __name__ == '__main__':
    unittest.main()
