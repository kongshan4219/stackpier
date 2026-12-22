"""Run with python3 -B project_restore_test.py. Only isolated files are used."""
from pathlib import Path
import json
import os
import tempfile
import unittest
import uuid


class V2RestoreGuard(unittest.TestCase):
    def setUp(self):
        base = Path(__file__).parent
        self.remote = {"__name__": "test"}
        src = (base / "project_remote.py").read_text(encoding="utf-8")
        src += "\n" + (base / "project_restore.py").read_text(encoding="utf-8")
        exec(src, self.remote)
        if os.name == "nt":
            self.remote.update(sync_dir=lambda _: None, rename_new=lambda a, b: a.rename(b))
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = self.root = Path(tmp.name)
        for name in ["project", "state"]:
            (root / name).mkdir()
        self.ident = dict(workload_id="w", server_id="s", template_id="tpl")
        (root / "state/identity.json").write_text(json.dumps(self.ident))
        self.state = root / "state/restore.json"
        self.receipt = dict(
            id=str(uuid.uuid4()),
            backup_id="b",
            version=3,
            revision=2,
            task_id="t",
            manifest_digest="a" * 64,
            restore_mode="script",
            identity=self.ident,
            phase="restored",
            awaiting_start=False,
        )
        self.state.write_text(json.dumps(self.receipt))
        self.site = dict(unit_state="absent", plan=None, release=None, manifest=dict(version=3, entries=[]))

    def test_before_publish_requires_restored_phase(self):
        q = dict(Release=dict(task_id="t", version=3, config_revision=2))
        self.remote["restore_before_publish"](q, self.root, self.site, dict(self.receipt))
        saved = json.loads(self.state.read_text())
        self.assertEqual(saved["phase"], "publish_intent")

        bad = dict(self.receipt, phase="uploading")
        with self.assertRaises(self.remote["Refused"]):
            self.remote["restore_before_publish"](q, self.root, self.site, bad)

    def test_reconcile_completes_publish_intent_when_released(self):
        intent = dict(self.receipt, phase="publish_intent")
        self.state.write_text(json.dumps(intent))
        observed = dict(self.site, unit_state="running", release=dict(task_id="t", version=3, config_revision=2))
        self.remote.update(check_host=lambda *_: None, project_action=lambda *_: dict(observed))
        q = dict(Op="restore_reconcile", Identity=self.ident, RestoreID=self.receipt["id"], RestoreBackupID="b")
        result = self.remote["perform"](q, self.root, None)
        self.assertEqual(result["restore"]["phase"], "consumed")
        self.assertEqual(json.loads(self.state.read_text())["phase"], "consumed")

    def test_publish_refused_if_restore_failed(self):
        failed = dict(self.receipt, phase="failed")
        self.state.write_text(json.dumps(failed))
        self.remote.update(check_host=lambda *_: None, project_action=lambda *_: dict(self.site))
        q = dict(Op="publish", Identity=self.ident, RestoreID=self.receipt["id"], RestoreBackupID="b",
                 Restore=self.receipt, Release=dict(task_id="t", version=3, config_revision=2))
        with self.assertRaises(self.remote["Refused"]):
            self.remote["perform"](q, self.root, None)


if __name__ == "__main__":
    unittest.main()
