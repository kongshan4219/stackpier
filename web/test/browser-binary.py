"""Packaged M6 on loopback SSH/SFTP. Never invoke systemd or use host-managed paths."""

import asyncio
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import tempfile

import asyncssh
from playwright.async_api import async_playwright, expect
from browser_trust_fixture import BACKEND, LOOPBACK, Host, ProbeSSH, backend, template_dir
from deletion_fixture import open_deletion, submit_deletion
from systemd_fixture import SystemdHost


class BinaryServer(ProbeSSH):
    def validate_password(self, username, password):
        return username == getattr(self.fixture, 'username', 'root') and password == self.fixture.password


class Target(Host):
    def __init__(self, root, slug='demo'):
        super().__init__()
        self.root = root
        (root / 'tmp').mkdir(parents=True)
        self.dir = root / 'site/workloads' / slug
        self.unit = root / f'stackpier-{slug}.service'
        self.running = self.enabled = False
        self.timer = self.unit.with_suffix('.timer')
        self.scheduled = self.autostart = False
        self.triggers = 0
        self.stop_job = 0
        self.checked = []
        self.sync_started = asyncio.Event()
        self.allow_sync = asyncio.Event()
        self.refresh_failed = asyncio.Event()
        self.log_started = asyncio.Event()
        self.allow_logs = asyncio.Event()
        self.calls = []
        self.shell = SystemdHost(self)
        self.fault = None
        spec = importlib.util.spec_from_file_location('remote_project', BACKEND / 'internal/workload/driver/project_remote.py')
        self.runtime = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.runtime)
        extension = BACKEND / 'internal/workload/driver/project_restore.py'
        exec(compile(extension.read_bytes(), str(extension), 'exec'), vars(self.runtime))
        save = self.runtime.atomic

        def write(path, *args, **kwargs):
            if ((self.fault == 'env' and path == self.dir / '.env') or
                    (self.fault == 'unit' and path == self.unit)):
                self.fault = None
                raise OSError('write failed')
            save(path, *args, **kwargs)

        self.runtime.atomic = write
        self.runtime.system = self.system
        # Keep journal records across unit removal and server re-registration.
        self.journal = [({'_SYSTEMD_UNIT=' + self.unit.name}, 'untagged legacy record')]
        self.message = 'fixture hidden-value'
        from types import SimpleNamespace
        self.runtime.subprocess = SimpleNamespace(
            run=self.run_tool, PIPE=self.runtime.subprocess.PIPE, DEVNULL=self.runtime.subprocess.DEVNULL,
            TimeoutExpired=self.runtime.subprocess.TimeoutExpired)
        self.runtime.check_host = lambda *args: None
        self.runtime.stage_owned = lambda *args: True
        self.runtime.sync_dir = lambda path: None
        self.runtime.rename_new = lambda src, dst: src.rename(dst)

    def run_tool(self, args, **kwargs):
        from types import SimpleNamespace
        if args[0] == 'journalctl':
            filters = {a for a in args if '=' in a}
            if '-u' in args:
                filters.add('_SYSTEMD_UNIT=' + args[args.index('-u') + 1])
            lines = [msg for fields, msg in self.journal if filters <= fields]
            count = int(args[args.index('-n') + 1])
            return SimpleNamespace(returncode=0, stdout='\n'.join(lines[-count:]).encode())
        assert args[:-1] == ['systemd-analyze', 'calendar', '--'] and not kwargs.get('shell')
        self.checked.append(args[-1])
        return SimpleNamespace(returncode=int(args[-1] == "invalid calendar"))

    def system(self, action, unit):
        if unit == self.timer:
            if action == 'status':
                return ('running' if self.scheduled else 'stopped' if unit.exists() else 'absent', self.autostart)
            if action == 'stop':
                if self.fault == 'race':
                    self.fault = None
                    self.running = True
                if self.fault == 'disable_failed':
                    raise self.runtime.Refused('stop_failed')
                self.scheduled = False
            if action == 'start':
                self.scheduled = True
                if self.fault in ('after_enable', 'after_enable_unconfirmed'):
                    self.running = True
                    self.fault = 'disable_failed' if self.fault == 'after_enable_unconfirmed' else None
                    raise self.runtime.Refused('start_failed')
            if action in ('disable', 'enable'):
                self.autostart = action == 'enable'
            return
        assert unit == self.unit
        if action in ('start', 'restart') and unit.exists():
            fields = {'_SYSTEMD_UNIT=' + unit.name}
            fields.update(line.split('=', 1)[1] for line in unit.read_text().splitlines()
                          if line.startswith('LogExtraFields='))
            self.journal.append((fields, self.message))
        if action == 'reload' and self.fault == 'reload':
            self.fault = None
            raise self.runtime.Refused('reload_failed')
        if unit.exists() and 'Type=oneshot' in unit.read_text():
            if action == 'start':
                self.triggers += 1
                return
            if action == 'stop':
                self.stop_job += 1
        if action == 'status':
            return ('running' if self.running else 'stopped' if unit.exists() else 'absent', self.enabled)
        if action == 'start' and self.fault == 'publish':
            self.fault = None
            raise self.runtime.Refused('start_failed')
        if action in ('start', 'restart', 'stop'):
            self.running = action != 'stop'
        if action in ('disable', 'enable'):
            self.enabled = action == 'enable'

    def make_root(self):
        self.dir.mkdir()

    async def before_inventory(self):
        pass

    async def before_stop(self):
        pass

    async def before_plan(self, plan):
        pass

    async def after_release(self):
        pass

    async def verify_file(self, path):
        if self.fault == 'verify':
            path.write_bytes(b'broken')
        elif self.fault == 'late':
            (self.dir / 'project/bin/new-after-preview').write_bytes(b'new')
        elif self.fault == 'during_transfer':
            self.running = True
        else:
            return
        self.fault = None

    async def respond(self, process):
        cmd = process.command or ''
        try:
            if 'STACKPIER_CHECK_DIR_ABSENT' in cmd:
                process.stdout.write("STACKPIER_DIR_EXISTS\n" if self.dir.exists() else "STACKPIER_DIR_ABSENT\n")
            elif 'OS_PRETTY_NAME=' in cmd:
                process.stdout.write('OS_PRETTY_NAME=Linux\nARCH=x86_64\nCPU_CORES=2\nMEM_TOTAL_BYTES=1024\n'
                                     'CAP_SUDO=false\nCAP_SYSTEMD=true\nCAP_DOCKER_COMPOSE=false\n')
            elif cmd.startswith(('LC_ALL=C sh -c ', 'LC_ALL=C sudo -n sh -c ')):
                return await self.shell.respond(process, cmd)
            elif 'python3 -I -c' in cmd:
                q = json.loads(await process.stdin.readline())
                if getattr(self, 'username', 'root') != 'root':
                    assert cmd.startswith('sudo -n python3 -I -c') == (q['Op'] not in ('check_stage', 'discard_stage'))
                assert q['Dir'] == '/opt/stackpier/workloads/' + q['Identity']['slug']
                if q.get('Stage'):
                    assert re.fullmatch('/tmp/stackpier-stage-[0-9a-f-]+', q['Stage'])
                    q['Stage'] = str(self.root / q['Stage'][1:])
                await self.project_request(process, q)
                return
            else:
                stage = re.search(r'/tmp/stackpier-stage-[0-9a-f-]+', cmd)
                assert stage
                folder = self.root / stage[0][1:]
                if 'mkdir -m 0700' in cmd:
                    folder.mkdir()
                    (folder / re.search(r'\.owner-[0-9a-f]{32}', cmd)[0]).touch()
                elif 'rm -rf' in cmd:
                    shutil.rmtree(folder)
                else:
                    raise AssertionError('Unexpected command')
            process.exit(0)
        except Exception:
            import traceback
            traceback.print_exc()
            process.exit(1)

    async def project_request(self, process, q):
        assert q['Identity']['slug'] == self.dir.name
        self.calls.append(q['Op'])
        if q['Op'] == 'inspect' and self.fault in ('disconnected', 'refresh_offline'):
            if self.fault == 'refresh_offline':
                self.refresh_failed.set()
            self.fault = 'refresh_offline'
            process.exit(1)
            return
        if q['Op'] == 'sync' and self.fault == 'sync':
            self.fault = None
            original = self.runtime.apply_files
            self.runtime.apply_files = lambda *args: (_ for _ in ()).throw(self.runtime.Refused('interrupted'))
            try:
                result = self.runtime.reply(q, self.dir, self.unit)
            finally:
                self.runtime.apply_files = original
        else:
            result = self.runtime.reply(q, self.dir, self.unit)
        if q['Op'] == 'remove' and self.fault == 'lost_remove' and not result.get('error'):
            self.fault = None
            process.exit(1)
            return
        if q['Op'] == 'publish' and self.fault in ('receipt', 'disconnect'):
            self.fault = 'disconnected' if self.fault == 'disconnect' else None
            process.exit(1)
            return
        process.stdout.write(json.dumps(result) + '\n')
        process.exit(0)

    async def launch(self):
        self.listener = await asyncssh.listen(
            LOOPBACK, 0, server_factory=lambda: BinaryServer(self),
            server_host_keys=[asyncssh.generate_private_key('ssh-ed25519')],
            process_factory=self.respond, public_key_auth=False, kbdint_auth=False, config=None,
            sftp_factory=lambda channel: asyncssh.SFTPServer(channel, chroot=str(self.root)))
        self.port = self.listener.get_port()


