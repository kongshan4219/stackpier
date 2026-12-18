"""Run with python -B project_compose_test.py. No Docker daemon required."""
import json
from pathlib import Path
import tempfile
import unittest


class CertificateBind(unittest.TestCase):
    def setUp(self):
        self.remote = {'__name__': 'test'}
        for script in ('project_compose.py', 'project_remote.py'):
            exec(Path(__file__).with_name(script).read_text(encoding='utf-8'), self.remote)
        self.refused = self.remote['Refused']
        self.mounts = set()
        self.remote['host_mounts'] = lambda: self.mounts
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name) / 'custom-root'
        self.root = self.base / 'workloads' / 'nginx'
        self.cert = self.base / 'cert' / 'example.com'
        self.cert.mkdir(parents=True)
        self.root.mkdir(parents=True)
        self.bind = dict(Managed=False, External=True, Create=False, ReadOnly=True,
                         Source=str(self.cert), Service='edge', Target='/tls')
        self.plan = dict(Binds=[self.bind], File='compose.yaml', Services=['edge'], Builds={}, Create=[])

    def check(self, create=False):
        return self.remote['bind_paths'](self.root, self.plan, create=create)

    def test_preview_and_publish(self):
        self.assertEqual(self.check(), [])
        self.assertEqual(self.check(True), [])
        self.cert.rmdir()
        with self.assertRaisesRegex(self.refused, 'invalid_bind'):
            self.check(True)
        self.assertFalse(self.cert.exists())

    def test_protected_sources(self):
        versions = self.cert / '.versions'
        versions.mkdir()
        key = self.cert / 'key.pem'
        key.touch()
        file = self.cert.parent / 'file'
        file.touch()
        for source in (self.base.parent, self.base, self.root.parent, self.root,
                       self.cert.parent, versions, key, file):
            with self.subTest(source=source), self.assertRaisesRegex(self.refused, 'invalid_bind'):
                self.bind['Source'] = str(source)
                self.check()
        self.bind.update(Source=str(self.cert), ReadOnly=False)
        with self.assertRaisesRegex(self.refused, 'invalid_bind'):
            self.check()
        outside = self.base.parent / 'custom-root-data'
        outside.mkdir()
        self.bind['Source'] = str(outside)
        self.assertEqual(self.check(), [])

    def test_invalid_certificate_names(self):
        for name in ('.stage-temp', 'bad name', 'unregistered!'):
            source = self.cert.parent / name
            source.mkdir()
            self.bind['Source'] = str(source)
            with self.subTest(name=name), self.assertRaisesRegex(self.refused, 'invalid_bind'):
                self.check()

    def test_replaced_by_symlink_after_preview(self):
        self.assertEqual(self.check(), [])
        self.cert.rmdir()
        try:
            self.cert.symlink_to(self.root, target_is_directory=True)
        except OSError as err:
            if getattr(err, 'winerror', None) == 1314:
                self.skipTest('Windows symlink privilege unavailable')
            raise
        with self.assertRaisesRegex(self.refused, 'unsafe_entry'):
            self.check(True)

    def test_mount_boundaries(self):
        for mount in (self.cert.parent, self.cert, self.cert / 'nested'):
            self.mounts = {mount}
            with self.subTest(mount=mount), self.assertRaisesRegex(self.refused, 'mount_boundary'):
                self.check()

    def test_resolved_config_must_stay_read_only(self):
        (self.root / 'compose.yaml').touch()
        request = dict(Compose=dict(Candidate=self.plan), Identity=dict(slug='nginx'))
        mount = dict(type='bind', source=str(self.cert), target='/tls', read_only=True)
        model = dict(name='stackpier-nginx', services=dict(edge=dict(volumes=[mount])))
        self.remote['docker'] = lambda *args: json.dumps(model)
        config = self.remote['compose_config']
        config(request, self.root, self.root / '.env')
        del mount['read_only']
        with self.assertRaisesRegex(self.refused, 'invalid_bind'):
            config(request, self.root, self.root / '.env')


if __name__ == '__main__':
    unittest.main()
