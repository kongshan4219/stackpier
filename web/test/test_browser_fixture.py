"""Offline checks for the loopback backend lifecycle, without starting a server."""

from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

if __package__:
    from . import browser_trust_fixture as fixture
else:
    import browser_trust_fixture as fixture


class BrowserFixtureTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.children = []
        popen = patch.object(fixture.subprocess, 'Popen', self.spawn)
        popen.start()
        self.addCleanup(popen.stop)

    def spawn(self, *args, stderr, **kwargs):
        if self.children:
            self.children[-1].wait.assert_called_once()
        child = Mock(pid=len(self.children) + 1, returncode=0)
        child.poll.return_value = None
        self.children.append(child)
        stderr.write(b'level=INFO msg="http server listening" addr=127.0.0.1:' + next(self.ports))
        stderr.flush()
        self.log = stderr
        return child

    def backend(self, *ports, **options):
        self.ports = iter(ports)
        return fixture.backend(self.root, 'fixture', binary=self.root / 'fixture', **options)

    async def test_waits_for_complete_line_then_reaps_blocked_child_before_retry(self):
        async def complete_line(_):
            self.log.write(b'7\r\n')
            self.log.flush()

        with patch.object(fixture.asyncio, 'sleep', complete_line):
            async with self.backend(b'669', b'6698\n') as url:
                self.assertEqual(url, 'http://127.0.0.1:6698')
                self.assertEqual(len(self.children), 2)
                self.children[0].terminate.assert_called_once()
                self.children[1].wait.assert_not_called()
        self.children[1].wait.assert_called_once()

    async def test_blocked_restarts_are_bounded_and_crash_is_preserved(self):
        with self.assertRaisesRegex(RuntimeError, '浏览器'):
            async with self.backend(*([b'6697\n'] * 5), crash=True):
                self.fail('restricted address escaped the fixture')
        self.assertEqual(len(self.children), 5)
        for child in self.children:
            child.kill.assert_called_once()
            child.wait.assert_called_once()

    async def test_caller_error_does_not_restart_a_graceful_backend(self):
        with self.assertRaisesRegex(RuntimeError, 'ERR_UNSAFE_PORT'):
            async with self.backend(b'49211\n', graceful=True):
                raise RuntimeError('ERR_UNSAFE_PORT')
        self.assertEqual(len(self.children), 1)
        child = self.children[0]
        child.wait.assert_called_once()
        child.kill.assert_not_called()
        self.assertEqual(child.terminate.call_count + child.send_signal.call_count, 1)


if __name__ == '__main__':
    unittest.main()