async def exercise(root, target, api, page, url, key):
    async def call(path, data=None, method='POST', want=200):
        r = await api.fetch(path, method=method, data=data)
        body = await r.json()
        assert r.status == want, (path, r.status, body.get('error', {}).get('code'))
        return body.get('data', body.get('error'))

    async def scan():
        op = await call('project-templates/scan', want=202)
        for _ in range(200):
            r = await call('template-operations/' + op['operation_id'], method='GET')
            if r['status'] == 'completed':
                assert r['counts']['registered'] == 1, r
                return
            await asyncio.sleep(.05)
        raise AssertionError('scan timeout')

    server = await call('servers', dict(name='loopback', host=LOOPBACK, port=target.port, username='root',
                        auth_type='password', ssh_secret=target.password, monitor_enabled=False), want=201)
    template = root / 'data/artifacts/demo'
    (template / 'bin').mkdir(parents=True)
    (template / 'bin/app').write_bytes(b'version one')
    (template / 'empty').mkdir()
    await scan()
    template = template_dir(root)
    w = await call('workloads', dict(server_id=server['id'], slug='demo', name='Demo', type='binary',
                   template_name='demo', desired_state='running', spec_json=dict(executable='bin/app', args=['two words']),
                   env_json={'PRIVATE': 'hidden-value'}), want=201)
    path = 'workloads/' + w['id']

    async def action(name, body=None, success=True):
        receipt = await call(path + '/actions/' + name, body, want=202)
        for _ in range(300):
            task = await call('tasks/' + receipt['task_id'], method='GET')
            assert 'hidden-value' not in json.dumps(task)
            if task['status'] in ('succeeded', 'failed'):
                assert (task['status'] == 'succeeded') == success, (task['error_code'], task['error_message'], target.calls)
                return task
            await asyncio.sleep(.05)
        raise AssertionError('action timeout')

    async def preview():
        return await call(path + '/deploy-preview')

    async def deploy(success=True):
        p = await preview()
        assert not p['conflicts'], p['conflicts']
        return await action('deploy', {'deploy_token': p['deploy_token']}, success)

    assert not target.dir.exists()
    first = await preview()
    assert not target.dir.exists() and first['file_changes']['added'] == 1
    await deploy()
    project = target.dir / 'project'
    assert target.running and (project / 'bin/app').read_bytes() == b'version one'
    assert (project / 'empty').is_dir() and 'two words' in target.unit.read_text()
    first_logs = (await call(path + '/logs', method='GET'))['content']
    assert 'fixture' in first_logs and 'hidden-value' not in first_logs
    await call(path + '/logs?service=x', method='GET', want=400)
    await action('stop')
    assert not target.running
    await action('start')
    assert target.running
    assert (await call(path + '/sync'))['observed_state'] == 'running'
    release = target.dir / 'state/release.json'
    original = release.read_bytes()
    release.write_text(json.dumps({**json.loads(original), 'config_revision': 44}))
    assert 'deploy_token' not in await preview()
    await action('remove', {'remove_mode': 'full'}, False)
    assert target.running
    release.write_bytes(original)
    data = project / 'data'
    data.mkdir()
    (data / 'mine').write_bytes(b'preserve')
    (template / 'data').mkdir()
    await scan()
    (template / 'data').rmdir()
    (template / 'bin/app').write_bytes(b'version three')
    await scan()
    conflict = await preview()
    assert 'deploy_token' not in conflict and conflict['conflicts'][0]['path'] == 'data'
    data.rename(project / 'runtime')
    (project / 'bin/extra').write_bytes(b'extra')
    p = await preview()
    assert len(p['sync_versions']) == 2 and p['extra_deletions'][0]['path'] == 'bin/extra'
    target.fault = 'late'
    drift = (await deploy(False))['error_details']
    assert drift['stage'] and drift['reason'] == 'preview_stale'
    assert drift['path'] == 'bin/new-after-preview' and drift['version'] == p['sync_versions'][0], drift
    assert drift['action'] == 'preview_again' and target.running
    assert (project / 'bin/new-after-preview').read_bytes() == b'new'
    target.fault = 'sync'
    await deploy(False)
    assert (target.dir / 'state/sync-plan.json').exists() and not target.running
    assert (await call(path, method='GET'))['start_block_reason'] == 'sync_incomplete'
    await call(path + '/actions/start', want=409)
    await deploy()
    assert not (project / 'bin/extra').exists() and (project / 'bin/app').read_bytes() == b'version three'
    (project / 'bin/app').write_bytes(b'drift')
    assert (await preview())['unexpected_overwrites']
    target.fault = 'receipt'
    await deploy()
    await call(path, {'name':'after lost acknowledgement'}, 'PATCH')
    target.fault = 'disconnect'
    lost = await deploy(False)
    await asyncio.wait_for(target.refresh_failed.wait(), 10)
    target.fault = None
    count = target.calls.count('publish')
    recovered = await call(path + '/sync')
    assert recovered['deployed_revision'] == recovered['config_revision'] and not recovered['start_block_reason']
    assert target.calls.count('publish') == count
    assert (await call('tasks/' + lost['id'], method='GET'))['status'] == 'failed'
    await call(path, {'env_json': {'PRIVATE': 'edited'}}, 'PATCH')
    await action('restart')
    assert 'hidden-value' in (target.dir / '.env').read_text()
    target.fault = 'publish'
    await deploy(False)
    assert (await call(path, method='GET'))['start_block_reason'] == 'release_unverified'
    await deploy()
    await call(path, {'desired_state':'stopped'}, 'PATCH')
    await deploy()
    assert not target.running and not target.enabled
    await action('remove', {'remove_mode': 'keep_data'})
    assert not target.running and not (project / 'bin').exists() and (project / 'runtime/mine').exists()
    assert [f.name for f in (target.dir / 'state').iterdir()] == ['identity.json']
    await call(path, method='DELETE', want=409)
    protected = await call('project-templates/demo/delete-preview')
    assert protected['blockers'] and 'delete_token' not in protected
    await deploy()
    assert (project / 'runtime/mine').read_bytes() == b'preserve'
    # Mere absence, even after a previous refused removal, is not a receipt.
    saved = target.dir.rename(target.root / 'saved')
    service = target.unit.rename(target.root / 'saved.service')
    rejected = await action('remove', {'remove_mode': 'full'}, False)
    assert rejected['error_details']['reason'] == 'identity_mismatch'
    saved.rename(target.dir)
    service.rename(target.unit)
    n = target.calls.count('remove')
    target.fault = 'lost_remove'
    lost = await action('remove', {'remove_mode': 'full'}, False)
    assert not target.dir.exists() and not target.unit.exists()
    await call(path, method='GET')
    target.unit.write_text('foreign service')
    await action('remove', {'remove_mode': 'full'}, False)
    assert target.unit.read_text() == 'foreign service'
    target.unit.unlink()
    await action('remove', {'remove_mode': 'keep_data'}, False)
    await action('remove', {'remove_mode': 'full'})
    assert target.calls.count('remove') == n + 1
    assert (await call('tasks/' + lost['id'], method='GET'))['status'] == 'failed'
    assert not target.dir.exists()
    await call(path, method='GET', want=404)
    print('M6 loopback binary deployment passed')

    async def draft(kind, desired, spec):
        item = await call('workloads', dict(server_id=server['id'], slug='demo', name='Demo', type=kind,
                          template_name='demo', desired_state=desired, spec_json=spec,
                          env_json={'PRIVATE': 'hidden-value'}), want=201)
        return 'workloads/' + item['id']

    path = await draft('systemd_service', 'stopped', dict(exec_start='/usr/bin/node app.js', working_dir='bin', run_user='app'))
    await deploy()
    unit = target.unit.read_text()
    assert 'ExecStart=/usr/bin/node app.js\n' in unit and 'WorkingDirectory=/opt/stackpier/workloads/demo/project/bin\n' in unit
    assert 'User=app' in unit and 'Restart=on-failure' in unit and not target.running and not target.enabled
    await action('start')
    await call(path, {'spec_json': {'exec_start': '/bin/sh ./start.sh', 'restart_policy':'always'}}, 'PATCH')
    await action('restart')
    assert target.running and target.unit.read_text() == unit
    await deploy()
    assert 'ExecStart=/bin/sh ./start.sh\n' in target.unit.read_text() and not target.running
    await call(path, {'desired_state': 'running', 'spec_json': {'exec_start': '/usr/bin/node app.js'}}, 'PATCH')
    release_before = (target.dir / 'state/release.json').read_bytes()
    for fault, reason in [('env', 'env_write_failed'), ('unit', 'unit_write_failed'),
                          ('reload', 'reload_failed'), ('publish', 'start_failed')]:
        target.fault = fault
        failure = await deploy(False)
        assert failure['error_details']['stage'] == 'publish' and failure['error_details']['reason'] == reason, failure['error_details']
        assert (target.dir / 'state/release.json').read_bytes() == release_before
        assert 'fixture' in failure['output'] and 'hidden-value' not in failure['output']
    await call(path + '/actions/start', want=409)
    await deploy()
    await action('remove', {'remove_mode':'keep_data'})
    assert not target.unit.exists()
    await deploy()
    await action('remove', {'remove_mode':'full'})

    path = await draft('systemd_timer', 'disabled', dict(exec_start='/bin/date', schedule_type='on_calendar', schedule='invalid calendar'))
    bad = await preview()
    assert 'deploy_token' not in bad and bad['conflicts'][0]['reason'] == 'invalid_calendar'
    assert not target.dir.exists()
    await call(path, {'spec_json': dict(exec_start='/bin/date', schedule_type='cron', schedule='17 3 13 * mon', persistent=False)}, 'PATCH')
    await deploy()
    assert not target.scheduled and not target.autostart and not target.running and not target.triggers
    assert 'Type=oneshot' in target.unit.read_text() and 'ExecStart=/bin/date\n' in target.unit.read_text()
    assert 'Unit=stackpier-demo.service' in target.timer.read_text() and 'Persistent=false' in target.timer.read_text()
    for rule in ('*-*-13 03:17:00', 'Mon *-*-* 03:17:00'):
        assert rule in target.checked and 'OnCalendar=' + rule in target.timer.read_text()
    await action('trigger')
    assert target.triggers == 1 and (await call(path + '/sync'))['observed_state'] == 'disabled'
    await action('start')
    assert target.scheduled and target.autostart
    await action('trigger')
    assert target.triggers == 2 and (await call(path + '/sync'))['observed_state'] == 'enabled'
    # An enabled schedule alone must not block deployment while the job is idle.
    await call(path, {'desired_state': 'enabled'}, 'PATCH')
    await deploy()
    assert target.scheduled and target.autostart and not target.running and target.triggers == 2
    await call(path, {'desired_state': 'disabled'}, 'PATCH')
    assert 'hidden-value' not in (await call(path + '/logs', method='GET'))['content']
    target.running = True
    assert (await preview())['conflicts'][0]['reason'] == 'timer_running'
    await action('trigger', success=False)
    assert target.triggers == 2 and target.running
    target.running = False
    (template / 'transfer').write_text('timer job')
    await scan()
    target.fault = 'during_transfer'
    interrupted = await deploy(False)
    assert interrupted['error_details']['reason'] == 'timer_running', interrupted['error_details']
    assert target.running and target.scheduled and target.autostart and not target.stop_job
    assert not (project / 'transfer').exists()
    target.running = False
    target.fault = 'race'
    await deploy(False)
    assert target.running and target.scheduled and target.autostart and not target.stop_job
    target.running = False
    original_timer = target.timer.read_bytes()
    target.timer.write_bytes(original_timer + b'# modified')
    assert 'deploy_token' not in await preview()
    await action('remove', {'remove_mode':'full'}, False)
    assert target.scheduled
    target.timer.write_bytes(original_timer)
    target.fault = 'paused_change'
    late = await deploy(False)
    assert late['error_details']['reason'] == 'preview_stale'
    assert target.scheduled and target.autostart, "must restore timer before the first formal write"
    assert (project / 'bin/new-after-pause').read_bytes() == b'new'
    assert not (target.dir / 'state/sync-plan.json').exists()
    assert (await call(path, method='GET'))['observed_state'] == 'enabled'
    target.fault = 'hold'
    pending = asyncio.create_task(deploy())
    try:
        await asyncio.wait_for(target.sync_started.wait(), 12)
        # Simulate one automatic tick while the sync is held.
        if target.scheduled:
            target.system("start", target.unit)
        assert not target.scheduled and not target.autostart
        blocked = await call(path + '/actions/trigger', want=409)
        assert blocked['code'] == 'WORKLOAD_BUSY' and target.triggers == 2
        await call(path, {'desired_state': 'enabled'}, 'PATCH')
    finally:
        target.allow_sync.set()
        await pending
    assert not target.scheduled and (await call(path, method='GET'))['has_pending_changes']
    await action('start')
    target.fault = 'sync'
    await deploy(False)
    assert not target.scheduled and not target.autostart
    await call(path + '/actions/trigger', want=409)
    await call(path, {'desired_state':'enabled','spec_json':dict(exec_start='/bin/sh ./job.sh', schedule_type='on_calendar', schedule='daily')}, 'PATCH')
    await deploy()
    assert target.scheduled and target.autostart and 'Persistent=true' in target.timer.read_text()
    target.fault = 'receipt'
    await deploy()
    assert target.scheduled and target.autostart
    await action('stop')
    assert not target.scheduled and not target.autostart
    for fault, expected in [('after_enable', 'disabled'), ('after_enable_unconfirmed', 'unconfirmed')]:
        target.fault = fault
        failed = await deploy(False)
        assert failed['error_details']['timer_shutdown'] == expected, failed['error_details']
        assert target.running and not target.stop_job
        assert target.scheduled == (expected == 'unconfirmed')
        target.running = False
        target.fault = None
        await deploy()
    await action('remove', {'remove_mode': 'keep_data'})
    assert not target.unit.exists() and not target.timer.exists() and not target.scheduled
    await deploy()
    await action('remove', {'remove_mode': 'full'})
    assert not target.dir.exists() and not target.unit.exists() and not target.timer.exists()
    print('M6 loopback service and timer passed')
    alternative = template.parent / "alternative"
    alternative.mkdir()
    (alternative / "tool").write_text("alternative")
    await scan()
    await page.goto(url)
    await page.get_by_placeholder("输入 master_key").fill(key)
    button = lambda name: page.get_by_role("button", name=name, exact=True)
    await button("验证密钥").click()
    await page.locator('a[href="#/workloads"]:visible').first.click()
    await button("新建工作负载").click()
    await page.get_by_role("combobox", name="服务器", exact=True).select_option(label="loopback")
    await page.get_by_label("实例标识").fill("demo")
    await page.get_by_label("显示名称").fill("Chrome Demo")
    selector = page.get_by_role("combobox", name="项目模板", exact=True)
    await selector.select_option(value=template_dir(root, "alternative").name)
    await page.get_by_role("combobox", name="程序文件", exact=True).select_option("tool")
    await button("添加环境变量").click()
    await page.get_by_label("变量名").fill("MODE")
    await page.get_by_label("变量值").fill("local")
    await button("保存草稿").click()
    await button("编辑配置").click()
    draft_path = page.url.split("#/")[1]
    await selector.select_option(template.name)
    await button("确认更换").click()
    await expect(page.get_by_label("变量名")).to_have_count(0)
    await button("取消").click()
    original = await call(draft_path, method="GET")
    assert original["template_name"] == "alternative" and original["env_json"] == {"MODE": "local"}
    await button("编辑配置").click()
    await selector.select_option(template.name)
    await button("确认更换").click()
    await button("添加环境变量").click()
    await page.get_by_label("变量名").fill("MODE")
    await page.get_by_label("变量值").fill("local")
    await button("展开目录 bin").click()
    await button("选择程序文件 bin/app").click()
    await expect(page.get_by_role("combobox", name="程序文件", exact=True)).to_have_value("bin/app")
    await button("添加启动参数").click()
    await page.get_by_label("参数 1").fill("hello chrome")
    (template / "during-edit").write_text("latest")
    await scan()
    await button("保存配置").click()
    await expect(page.get_by_text("项目模板已更新", exact=True)).to_be_visible()
    await button("查看工作负载").click()
    saved = await call(draft_path, method="GET")
    assert saved["template_name"] == "demo" and saved["env_json"] == original["env_json"]
    assert saved["config_revision"] == 2 and not saved["remote_touched"]
    target.fault = "sync"
    await button("预览部署").click()
    await button("确认部署").click()
    await expect(page.get_by_text("部署失败", exact=True)).to_be_visible(timeout=15000)
    await button("更多操作").click()
    await expect(page.get_by_role("menuitem", name="卸载", exact=True)).to_be_visible()
    await page.keyboard.press("Escape")
    assert (target.dir / "state/sync-plan.json").is_file() and not target.unit.exists()
    await button("编辑配置").click()
    await expect(selector).to_be_disabled()
    await button("取消").click()
    blocked = await call(draft_path, dict(template_name="alternative", spec_json=dict(executable="tool")), "PATCH", 409)
    assert blocked["details"]["reason"] == "template_bound"
    await button("预览部署").click()
    await expect(page.get_by_text("部署预览", exact=True)).to_be_visible()
    await button("确认部署").click()
    await expect(page.get_by_text("部署成功", exact=True)).to_be_visible(timeout=15000)
    assert target.running and "hello chrome" in target.unit.read_text()
    assert [line for line in (target.dir / ".env").read_text().splitlines() if not line.startswith("#")] == ['MODE="local"']
    await button("编辑配置").click()
    await expect(selector).to_be_disabled()
    await page.get_by_label("显示名称").fill("Chrome Updated")
    await button("保存配置").click()
    await expect(page.get_by_text("Chrome Updated", exact=True)).to_be_visible()
    await expect(page.get_by_text("配置待部署", exact=True)).to_be_visible()
    release_path = target.dir / "state/release.json"
    deployed = release_path.read_bytes()
    (template / "during-edit").write_text("upgrade")
    await scan()
    path = draft_path
    await call(path, dict(env_json={"MODE": "next"}), "PATCH")
    for control in ("stop", "start", "restart"):
        await action(control)
        assert release_path.read_bytes() == deployed and 'MODE="local"' in (target.dir / ".env").read_text()
        assert (target.dir / "project/during-edit").read_text() == "latest"
    upgrade = await preview()
    assert upgrade["has_pending_changes"] and upgrade["deployed_version"] != upgrade["target_version"]
    await deploy()
    assert 'MODE="next"' in (target.dir / ".env").read_text()
    assert (target.dir / "project/during-edit").read_text() == "upgrade"
    changed = await call(path, dict(env_json={"MODE": "final"}), "PATCH")
    same = await preview()
    assert same["has_pending_changes"] and same["deployed_version"] == same["target_version"]
    await deploy()
    assert 'MODE="final"' in (target.dir / ".env").read_text()
    assert json.loads(release_path.read_bytes())["config_revision"] == changed["config_revision"]
    await page.reload()
    await expect(page.get_by_text("Chrome Updated", exact=True)).to_be_visible()
    await expect(page.get_by_text("配置待部署", exact=True)).to_have_count(0)
    await page.set_viewport_size({"width": 390, "height": 844})
    assert await page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    await button("更多操作").click()
    await page.get_by_role("menuitem", name="卸载", exact=True).click()
    await button("保留运行数据卸载").click()
    await expect(page.locator(".workload-heading").get_by_text("已卸载", exact=True)).to_be_visible(timeout=15000)
    await button("更多操作").click()
    await page.get_by_role("menuitem", name="卸载", exact=True).click()
    await button("完全卸载").click()
    await expect(page.get_by_text("暂无工作负载", exact=True)).to_be_visible(timeout=15000)
    assert not target.dir.exists()
    print("M6 Chrome binary workflow passed")
    await page.set_viewport_size({"width": 1180, "height": 920})

    async def create_systemd(kind, command, desired):
        await button("新建工作负载").click()
        await page.get_by_role("combobox", name="工作负载类型").select_option(kind)
        await page.get_by_role("combobox", name="服务器", exact=True).select_option(label="loopback")
        await page.get_by_label("实例标识").fill("demo")
        await page.get_by_label("显示名称").fill("Systemd Demo")
        await page.get_by_role("combobox", name="项目模板", exact=True).select_option(value=template.name)
        await page.get_by_role("combobox", name="期望状态").select_option(desired)
        timer = kind == "systemd_timer"
        await page.get_by_label("执行命令" if timer else "启动命令").fill(command)
        if timer:
            await page.get_by_role("combobox", name="定时规则").select_option("cron")
            await page.get_by_label("定时表达式").fill("0 8 * * 1-5")
            await page.get_by_label("错过后补跑").uncheck()
            layout = await page.get_by_role("dialog", name="新建工作负载").evaluate("""dialog => {
                const form = dialog.querySelector("form");
                const rect = selector => dialog.querySelector(selector).getBoundingClientRect();
                const frame = dialog.getBoundingClientRect();
                const field = rect("select");
                form.scrollTop = 0;
                const title = rect("h2").top;
                const save = rect("button[type=submit]").bottom;
                form.scrollTop = form.scrollHeight;
                return {
                    scrolled: form.scrollTop > 0 && dialog.scrollTop === 0,
                    pinned: title === rect("h2").top && save === rect("button[type=submit]").bottom,
                    insetDelta: Math.abs((field.left - frame.left) - (frame.right - field.right)),
                };
            }""")
            assert layout["scrolled"] and layout["pinned"] and layout["insetDelta"] <= 1, layout
        await button("保存草稿").click()
        await button("预览部署").click()
        await button("确认部署").click()
        await expect(page.get_by_text("部署成功", exact=True)).to_be_visible(timeout=15000)
        assert "ExecStart=" + command + "\n" in target.unit.read_text()

    async def remove_systemd():
        await button("更多操作").click()
        await page.get_by_role("menuitem", name="卸载", exact=True).click()
        await button("完全卸载").click()
        await expect(page.get_by_text("暂无工作负载", exact=True)).to_be_visible(timeout=15000)

    await create_systemd("systemd_service", "/usr/bin/node server.js", "running")
    await button("重启").click()
    await expect(page.get_by_text("重启成功", exact=True)).to_be_visible(timeout=15000)
    await button("查看日志").click()
    await expect(page.get_by_text("fixture", exact=False)).to_be_visible()
    assert 'hidden-value' not in await page.get_by_role("dialog", name="服务日志").inner_text()
    await button("关闭").click()
    await remove_systemd()

    await create_systemd("systemd_timer", "/bin/sh ./job.sh", "disabled")
    assert not target.scheduled and 'Persistent=false' in target.timer.read_text()
    await button("编辑配置").click()
    await expect(page.get_by_role("combobox", name="工作负载类型")).to_be_disabled()
    await expect(page.get_by_label("错过后补跑")).not_to_be_checked()
    await button("取消").click()
    await page.set_viewport_size({"width": 390, "height": 844})
    assert await page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    await button("启用计划").click()
    await expect(page.get_by_text("启用计划成功", exact=True)).to_be_visible(timeout=15000)
    before = target.triggers
    await button("立即触发").click()
    await expect(page.get_by_text("立即触发成功", exact=True)).to_be_visible(timeout=15000)
    assert target.triggers == before + 1 and target.scheduled
    await button("停用计划").click()
    await expect(page.get_by_text("停用计划成功", exact=True)).to_be_visible(timeout=15000)
    assert not target.scheduled
    await button("编辑配置").click()
    await page.get_by_role("combobox", name="期望状态").select_option("enabled")
    await button("保存配置").click()
    await button("预览部署").click()
    stop_count = target.stop_job
    target.fault = 'after_enable'
    await button("确认部署").click()
    await expect(page.get_by_text("已核实定时计划已停用。")).to_be_visible(timeout=15000)
    assert not target.scheduled and not target.autostart and target.running and target.stop_job == stop_count
    target.running = False
    await button("预览部署").click()
    target.fault = 'after_enable_unconfirmed'
    await button("确认部署").click()
    await expect(page.get_by_text("无法确认定时器已停用", exact=False)).to_be_visible(timeout=15000)
    assert target.scheduled and target.running and target.stop_job == stop_count
    target.fault = None
    target.running = False
    await remove_systemd()
    print("M6 Chrome service and timer workflows passed")

    # A full uninstall may succeed remotely while the reply is lost. A retry
    # must verify absence, never issue a second remove against the same path.
    endpoint = 'servers/' + server['id']
    target.username = 'ops'
    await call(endpoint, dict(username='ops', use_sudo=True), 'PATCH')
    await page.goto(url + "/#/" + endpoint)
    await open_deletion(page, server)
    declaration = page.get_by_label("原服务器已销毁，无法执行卸载")
    confirmation = page.get_by_label("输入完整服务器名称以确认")

    async def expect_stale():
        async with page.expect_response(lambda r: r.request.method == "DELETE" and r.url.endswith(endpoint)) as response:
            await button("确认彻底删除").click()
        stale = await response.value
        assert stale.status == 409
        details = (await stale.json())["error"]["details"]
        assert details["reason"] == "preview_stale" and details["action"] == "preview_again"
        await expect(page.get_by_text("服务器删除范围已变化，请重新预览", exact=False)).to_be_visible()
        await open_deletion(page, server)
        await expect(declaration).not_to_be_checked()
        await expect(confirmation).to_have_value("")
        await expect(button("确认彻底删除")).to_be_disabled()

    await confirmation.fill(server["name"])
    server = await call(endpoint, dict(name="renamed"), "PATCH")
    await expect_stale()
    await confirmation.fill(server["name"])
    await declaration.check()
    path = await draft('systemd_service', 'running', dict(exec_start='/bin/sh ./job.sh'))
    await expect_stale()
    await button("取消").click()
    print("M6 stale server deletion preview and fresh confirmation passed")
    await deploy()

    target.fault = "hold_logs"
    logs_request = asyncio.create_task(call(path + "/logs", method="GET"))
    try:
        await asyncio.wait_for(target.log_started.wait(), 5)
        await button("彻底删除").click()
        await expect(page.get_by_role("dialog").get_by_text("服务器正在执行其他操作", exact=False)).to_be_visible()
        await confirmation.fill(server["name"])
        await declaration.check()
        await expect(button("确认彻底删除")).to_be_disabled()
        await button("取消").click()
    finally:
        target.allow_logs.set()
        await logs_request
    print("M6 busy deletion preview during a log read passed")

    async def delete():
        operation = await submit_deletion(api, server, secret=target.password)
        for _ in range(300):
            receipt = await call('server-deletions/' + operation, method='GET')
            if receipt['status'] != 'running':
                return receipt
            await asyncio.sleep(.05)
        raise AssertionError('server deletion timeout')

    n = target.calls.count('remove')
    target.fault = 'lost_remove'
    failed = await delete()
    assert failed['status'] == 'failed' and failed['items'][0]['result'] == 'unknown', failed
    assert not target.dir.exists() and not target.unit.exists()
    assert (await call(endpoint, method='GET'))['deletion']['operation_id'] == failed['operation_id']
    assert (await delete()) == dict(status='succeeded', result='uninstalled')
    assert target.calls.count('remove') == n + 1 and not list((target.root / 'tmp').iterdir())
    await call(path, method='GET', want=404)
    print('M6 non-root sudo command checks and lost removal receipt recovery passed')

    # The new registration must not need the deleted server's redaction history.
    old_id = server['id']
    server = await call('servers', dict(name='again', host=LOOPBACK, port=target.port, username='ops',
                        use_sudo=True, auth_type='password', ssh_secret=target.password, monitor_enabled=False), want=201)
    assert server['id'] != old_id
    fresh = await call('workloads', dict(server_id=server['id'], slug='demo', name='New', type='binary',
                       template_name='demo', desired_state='running', spec_json=dict(executable='bin/app'),
                       env_json={'PRIVATE': 'fresh-secret'}), want=201)
    path = 'workloads/' + fresh['id']
    target.message = 'fresh failure fresh-secret'
    target.fault = 'publish'
    failed = await deploy(False)
    for output in (failed['output'], (await call(path + '/logs', method='GET'))['content']):
        assert 'fresh failure' in output and 'fresh-secret' not in output
        assert 'fixture' not in output and 'hidden-value' not in output and 'untagged' not in output
    target.message = 'fresh success'
    await deploy()
    assert (await call(path + '/logs?lines=1', method='GET'))['content'].strip() == 'fresh success'
    n = target.calls.count('remove')
    target.fault = 'lost_remove'
    await action('remove', {'remove_mode': 'full'}, False)
    endpoint = 'servers/' + server['id']
    assert await delete() == dict(status='succeeded', result='uninstalled')
    assert target.calls.count('remove') == n + 1
    print('M6 single removal receipt recovery by retry and server deletion passed')
    print('M6 same-slug journal isolation after server deletion passed')


async def main():
    with tempfile.TemporaryDirectory() as base:
        root = Path(base)
        key = secrets.token_hex(32)
        async with backend(root, key) as url, async_playwright() as pw:
            target = Target(root / 'target')
            await target.launch()
            try:
                api = await pw.request.new_context(base_url=url + '/api/v1/', extra_http_headers={'Authorization': 'Bearer ' + key})
                browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
                try:
                    page = await browser.new_page()
                    page.set_default_timeout(6000)
                    await exercise(root, target, api, page, url, key)
                finally:
                    await browser.close()
            finally:
                await target.stop_listening()


if __name__ == '__main__':
    asyncio.run(main())
