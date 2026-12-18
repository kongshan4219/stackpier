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
        sibling = self.base / 'cert-backup'
        sibling.mkdir()
        key = self.cert / 'key.pem'
        key.touch()
        file = self.cert.parent / 'file'
        file.touch()
        for source in (self.base.parent, self.base, self.root.parent, self.root,
                       sibling, key, file, self.cert.parent / '..' / 'workloads'):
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

    def test_cert_root_and_subdirectories_are_read_only(self):
        nested = self.cert / '.versions' / 'release-1'
        nested.mkdir(parents=True)
        self.mounts = {self.base}
        for source in (self.cert.parent, self.cert, nested.parent, nested):
            for create in (False, True):
                with self.subTest(source=source, create=create):
                    self.bind.update(Source=str(source), ReadOnly=True)
                    self.assertEqual(self.check(create), [])
                    self.bind['ReadOnly'] = False
                    with self.assertRaisesRegex(self.refused, 'invalid_bind'):
                        self.check(create)

    def test_missing_cert_root_is_not_created(self):
        self.cert.rmdir()
        self.cert.parent.rmdir()
        self.bind['Source'] = str(self.cert.parent)
        with self.assertRaisesRegex(self.refused, 'invalid_bind'):
            self.check(True)
        self.assertFalse(self.cert.parent.exists())

    def test_nested_mount_boundaries(self):
        nested = self.cert / '.versions' / 'release-1'
        nested.mkdir(parents=True)
        for source, mount in ((self.cert.parent, nested), (nested, self.cert.parent),
                              (nested, self.cert), (nested, nested.parent), (nested, nested)):
            self.bind['Source'] = str(source)
            self.mounts = {mount}
            with self.subTest(source=source, mount=mount), self.assertRaisesRegex(self.refused, 'mount_boundary'):
                self.check(True)

    def test_replaced_by_symlink_after_preview(self):
        self.assertEqual(self.check(), [])
        self.cert.rmdir()
        try:
            self.cert.symlink_to(self.root, target_is_directory=True)
        except OSError as err:
            if getattr(err, 'winerror', None) == 1314:
                self.skipTest('Windows symlink privilege unavailable')
            raise
        for source in (self.cert, self.cert / 'state'):
            self.bind['Source'] = str(source)
            with self.subTest(source=source), self.assertRaisesRegex(self.refused, 'unsafe_entry'):
                self.check(True)

    def test_mount_boundaries(self):
        for mount in (self.cert.parent, self.cert, self.cert / 'nested'):
            self.mounts = {mount}
            with self.subTest(mount=mount), self.assertRaisesRegex(self.refused, 'mount_boundary'):
                self.check()

    def test_resolved_config_must_stay_read_only(self):
        (self.root / 'compose.yaml').touch()
        request = dict(Compose=dict(Candidate=self.plan), Identity=dict(slug='nginx'))
        mount = dict(type='bind', target='/tls')
        model = dict(name='stackpier-nginx', services=dict(edge=dict(volumes=[mount])))
        self.remote['docker'] = lambda *args: json.dumps(model)
        config = self.remote['compose_config']
        for source in (self.cert.parent, self.cert, self.cert / '.versions'):
            with self.subTest(source=source):
                self.bind['Source'] = str(source)
                mount.update(source=str(source), read_only=True)
                config(request, self.root, self.root / '.env')
                del mount['read_only']
                with self.assertRaisesRegex(self.refused, 'invalid_bind'):
                    config(request, self.root, self.root / '.env')


class PublishState(unittest.TestCase):
    def test_final_inspection_before_receipt(self):
        remote = {'__name__': 'test'}
        for script in ('project_compose.py', 'project_remote.py'):
            exec(Path(__file__).with_name(script).read_text(encoding='utf-8'), remote)
        root = Path('/opt/stackpier/workloads/nginx')
        plan = dict(Services=['edge'], Binds=[], Create=[], Remove=[])
        q = dict(Compose=dict(Candidate=plan, Volumes=[], Wait=30), Desired='running',
                 Identity=dict(workload_id='id'), Env='',
                 Release=dict(task_id='task', service_image_ids={'edge': 'image'}))
        model = dict(services={'edge': {}})
        site = dict(plan=None, manifest=dict(entries=[]), env_sha=remote['hashlib'].sha256(b'').hexdigest())
        writes = []
        remote.update(publish_file=lambda path, *args: writes.append(path.name),
                      atomic=lambda *args: None, matches=lambda *args: True,
                      image_id=lambda *args: 'image', inspect=lambda *args: site.copy(),
                      compose_config=lambda *args: ([], model), docker=lambda *args, **kwargs: '')

        def view(request, root, result):
            result['compose'] = dict(Services=[dict(service='edge', containers=[container])])
            result['unit_state'] = state
            return result

        remote['compose_view'] = view
        for state, status, health, ok in [
                ('failed', 'restarting', 'none', False), ('stopped', 'exited', 'none', False),
                ('running', 'running', 'starting', False), ('running', 'running', None, False),
                ('failed', 'running', 'unhealthy', False), ('running', 'running', 'healthy', True),
                ('running', 'running', 'none', True)]:
            with self.subTest(status=status, health=health):
                container = dict(id='cid', state=status, health=health)
                writes.clear()
                q.pop('_verify', None)
                if ok:
                    remote['publish_compose'](q, root, None, site.copy())
                else:
                    with self.assertRaisesRegex(remote['Refused'], 'compose_up'):
                        remote['publish_compose'](q, root, None, site.copy())
                self.assertEqual('release.json' in writes, ok)


if __name__ == '__main__':
    unittest.main()
