"""Offline regression of the two-VM acceptance runner. No real SSH or Docker."""

import importlib.util
import tempfile
from pathlib import Path
from types import SimpleNamespace
from unittest import IsolatedAsyncioTestCase, mock


spec = importlib.util.spec_from_file_location("live", Path(__file__).with_name("live-lifecycle.py"))
live = importlib.util.module_from_spec(spec)
spec.loader.exec_module(live)


class DeletionFixtureTest(IsolatedAsyncioTestCase):
    async def exercise(self, previews, replies, *, fail_scan=False, residue=False):
        self.requests = []
        server = {"id": "b", "name": "spm61234567890B"}

        async def fetch(path, *, method, data=None, **kwargs):
            status, payload = 200, {}
            if path == "servers":
                if data.get("username") != "root" or data.get("use_sudo"):
                    status, payload = 400, dict(code="VALIDATION_ERROR", details=dict(reason="root_required"))
                else:
                    status, payload = 201, server
            elif path == "servers/b/delete-preview":
                self.requests.append("preview")
                payload = dict(server_id="b", name=server["name"], blockers=[]) | previews.pop(0)
            elif method == "DELETE":
                self.assertEqual(path, "servers/b")
                self.assertIs(data["confirm_original_server_destroyed"], False)
                self.requests.append(data["delete_token"])
                status, payload = replies.pop(0)
            elif path == "server-deletions/op":
                self.requests.append("poll")
                payload = dict(status="succeeded", result="no_remote_work")
            elif path == "workloads":
                payload = []
            elif fail_scan and path == "project-templates/binary/scan":
                raise ValueError("fixture scan")
            elif path != "servers/b/probe":
                raise AssertionError(path)
            return SimpleNamespace(status=status, json=mock.AsyncMock(return_value={
                "error" if status >= 400 else "data": payload}))

        async def run(command, **kwargs):
            if "unlink" in command and "marker" in command:
                self.requests.append("release bind")
            volume = "stackpier-spm61234567890zcompose_data"
            return SimpleNamespace(exit_status=0, stdout=volume if residue and "docker volume ls" in command else "")

        ssh = [SimpleNamespace(run=run) for _ in range(2)]
        start = mock.AsyncMock(return_value=(SimpleNamespace(fetch=fetch), "http://localhost"))
        mode = "deletion" if fail_scan else "none"
        with tempfile.TemporaryDirectory() as root, mock.patch.dict(live.os.environ, M6_ONLY=mode), \
                mock.patch.object(live, "password", return_value="fixture"):
            await live.exercise(Path(root), start, None, "", ssh, SimpleNamespace(), 22, "spm61234567890")

    async def test_bind_teardown_after_uninstall(self):
        with self.assertRaisesRegex(ValueError, "fixture scan"):
            await self.exercise([dict(delete_token="cleanup")], [(202, dict(operation_id="op"))], fail_scan=True)
        self.assertEqual(self.requests, ["preview", "cleanup", "poll", "release bind"])

    async def test_residual_volume_fails_even_when_directory_is_gone(self):
        with self.assertRaises(AssertionError):
            await self.exercise([dict(delete_token="token")], [(202, dict(operation_id="op"))], residue=True)

    async def test_busy_before_and_after_preview(self):
        busy = dict(code="CONFLICT", details=dict(reason="server_busy"))
        await self.exercise([dict(blockers=[dict(reason="server_busy")]), dict(delete_token="first"),
                             dict(delete_token="second")], [(409, busy), (202, dict(operation_id="op"))])
        self.assertEqual(self.requests, ["preview", "preview", "first", "preview", "second", "poll"])

    async def test_busy_during_failure_cleanup(self):
        # An unexpected conflict fails the test. Only fixture teardown may
        # start a fresh attempt, without losing the original error.
        stale = dict(code="CONFLICT", details=dict(reason="preview_stale"))
        busy = dict(code="CONFLICT", details=dict(reason="server_busy"))
        with self.assertRaisesRegex(AssertionError, "preview_stale"):
            await self.exercise([dict(delete_token=t) for t in ("original", "cleanup", "retry")],
                                [(409, stale), (409, busy), (202, dict(operation_id="op"))])
        self.assertEqual(self.requests, ["preview", "original", "preview", "cleanup", "preview", "retry", "poll"])
