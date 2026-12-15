"""Run with python3 -B project_restore_test.py. Only isolated files are used."""
from pathlib import Path
import hashlib
import json
import os
import tempfile
import unittest
import uuid


class InitialRestore(unittest.TestCase):
    def setUp(self):
        base = Path(__file__).parent
        self.remote = {"__name__": "test"}
        src = (base / "project_remote.py").read_text(encoding="utf-8")
        extra = base / "project_restore.py"
        if extra.exists():
            src += "\n" + extra.read_text(encoding="utf-8")
        exec(src, self.remote)
        if os.name == "nt":
            self.remote.update(sync_dir=lambda _: None, rename_new=lambda a, b: a.rename(b))
            self.remote.update(restore_owner=lambda _: (0, 0))
            from unittest.mock import patch
            chown = patch.object(os, 'chown', create=True)
            chown.start()
            self.addCleanup(chown.stop)
        else:
            self.remote.update(restore_owner=lambda _: (os.getuid(), os.getgid()))
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = self.root = Path(tmp.name)
        for name in ["project", "state", "upload"]:
            (root / name).mkdir()
        data = b"record A"
        self.digest = hashlib.sha256(data).hexdigest()
        (root / "upload" / self.digest).write_bytes(data)
        self.sql = root / "project/sql/all_databases.sql"
        self.runtime = root / "project/data"
        self.state = root / "state/restore.json"
        self.spec = dict(id=str(uuid.uuid4()), backup_id="b", version=3, revision=2, task_id="t",
                         manifest_digest="a"*64, target="sql", format_id="mysql-full-sql",
                         owner="root", permissions=0o700, mode="copy_before_start",
                         entries=[dict(path=self.sql.name, type="file", size=len(data), sha256=self.digest)])
        self.req = dict(Identity=dict(workload_id="w", server_id="s", template_id="tpl"),
                        Restore=self.spec, Stage=str(root / "upload"))
        self.site = dict(unit_state="absent", plan=None, release=None, manifest=dict(version=3, entries=[]))

    def write(self):
        self.assertIn("restore_write", self.remote)
        return self.remote["restore_write"](self.req, self.root, self.site)

    def test_resume_after_move(self):
        self.write()
        receipt = json.loads(self.state.read_bytes())
        self.assertEqual(receipt["phase"], "written")
        ino = self.sql.stat().st_ino
        receipt["phase"] = "write_intent"
        self.state.write_text(json.dumps(receipt))
        self.write()
        self.assertEqual(self.sql.stat().st_ino, ino)
        self.assertEqual(self.sql.read_bytes(), b"record A")
        self.sql.write_text("do not replace")
        with self.assertRaises(self.remote["Refused"]):
            self.write()
        self.assertEqual(self.sql.read_text(), "do not replace")

    def test_no_overwrite_or_repeated_import(self):
        self.runtime.mkdir()
        with self.assertRaises(self.remote["Refused"]):
            self.write()
        self.runtime.rmdir()
        self.write()
        receipt = json.loads(self.state.read_bytes())
        receipt["phase"] = "publish_intent"
        self.state.write_text(json.dumps(receipt))
        with self.assertRaises(self.remote["Refused"]):
            self.write()

    def test_clean_only_recorded_sql(self):
        self.write()
        receipt = json.loads(self.state.read_bytes())
        self.runtime.mkdir()
        (self.runtime / "mysql").mkdir()
        self.remote["restore_finish"](self.root, receipt, False)
        self.remote["restore_clean"](self.root, receipt, False)
        moved = self.runtime.with_name("old-data")
        self.runtime.rename(moved)
        self.runtime.mkdir()
        (self.runtime / "mysql").mkdir()
        with self.assertRaises(self.remote["Refused"]):
            self.remote["restore_clean"](self.root, receipt, False)
        (self.runtime / "mysql").rmdir()
        self.runtime.rmdir()
        moved.rename(self.runtime)
        original = self.sql.with_name("old")
        self.sql.rename(original)
        self.sql.write_bytes(original.read_bytes())
        with self.assertRaises(self.remote["Refused"]):
            self.remote["restore_clean"](self.root, receipt, True)
        self.sql.unlink()
        original.rename(self.sql)
        self.remote["restore_clean"](self.root, receipt, True)
        self.assertFalse(self.sql.exists())
        self.assertTrue(self.sql.parent.is_dir())
        self.assertTrue(self.runtime.is_dir())

    def test_mysql_no_healthcheck_can_create_catalog_after_up(self):
        from threading import Timer
        import time
        self.write()
        self.runtime.mkdir()
        receipt = json.loads(self.state.read_bytes())
        receipt['phase'] = 'publish_intent'
        catalog = self.runtime / 'mysql'
        timer = Timer(0.10, catalog.mkdir)
        timer.start()
        try:
            self.remote["restore_finish"](self.root, receipt, False, time.monotonic() + 3)
        finally:
            timer.join()
        self.assertEqual(json.loads(self.state.read_bytes())['phase'], 'consumed')

    def test_mysql_missing_catalog_at_timeout_stays_unresolved(self):
        import time
        self.write()
        self.runtime.mkdir()
        receipt = json.loads(self.state.read_bytes())
        receipt['phase'] = 'publish_intent'
        self.state.write_text(json.dumps(receipt))
        with self.assertRaises(self.remote["Refused"]):
            self.remote["restore_finish"](self.root, receipt, False, time.monotonic() - 1)
        self.assertEqual(json.loads(self.state.read_bytes())['phase'], 'publish_intent')

    def test_mysql_stopped_first_start_after_lost_reply_requires_proof(self):
        self.write()
        self.runtime.mkdir()
        receipt = json.loads(self.state.read_bytes())
        self.remote['restore_finish'](self.root, receipt, True)
        self.remote['restore_start_guard'](self.root, receipt, True)
        with self.assertRaises(self.remote["Refused"]):
            self.remote['restore_start_guard'](self.root, receipt, True)
        (self.runtime / 'mysql').mkdir()
        self.remote.update(check_host=lambda *_: None, project_action=lambda *_: dict(
            release=dict(task_id="t", version=3, config_revision=2), unit_state="running"))
        (self.root / "state/identity.json").write_text(json.dumps(self.req['Identity']))
        q = dict(self.req, Op='restore_reconcile', RestoreID=self.spec['id'], RestoreBackupID='b')
        result = self.remote['perform'](q, self.root, None)
        self.assertFalse(result['restore']['awaiting_start'])
        self.assertFalse(json.loads(self.state.read_bytes())['awaiting_start'])

    def test_missing_receipt_does_not_authorize_replacing_a_staged_copy(self):
        self.remote.update(check_host=lambda *_: None, project_action=lambda *_: dict(self.site))
        (self.root / "state/identity.json").write_text(json.dumps(self.req['Identity']))
        q = dict(self.req, Op='restore_reconcile', RestoreID=self.spec['id'], RestoreBackupID='b')
        self.assertIsNone(self.remote['perform'](q, self.root, None)['restore'])
        (self.root / "state" / ('restore-' + self.spec['id'])).mkdir()
        with self.assertRaises(self.remote['Refused']):
            self.remote['perform'](q, self.root, None)

    def test_cleanup_after_publication_changed_is_refused(self):
        receipt = self.write()
        self.runtime.mkdir()
        (self.runtime / 'mysql').mkdir()
        self.remote['restore_finish'](self.root, receipt, False)
        observed = dict(self.site, release={"task_id": "different"},
                        compose={"Proof": {"IDs": ["container"], "MountSHA": "mounts"}})
        self.remote.update(check_host=lambda *_: None, project_action=lambda *_: dict(observed))
        (self.root / "state/identity.json").write_text(json.dumps(self.req['Identity']))
        q = dict(self.req, Op='restore_cleanup', RestoreID=self.spec['id'], RestoreBackupID='b',
                 ExpectedRestore=receipt, Expected=dict(observed, release={"task_id":"t"}))
        with self.assertRaises(self.remote['Refused']):
            self.remote['perform'](q, self.root, None)
        self.assertTrue(self.sql.exists())
        observed['release'] = {"task_id": "t"}
        result = self.remote['perform'](q, self.root, None)
        self.assertTrue(result['restore']['cleaned'])
        self.assertFalse(self.sql.exists())


if __name__ == "__main__":
    unittest.main()
