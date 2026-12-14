"""Exercise the shipped updater, isolating only system services and release transport."""
import json
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch


SOURCE = Path(__file__).with_name('install.sh').read_text(encoding='utf8').split("<<'PYTHON'\n", 1)[1]
DEFS = SOURCE.split('\nparser = ', 1)[0]


class UpdateTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = root = Path(tmp.name).resolve()
        self.env = e = {}
        with patch.dict(sys.modules, fcntl=Mock(), pwd=Mock(), grp=Mock()):
            exec(DEFS, e)
        for name, filename in [('ROOT', '.'), ('CONFIG', 'config.json'), ('DATA', 'data'),
                               ('UNIT', 'stackpier.service'), ('VERSION', 'VERSION'), ('PENDING', '.pending-upgrade'),
                               ('INITIAL', '.installing'), ('STATUS', 'update-status.json')]:
            e[name] = root / filename
        (root / 'stackpier').write_bytes(b'old')
        e['UNIT'].write_text('unit')
        e['CONFIG'].write_text('{}')
        e['VERSION'].write_text('v0.3.0')
        e['DATA'].mkdir()
        (e['DATA'] / 'db').write_text('old db')
        self.template = root / 'data/artifacts/site'
        self.template.mkdir(parents=True)
        (self.template / 'index').write_bytes(b'original')

        def copy(*args):
            if args[0] == 'sync':
                return
            self.assertEqual(args[:3], ('cp', '-a', '--reflink=auto'))
            for src in args[3:-1]:
                dest = args[-1] / src.name if args[-1].is_dir() else args[-1]
                if src.is_dir():
                    shutil.copytree(src, dest)
                else:
                    shutil.copy2(src, dest)

        self.verify_latest = e['verify_latest']
        # POSIX ownership and permissions are covered inside test-update-guest.py.
        e.update(private_directory=lambda p: p.is_dir() and not p.is_symlink(),
                 trusted_file=lambda p: p.is_file() and not p.is_symlink(),
                 run=copy, systemctl=Mock(), unit_state=lambda: 'loaded',
                 mark_pending=lambda path: e['PENDING'].write_text(path.name),
                 write=lambda path, value, *args: path.write_text(value), start=Mock(), wait_ready=Mock(),
                 verify_latest=Mock(), download=lambda tag, work: (work / e['ASSET']).write_bytes(b'new'))

    def update(self):
        self.env['perform_update']('v0.4.0', lambda status: None)
        return json.loads(self.env['STATUS'].read_text())

    def rollback_source(self):
        e = self.env
        e['VERSION'].write_text('v0.3.1')
        (self.root / 'stackpier').write_bytes(b'\x7fELF\x02\x01test')
        with sqlite3.connect(e['DATA'] / 'stackpier.db') as conn:
            conn.execute('CREATE TABLE stackpier_metadata (id, format_generation, schema_version)')
            conn.execute("INSERT INTO stackpier_metadata VALUES(1,'M6',3)")
        conn.close()
        source = Path(self.update()['backup'])
        (self.template / 'index').write_bytes(b'present')
        (self.root / 'data/db').write_text('present')
        e['CONFIG'].write_text('{"master_key":"current"}')
        return source

    def test_manual_restore(self):
        source = self.rollback_source()
        e = self.env
        e['perform_update']('v0.3.1', lambda op: None, source)
        op = json.loads(e['STATUS'].read_text())
        self.assertEqual((op['kind'], op['status']), ('restore', 'succeeded'))
        self.assertEqual((Path(op['backup']) / 'data/db').read_text(), 'present')
        self.assertEqual((self.root / 'data/db').read_text(), 'old db')
        self.assertEqual(json.loads(e['CONFIG'].read_text())['master_key'], 'current')
        self.assertEqual((self.template/'index').read_bytes(), b'present')
        self.assertFalse(e['PENDING'].exists())

    def test_manual_restore_falls_back_to_safety_snapshot(self):
        source = self.rollback_source()
        e = self.env
        e['start'] = Mock(side_effect=[RuntimeError('bad target'), None])
        e['perform_update']('v0.3.1', lambda op: None, source)
        self.assertEqual(json.loads(e['STATUS'].read_text())['status'], 'rolled_back')
        self.assertEqual((self.root / 'stackpier').read_bytes(), b'new')
        self.assertEqual((self.root / 'data/db').read_text(), 'present')
        self.assertFalse(e['PENDING'].exists())

    def test_manual_restore_interruption_and_recovery(self):
        source = self.rollback_source()
        e = self.env
        e['start'] = Mock(side_effect=[RuntimeError(), RuntimeError(), None])
        e['perform_update']('v0.3.1', lambda op: None, source)
        op = json.loads(e['STATUS'].read_text())
        self.assertEqual(op['status'], 'recovery_required')
        self.assertEqual(e['PENDING'].read_text(), Path(op['backup']).name)
        with self.assertRaises(ValueError):
            e['manage_backups']({'action': 'delete', 'id': e['backup_id'](source)}, Mock())
        e['restore']()
        self.assertEqual((self.root / 'data/db').read_text(), 'present')
        self.assertFalse(e['PENDING'].exists())

    def test_bad_snapshot_is_rejected_before_stopping(self):
        source = self.rollback_source()
        e = self.env
        e['systemctl'].reset_mock()
        e['verify_snapshot'](source)
        (source/'data/db').write_text('altered')
        with self.assertRaises(ValueError):
            e['verify_snapshot'](source)
        e['systemctl'].assert_not_called()

    def test_versions(self):
        newer = self.env['newer_release']
        self.assertTrue(newer('v0.9.0', 'v0.10.0'))
        self.assertTrue(newer('v1.0.0-pre', 'v1.0.0'))
        for version in ['v0.3.0', 'v0.2.0', 'v2.0.0-pre', 'v2.0.0; exit', '../v2.0.0', 'v02.0.0']:
            self.assertFalse(newer('v0.3.0', version))

    def test_backup(self):
        status = self.update()
        self.assertEqual(status['status'], 'succeeded')
        snapshot = Path(status['backup'])
        self.assertEqual((snapshot / 'stackpier').read_bytes(), b'old')
        self.assertEqual((snapshot / 'templates/artifacts/site/index').read_bytes(), b'original')
        self.assertFalse((snapshot / 'data/artifacts').exists())
        self.assertEqual(self.env['VERSION'].read_text().strip(), 'v0.4.0')

    def test_worker_revalidates_official_release(self):
        release = dict(tag_name='v0.4.0', draft=False, prerelease=False, published_at='2026-12-01T00:00:00Z',
                       assets=[dict(name='stackpier-linux-amd64'), dict(name='SHA256SUMS')])
        with patch.object(subprocess, 'check_output', return_value=json.dumps(release)) as curl:
            self.verify_latest('v0.4.0')
            self.assertEqual(curl.call_args[0][0][-1], 'https://api.github.com/repos/kongshan4219/stackpier/releases/latest')
            for change in [dict(draft=True), dict(prerelease=True), dict(assets=[]), dict(tag_name='v0.5.0')]:
                curl.return_value = json.dumps(dict(release, **change))
                with self.assertRaises(ValueError):
                    self.verify_latest('v0.4.0')

    def test_refuse_before_ack(self):
        ack = Mock()
        for tag in ['v0.3.0', 'v0.2.0', 'v0.4.0-pre', 'https://invalid.example', '../v0.4.0']:
            with self.assertRaises(ValueError):
                self.env['perform_update'](tag, ack)
        self.env['STATUS'].write_text('{"status":"recovery_required"}')
        with self.assertRaises(ValueError):
            self.env['perform_update']('v0.4.0', ack)
        ack.assert_not_called()
        self.env['verify_latest'].assert_not_called()
        self.env['systemctl'].assert_not_called()

    def test_checksum_failure(self):
        self.env['download'] = Mock(side_effect=ValueError('private diagnostic'))
        status = self.update()
        self.assertEqual(status['status'], 'failed')
        self.assertNotIn('private diagnostic', str(status))
        self.env['systemctl'].assert_not_called()

    def test_backup_failure(self):
        self.env['backup_templates'] = Mock(side_effect=OSError('disk full'))
        self.assertEqual(self.update()['status'], 'failed')
        self.assertEqual((self.root / 'stackpier').read_bytes(), b'old')
        self.env['systemctl'].assert_called_with('start', 'stackpier.service')

    def test_rollback(self):
        def start():
            if (self.root / 'stackpier').read_bytes() == b'new':
                (self.root / 'data/db').write_text('changed')
                (self.template / 'index').write_bytes(b'live')
                raise RuntimeError('auth failed')
        self.env['start'] = start
        self.assertEqual(self.update()['status'], 'rolled_back')
        self.assertEqual((self.root / 'data/db').read_text(), 'old db')
        self.assertEqual((self.template / 'index').read_bytes(), b'live')
        self.assertFalse(self.env['PENDING'].exists())

    def test_recovery_failure(self):
        self.env['start'] = Mock(side_effect=RuntimeError('failed start'))
        self.assertEqual(self.update()['status'], 'recovery_required')
        self.assertTrue(self.env['PENDING'].is_file())


if __name__ == '__main__':
    unittest.main()
