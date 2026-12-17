"""Portable fault tests. All POSIX file operations use test doubles."""
import errno
import posixpath
import io
import json
import stat
import sys
import unittest
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

with patch.dict(sys.modules, {"fcntl": MagicMock()}):
    import remote_sync as agent


class Faults(unittest.TestCase):
    def setUp(self):
        self.req = dict(op="sync", managed_root="/opt/stackpier", directory_name="example.com",
                        operation_id="op", delivery_id="new", expected_hashes={}, directory="/opt/stackpier/cert/example.com")
        self.fs = MagicMock(path=posixpath)
        self.fs.geteuid.return_value = 0
        self.fs.fstat.return_value = SimpleNamespace(st_uid=0, st_gid=0, st_mode=stat.S_IFDIR | 0o700, st_dev=1)
        self.replies = []
        self.mock(os=self.fs, emit=self.replies.append)

    def mock(self, **kwargs):
        p = patch.multiple(agent, **kwargs)
        p.start()
        self.addCleanup(p.stop)

    def test_unknown_staging_is_never_removed(self):
        self.fs.listdir.side_effect = lambda fd: [".stage-untracked"] if fd == 2 else [".tmp-untracked"]
        self.fs.lstat.return_value = SimpleNamespace(st_dev=1, st_mode=stat.S_IFREG | 0o600)
        self.mock(open_dir_nofollow=lambda *_: 2)
        try:
            agent.cleanup_generations(1, 1, set(), [])
        except agent.SyncError:
            pass
        self.fs.unlink.assert_not_called()
        self.fs.rmdir.assert_not_called()

    def test_mount_inventory_fails_closed(self):
        with patch("builtins.open", side_effect=PermissionError()):
            with self.assertRaises(agent.SyncError):
                agent.read_mountpoints()

    def test_reconcile_while_creating(self):
        self.mock(open_walk_dir=lambda *a, **k: 1,
                  open_dir_nofollow=MagicMock(side_effect=FileNotFoundError()),
                  acquire_lock=MagicMock(side_effect=agent.SyncError("busy")))
        with self.assertRaisesRegex(agent.SyncError,"busy"):
            agent.handle_reconcile(self.req, set())
        self.assertEqual(self.replies, [])

    def test_wrong_operation_cannot_upload(self):
        self.mock(PUBLIC_MODES={})
        with self.assertRaises(agent.SyncError):
            agent.decode_and_verify_files({"files": {}, "operation_id":"old", "delivery_id":"new"}, self.req)

    def test_unknown_delivery_cannot_reconcile_by_hash_alone(self):
        self.req["expected_hashes"] = {"cert.pem":"hash"}
        self.mock(open_walk_dir=lambda *a, **k: 1, open_dir_nofollow=lambda *_: 2,
                  acquire_lock=lambda *a, **k: 3, check_owner=lambda *_: "owner",
                  verify_public_layout=lambda *_: ("unrelated", self.req["expected_hashes"]))
        agent.handle_reconcile(self.req, set())
        self.assertEqual(self.replies[-1]["status"], "unknown")

    def test_post_switch_io_error(self):
        def fail(req, mounts):
            req["_switched"] = True
            raise OSError(errno.EIO, "sync failed")
        self.mock(handle_sync=fail, read_mountpoints=lambda:set())
        with patch.object(sys, "stdin", io.StringIO(json.dumps(self.req))):
            agent.main()
        self.assertEqual(self.replies[-1].get("status"), "needs_review")


if __name__ == "__main__":
    unittest.main()
