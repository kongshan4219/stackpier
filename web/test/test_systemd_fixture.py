"""Deterministic interleavings of commands on one loopback SSH endpoint."""
from contextlib import closing
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock

from boundary_fixture import concurrency


class SystemdRoutingTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.host = concurrency.Fleet(root / 'alpha', 2)
        self.shell = self.host.shell
        self.a, self.b = self.host.apps.values()
        self.host.db = root / 'trust.db'

    def test_slug_boundary(self):
        self.host.apps = {'app': self.a, 'app-2': self.b}
        for name in ('/opt/stackpier/workloads/app-2/project', 'stackpier-app-2.timer'):
            self.assertIs(self.shell.target(name), self.b)

    async def inspect_both(self):
        for app in (self.a, self.b):
            await self.shell.command(app, f'for p in /opt/stackpier/workloads/{app.dir.name}; do', None)

    async def test_verify_after_other_inspect(self):
        with closing(sqlite3.connect(self.host.db)) as db, db:
            db.executescript("""
                CREATE TABLE tasks(id, workload_id);
                CREATE TABLE workloads(id, slug);
                INSERT INTO tasks VALUES ('a-1', 1), ('b-2', 2);
                INSERT INTO workloads VALUES (1, 'app1'), (2, 'app2');
            """)
        self.a.fault = self.b.fault = 'verify'
        await self.inspect_both()
        for task, app in [('a-1', self.a), ('b-2', self.b)]:
            name = f'/tmp/stackpier-stage-{task}-0123456789abcdef/' + 'a' * 64
            path = self.shell.local(name)
            path.parent.mkdir()
            path.write_bytes(b'payload')
            await self.shell.command(self.host, f'sha256sum -- {name}', None)
            self.assertIsNone(app.fault)
            self.assertEqual(path.read_bytes(), b'broken')

    async def test_reload_is_host_wide(self):
        await self.inspect_both()
        self.host.fault = 'reload'
        process = Mock()
        await self.shell.respond(process, "LC_ALL=C sh -c 'systemctl daemon-reload'")
        process.exit.assert_called_once_with(1)
        self.assertIsNone(self.host.fault)
