"""WF-01/02 专属夹具：带当前 Web 的临时后端，以及可换密钥或下线的回环 SSH。"""

import asyncio
from contextlib import asynccontextmanager
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import subprocess

import asyncssh


WEB = Path(__file__).resolve().parents[1]
BACKEND = WEB.parent
LOOPBACK = '127.0.0.1'
# Chromium kRestrictedPorts, https://chromium.googlesource.com/chromium/src/+/main/net/base/port_util.cc
RESTRICTED_PORTS = frozenset({
    1, 7, 9, 11, 13, 15, 17, 19, 20, 21, 22, 23, 25, 37, 42, 43, 53, 69, 77, 79, 87, 95,
    101, 102, 103, 104, 109, 110, 111, 113, 115, 117, 119, 123, 135, 137, 139, 143, 161, 179,
    389, 427, 465, 512, 513, 514, 515, 526, 530, 531, 532, 540, 548, 554, 556, 563, 587, 601,
    636, 989, 990, 993, 995, 1719, 1720, 1723, 2049, 3659, 4045, 5060, 5061, 6000, 6566,
    6665, 6666, 6667, 6668, 6669, 6697, 10080,
})


def template_dir(root, name="demo"):
    base = root / "data/artifacts"
    for binding in base.glob("*/.history/template.json"):
        data = json.loads(binding.read_bytes())
        folder = binding.parent.parent
        if data["template_name"] == name and data["template_id"] == folder.name:
            return folder
    return base / name


def build(root):
    if candidate := os.getenv('STACKPIER_TEST_BINARY'):
        # A release check must never start the original executable alongside
        # its configuration. Only copy the binary into this test's temp dir.
        source = Path(candidate)
        if not source.is_absolute() or not source.is_file():
            raise ValueError('STACKPIER_TEST_BINARY 必须是已构建程序的绝对路径')
        return Path(shutil.copy2(source, root / ('stackpier.exe' if os.name == 'nt' else 'stackpier')))
    vite = WEB / 'node_modules/vite/bin/vite.js'
    if not vite.is_file() or not (BACKEND / 'go.mod').is_file():
        raise RuntimeError('需要仓库根目录的 go.mod，并在 web/ 执行 npm ci 安装前端依赖。')
    source = root / 'source'
    source.mkdir()
    for file in ('go.mod', 'go.sum'):
        shutil.copy2(BACKEND / file, source / file)
    for directory in ('cmd', 'internal'):
        shutil.copytree(BACKEND / directory, source / directory,
                        ignore=shutil.ignore_patterns('dist', '*_test.go'))
    assets = source / 'internal/webui/dist'
    subprocess.run(['node', '--experimental-strip-types', vite, 'build', '--configLoader', 'native',
                    '--outDir', assets, '--emptyOutDir'],
                   cwd=WEB, check=True, stdout=subprocess.DEVNULL, timeout=180)
    binary = root / ('stackpier.exe' if os.name == 'nt' else 'stackpier')
    subprocess.run(['go', 'build', '-mod=readonly', '-tags', 'webui', '-o', binary, './cmd/stackpier'],
                   cwd=source, env={**os.environ, 'GOWORK': 'off'}, check=True, timeout=600)
    return binary


@asynccontextmanager
async def backend(root, key, *, binary=None, graceful=False, timeouts=None, concurrency=None, crash=False,
                  max_artifact_size=None, backup_destination=False, denied_webhook=False):
    binary = binary or build(root)
    # The executable resolves both config.json and its relative storage paths here.
    store = root / 'workload-backups'
    store.mkdir(mode=0o700, exist_ok=True)
    config = {'listen_addr': LOOPBACK + ':0', 'data_dir': './data', 'workload_backup_dir': str(store.resolve()),
              'db_path': './data/trust.db', 'master_key': key}
    if backup_destination:
        destination = root / 'copies'
        destination.mkdir(mode=0o700, exist_ok=True)
        config['backup_destinations'] = [dict(id='second', kind='directory', path=str(destination.resolve()), min_free_bytes=1048576)]
    if denied_webhook:
        # Literal loopback IP outside the allowlist. Delivery fails before dialing.
        config['backup_webhooks'] = [dict(id='blocked', url='https://127.0.0.1/', allowed_cidrs=['192.0.2.0/24'])]
    if concurrency is not None:
        config['task_max_concurrency'] = concurrency
    if max_artifact_size is not None:
        config['max_artifact_size_bytes'] = max_artifact_size
    if timeouts:
        assert timeouts.keys() <= {'probe_timeout_sec', 'deploy_timeout_sec', 'compose_wait_timeout_sec'}
        config.update(timeouts)
    (root / 'config.json').write_text(json.dumps(config), encoding='utf-8')
    for _ in range(5):
        async with _listening_backend(root, binary, graceful, crash) as port:
            if port in RESTRICTED_PORTS:
                print(f'浏览器禁止访问端口 {port}，回收本轮后端。', flush=True)
                continue
            yield f'http://{LOOPBACK}:{port}'
            return
    raise RuntimeError('连续 5 次分配到浏览器禁用的回环端口。')


@asynccontextmanager
async def _listening_backend(root, binary, graceful, crash):
    # Use the address reported by this child after bind(0). Never probe a candidate port.
    with (root / 'backend.log').open('wb') as log:
        group = subprocess.CREATE_NEW_PROCESS_GROUP if graceful and os.name == 'nt' else 0
        process = subprocess.Popen([binary], cwd=root, stdin=subprocess.DEVNULL, creationflags=group,
                                   stdout=subprocess.DEVNULL, stderr=log)
        try:
            print(f'本轮后端 PID {process.pid}，可执行文件 {binary}', flush=True)
            for _ in range(900 if graceful else 200):
                if process.poll() is not None:
                    raise RuntimeError(f'本轮后端启动失败，退出码 {process.returncode}')
                # A partially written port is not a usable address.
                match = re.search(rb'(?<!\S)msg="http server listening" addr=127\.0\.0\.1:(\d{1,5})\r?\n',
                                  (root / 'backend.log').read_bytes())
                if match:
                    port = int(match[1])
                    if not 0 < port <= 65535:
                        raise RuntimeError('本轮后端报告了无效的监听端口。')
                    yield port
                    return
                await asyncio.sleep(0.05)
            raise RuntimeError('本轮后端未报告回环监听地址。')
        finally:
            if process.poll() is None:
                if crash:
                    process.kill()
                elif group:
                    process.send_signal(signal.CTRL_BREAK_EVENT)
                else:
                    process.terminate()
                try:
                    process.wait(timeout=8)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)
                if graceful and process.returncode != 0:
                    raise RuntimeError('临时管理端未正常退出，无法验证停机备份')


class ProbeSSH(asyncssh.SSHServer):
    def __init__(self, fixture):
        self.fixture = fixture

    def connection_made(self, conn):
        self.conn = conn
        self.fixture.connections.add(conn)

    def connection_lost(self, exc):
        self.fixture.connections.discard(self.conn)

    def password_auth_supported(self):
        return True

    def validate_password(self, username, password):
        return username == 'wf01' and password == self.fixture.password


class Host:
    def __init__(self):
        self.password = secrets.token_hex(24)
        self.connections = set()
        self.listener = None
        self.reserved = None
        self.probes = 0

    async def present_key(self, version):
        key = asyncssh.generate_private_key('ssh-ed25519')

        def respond(process):
            # Return deterministic probe facts over a real authenticated SSH session.
            # The SSH command is never passed to a local shell.
            if not process.command or 'OS_PRETTY_NAME=' not in process.command:
                process.exit(1)
                return
            self.probes += 1
            process.stdout.write(f'OS_PRETTY_NAME=WF01 {version}\nARCH=x86_64\nCPU_CORES=2\n'
                                 'MEM_TOTAL_BYTES=1073741824\nCAP_SUDO=false\n'
                                 'CAP_SYSTEMD=false\nCAP_DOCKER_COMPOSE=false\n')
            process.exit(0)

        if self.listener is None:
            self.listener = await asyncssh.listen(LOOPBACK, 0, server_factory=lambda: ProbeSSH(self),
                                                  server_host_keys=[key], process_factory=respond,
                                                  public_key_auth=False, kbdint_auth=False, config=None)
            self.port = self.listener.get_port()
        else:
            self.listener.update(server_host_keys=[key], process_factory=respond)
            await self.disconnect()
        return key.get_fingerprint('sha256')

    async def stop_listening(self):
        if self.listener is not None:
            self.listener.close()
            await self.disconnect()
            await asyncio.wait_for(self.listener.wait_closed(), timeout=5)
            self.listener = None

    async def take_offline(self):
        await self.stop_listening()
        # Bind without listen(): real connection refusal; the port cannot be
        # handed to another ephemeral listener while the monitor retries.
        self.reserved = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        if os.name == 'nt':
            self.reserved.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
        else:
            self.reserved.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.reserved.bind((LOOPBACK, self.port))

    async def disconnect(self):
        active = list(self.connections)
        for conn in active:
            conn.abort()
        await asyncio.wait_for(asyncio.gather(*(conn.wait_closed() for conn in active)), timeout=5)


@asynccontextmanager
async def ssh_host():
    host = Host()
    try:
        yield host
    finally:
        await host.stop_listening()
        if host.reserved is not None:
            host.reserved.close()
