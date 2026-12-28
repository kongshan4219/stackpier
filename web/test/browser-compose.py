"""Packaged M6 Compose on loopback SSH/SFTP. Docker is a strict in-memory CLI fixture."""
import asyncio
from contextlib import closing
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import sqlite3
import subprocess
import tempfile
from unittest.mock import patch

from playwright.async_api import async_playwright, expect
from browser_trust_fixture import BACKEND, LOOPBACK, backend, template_dir

spec = importlib.util.spec_from_file_location('projects', Path(__file__).with_name('browser-binary.py'))
projects = importlib.util.module_from_spec(spec)
spec.loader.exec_module(projects)
PROJECT = 'stackpier-demo'
IMAGES = {'local:platform': 'sha256:' + 'a' * 64, 'db': 'sha256:' + 'b' * 64,
          PROJECT + '-migrate': 'sha256:' + 'c' * 64}


class Target(projects.Target):
    def __init__(self, root):
        super().__init__(root)
        extension = BACKEND / 'internal/workload/driver/project_compose.py'
        exec(compile(extension.read_bytes(), str(extension), 'exec'), vars(self.runtime))
        self.invoke_cli = self.runtime.docker
        self.runtime.docker = self.docker
        self.events = []
        self.containers = {}
        self.images = IMAGES.copy()
        self.engine = 'test-engine'
        self.generation = 0
        self.shared = False
        self.uncertain = False
        self.retained_volume = False

    async def respond(self, process):
        cmd = process.command or ''
        stage = re.search('/tmp/stackpier-stage-directory-[0-9a-f]+', cmd)
        if stage:
            folder = self.root / stage[0][1:]
            if 'mkdir -m 0700' in cmd:
                folder.mkdir()
            elif 'realpath -e' in cmd:
                process.stdout.write((folder / 'paths').read_bytes().decode())
            else:
                assert 'rm -rf' in cmd
                (folder / 'paths').unlink()
                folder.rmdir()
            process.exit(0)
            return
        if '/proc/self/mountinfo' in cmd and 'python3 -I -c' not in cmd:
            process.stdout.write('8:1 / /\n')
            process.exit(0)
            return
        if 'probe_client DIRECT' in cmd:
            process.stdout.write('UID=0\nDOCKER_BIN=true\nDIRECT_ENDPOINT=unix:///var/run/docker.sock\n'
                                 f'DIRECT_ENGINE={self.engine}\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nCAP_SUDO=true\n')
            process.exit(0)
            return
        if 'docker container ls -aq' in cmd:
            process.stdout.write('\n'.join(self.containers))
            process.exit(0)
            return
        if 'docker container inspect --format' in cmd:
            cid, = [cid for cid in self.containers if cid in cmd]
            process.stdout.write(json.dumps(dict(ID=cid, Mounts=self.containers[cid]['Mounts'])))
            process.exit(0)
            return
        if 'docker system dial-stdio' not in cmd:
            return await super().respond(process)
        while line := await process.stdin.readline():
            verb, endpoint, _ = line.split()
            assert verb == 'GET', 'uninstall must not delete a Docker volume'
            while (await process.stdin.readline()).strip():
                pass
            if endpoint == '/version':
                data = dict(ApiVersion='1.46')
            elif endpoint.endswith('/info'):
                data = dict(ID=self.engine)
            elif '/volumes?' in endpoint:
                data = dict(Volumes=[], Warnings=None)
            elif endpoint == '/v1.41/containers/json?all=1':
                data = [dict(Id=cid, Mounts=c['Mounts']) for cid, c in self.containers.items()]
                if self.shared:
                    data.append(dict(Id='e' * 64, Mounts=[dict(Type='volume', Name=PROJECT + '_store',
                                                              Destination='/shared', RW=False)]))
            elif '/volumes/' in endpoint:
                name = endpoint.rsplit('/', 1)[-1]
                data = dict(Name=name, Driver='local', Scope='local', Options=None, Mountpoint='/volumes/' + name)
                if endpoint.startswith('/v1.41/') and self.uncertain:
                    data = {}
            else:
                assert '/containers/json' in endpoint or '/networks?' in endpoint, endpoint
                data = []
            body = json.dumps(data)
            process.stdout.write('HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s' % (len(body), body))
        process.exit(0)

    def docker(self, args, reason='docker_unavailable', service='', **kwargs):
        assert not any('hidden-value' in x for x in args)
        if args[0] == 'info':
            return self.engine
        if args[:2] == ['compose', 'version']:
            return '2.36.0'
        if args[0] in ('network', 'volume'):
            assert args[1] == 'ls'
            return PROJECT + '_store' if self.retained_volume and args[0] == 'volume' else ''
        if args[0] == 'ps':
            return '\n'.join(self.containers)
        if args[0] == 'container':
            container = self.containers[args[-1]]
            if self.fault == 'late_mount' and self.calls[-1] == 'restart' and container['Name'] == '/db-1':
                self.fault = None
                container['Mounts'].pop()
            return json.dumps([container])
        if args[0] == 'image':
            assert args[1] == 'inspect'
            return self.images[args[-1]]
        assert args[:3] == ['compose', '-p', PROJECT], args
        index = 3
        files, env = [], []
        while args[index] in ('--project-directory', '-f', '--env-file'):
            if args[index] == '-f':
                files.append(Path(args[index + 1]))
            if args[index] == '--env-file':
                env.append(Path(args[index + 1]))
            index += 2
        op, rest = args[index], args[index + 1:]
        if op == 'ps':
            assert '--all' in rest
            return '\n'.join(json.dumps(dict(Project=PROJECT, ID=cid, Service=c['Config']['Labels']['com.docker.compose.service']))
                             for cid, c in self.containers.items())
        if files:
            assert env[0].read_text() == 'TAG=default' and "TAG='platform'" in env[1].read_text()
            source = files[0].parent.parent
            model = json.loads(files[0].read_text().replace('$TAG', 'platform'))
            services = model['services']
            for s in services.values():
                for m in s.get('volumes', []):
                    if m['type'] == 'bind':
                        m['source'] = str((files[0].parent / m['source']).resolve())
                if 'build' in s:
                    s['build']['context'] = str((files[0].parent / s['build']['context']).resolve())
        if op == 'config':
            parser = os.getenv('STACKPIER_TEST_COMPOSE')
            if parser:
                # Only the offline config subcommand reaches an actual CLI.
                # Keep the runtime's Docker environment filtering. Only replace
                # the final executable and transport with the offline parser.
                def config(argv, **options):
                    assert argv[3:5] == ['compose', '-p']
                    assert set(options['env']) == {'PATH'}
                    assert os.environ['TAG'] == 'ssh-session'
                    return subprocess.run([parser, *argv[4:]], cwd=source, check=True,
                        capture_output=True, timeout=12,
                        env={**options['env'], **{k: os.environ[k] for k in ('SYSTEMROOT', 'TEMP') if k in os.environ}})

                with patch.dict(os.environ, TAG='ssh-session'), patch.object(self.runtime.subprocess, 'run', config):
                    resolved = json.loads(self.invoke_cli(args))
                assert resolved['services']['api']['image'] == 'local:platform'
                return json.dumps(resolved)
            return json.dumps(dict(name=PROJECT, **model))
        self.events.append((op, rest))
        if self.fault == op and op != 'up':
            self.fault = None
            raise self.runtime.Refused(reason, service=service)
        if op in ('build', 'pull'):
            if self.fault == 'retag' and service == 'migrate':
                self.images['local:platform'] = 'sha256:' + 'd' * 64
                self.fault = None
            assert source != self.dir / 'project'
            assert (source / 'backend/Custom').is_file() and not (source / 'data').exists()
            assert not (source / 'state').exists() and not (source / '.env').exists()
            assert op == ('build' if 'build' in services[service] else 'pull')
        elif op == 'up':
            assert source == self.dir / 'project'
            assert (source / 'data/cache').is_dir()
            assert '--no-build' in rest and rest[rest.index('--pull') + 1] == 'never' and '--remove-orphans' in rest
            active = '-d' in rest
            if active:
                assert '--wait' in rest and rest[-2:] == ['--wait-timeout', '120']
            else:
                assert '--no-start' in rest and '--wait' not in rest
                assert not any(c['State']['Status'] == 'running' for c in self.containers.values())
            overlay = json.loads(files[1].read_text())
            if os.getenv('STACKPIER_TEST_COMPOSE'):
                checked = subprocess.run([os.environ['STACKPIER_TEST_COMPOSE'], *args[1:index], 'config', '--format', 'json'],
                                         cwd=source, check=True, capture_output=True, timeout=12,
                                         env={k: os.environ[k] for k in ('SYSTEMROOT', 'PATH', 'TEMP') if k in os.environ})
                final = json.loads(checked.stdout)['services']
                assert final['api']['volumes'][0].get('bind', {}).get('create_host_path') is not True
                assert final['api']['image'] == 'local:platform'
            self.generation += 1
            self.containers = {}
            for name, s in services.items():
                labels = overlay['services'][name]['labels']
                labels['com.docker.compose.project.config_files'] = '/tmp/' + files[1].parent.name + '/labels.json'
                labels.update({'com.docker.compose.service': name, 'com.docker.compose.oneoff': 'False',
                               'com.docker.compose.project': PROJECT})
                mounts = [dict(Type=m['type'], Source=m['source'], Destination=m['target'], RW=True, Name=PROJECT + '_store')
                          for m in s.get('volumes', [])]
                if name == 'db':
                    mounts.append(dict(Type='volume', Name='a' * 64, Destination='/cache', RW=True))
                for replica in range(1, 3 if name == 'api' else 2):
                    cid = '%064x' % (100 * self.generation + len(self.containers))
                    state = 'exited' if name == 'migrate' else 'running'
                    self.containers[cid] = dict(Id=cid, Name='/' + name + '-' + str(replica), Config=dict(Labels=labels, Env=['TOKEN=from-project']),
                        Image=self.images[s.get('image', PROJECT + '-' + name)], Mounts=mounts,
                        HostConfig=dict(RestartPolicy=dict(Name=s.get('restart', 'no'), MaximumRetryCount=0)),
                        State=dict(Status=state if active else 'created', ExitCode=0))
            first = next(c for c in self.containers.values() if c['Name'] == '/api-1')
            if self.fault == 'restarting':
                # Compose --wait succeeds, then one replica restarts before inspect.
                first['State']['Status'] = 'restarting'
                self.fault = None
            if self.fault == 'bad_policy':
                first['HostConfig']['RestartPolicy']['Name'] = 'no'
                self.fault = None
            if self.fault == 'bad_image':
                first['Image'] = 'sha256:' + '9' * 64
                self.fault = None
            if self.fault == 'bad_bind':
                first['Mounts'][0]['Destination'] = '/wrong'
                self.fault = None
            if self.fault == 'migration':
                migration, = [c for c in self.containers.values() if c['Name'] == '/migrate-1']
                migration['State'].update(Status='exited', ExitCode=17)
                self.fault = None
                raise self.runtime.Refused(reason)
            if self.fault == op:
                self.fault = None
                raise self.runtime.Refused(reason)
        elif op in ('stop', 'restart', 'start'):
            for c in self.containers.values():
                c['State']['Status'] = 'exited' if op == 'stop' else 'running'
        elif op == 'logs':
            assert rest[0:2] == ['--no-color', '--tail'] and kwargs['tail']
            return '\n'.join(c['Name'] + ' | hidden-value from-project' for c in self.containers.values()
                             if len(rest) == 3 or rest[3] == c['Config']['Labels']['com.docker.compose.service'])
        elif op == 'down':
            assert rest == ['--remove-orphans']
            self.containers.clear()
        else:
            raise AssertionError(op)
        return ''


async def exercise(root, target, api, page, url, key):
    async def call(path, data=None, method='POST', want=200):
        r = await api.fetch(path, method=method, data=data)
        body = await r.json()
        assert r.status == want, (path, r.status, body.get('error', {}))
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
    (template / 'ops').mkdir(parents=True)
    (template / 'backend').mkdir()
    (template / 'backend/Custom').write_text('FROM scratch')
    (template / 'ops/.env').write_text('TAG=default')
    model = dict(services=dict(
        api=dict(image='local:$TAG', build=dict(context='../backend', dockerfile='Custom'),
                 depends_on=dict(migrate=dict(condition='service_completed_successfully')),
                 volumes=[dict(type='bind', source='../data/cache', target='/cache', bind=dict(create_host_path=True))]),
        migrate=dict(build=dict(context='../backend', dockerfile='Custom')),
        db=dict(image='db', volumes=[dict(type='volume', source='store', target='/store')])),
        volumes=dict(store=dict(name=PROJECT + '_store')))
    file = template / 'ops/stack'
    file.write_text(json.dumps(model))
    await scan()
    template = template_dir(root)
    file = template / 'ops/stack'
    w = await call('workloads', dict(server_id=server['id'], slug='demo', name='Demo', type='docker_compose',
                   template_name='demo', desired_state='running', spec_json=dict(compose_file='ops/stack'),
                   env_json={'TAG': 'platform', 'PRIVATE': 'hidden-value'}), want=201)
    path = 'workloads/' + w['id']

    async def action(name, body=None, success=True):
        receipt = await call(path + '/actions/' + name, body, want=202)
        for _ in range(300):
            task = await call('tasks/' + receipt['task_id'], method='GET')
            assert 'hidden-value' not in json.dumps(task)
            if task['status'] in ('succeeded', 'failed'):
                assert (task['status'] == 'succeeded') == success, (task.get('error_code'), task.get('error_message'),task.get('error_details'), target.calls[-8:])
                return task
            await asyncio.sleep(.05)
        raise AssertionError('action timeout')

    async def preview():
        return await call(path + '/deploy-preview')

    async def deploy(success=True):
        p = await preview()
        assert not p['conflicts'], p['conflicts']
        return await action('deploy', {'deploy_token': p['deploy_token']}, success)

    original = file.read_bytes()
    for source, create in [('../missing', False), ('/stackpier-test-not-present-fixture', True)]:
        definition = model['services']['api']['volumes'][0]
        definition.update(source=source, bind=dict(create_host_path=create))
        file.write_text(json.dumps(model))
        await scan()
        blocked = await preview()
        assert blocked['conflicts'] and 'deploy_token' not in blocked
    definition.update(source='../data/cache', bind=dict(create_host_path=True))
    file.write_bytes(original)
    await scan()
    p = await preview()
    assert p['create_directories'] == ['data', 'data/cache'] and target.events == [] and not target.dir.exists(), p
    target.fault = 'build'
    t = await deploy(False)
    assert t['error_details']['service'] == 'api' and not target.dir.exists(), t
    assert t['error_code'] and t['error_message'] and t['error_details']['stage']
    target.fault = 'disconnect'
    lost = await deploy(False)
    # The task completion signal also requests an automatic status refresh.
    await asyncio.wait_for(target.refresh_failed.wait(), 10)
    target.fault = None
    def volume_states():
        with closing(sqlite3.connect(root / 'data/trust.db')) as db:
            return dict(db.execute('SELECT name,state FROM docker_volumes WHERE server_id=?', (server['id'],)))

    base = 'servers/' + server['id'] + '/docker-volumes'
    for method, suffix in [('GET', ''), ('POST', '/refresh'), ('DELETE', '/missing')]:
        assert (await call(base + suffix, method=method, want=404))['code'] == 'NOT_FOUND'
    assert not volume_states()
    assert len(target.containers) == 4
    generation = target.generation
    receipt = target.dir / 'state/release.json'
    original_receipt = receipt.read_bytes()
    receipt.write_text(json.dumps({**json.loads(original_receipt), 'task_id': 'wrong-attempt'}))
    assert not (await call(path + '/sync'))['deployed_revision']
    assert not volume_states()
    receipt.write_bytes(original_receipt)
    with closing(sqlite3.connect(root / 'data/trust.db')) as db:
        with db:
            db.execute("UPDATE compose_volume_attempts SET engine_id='other'")
        await call(path + '/sync', want=500)
        assert not (await call(path, method='GET'))['deployed_revision']
        assert not volume_states()
        with db:
            db.execute("UPDATE compose_volume_attempts SET engine_id=?", (target.engine,))
        db.execute("""CREATE TRIGGER fail_sample BEFORE INSERT ON compose_deployed_mounts
                      BEGIN SELECT RAISE(ABORT, 'sample write failure'); END""")
        await call(path + '/sync', want=500)
        assert not (await call(path, method='GET'))['deployed_revision']
        for table in ('compose_volume_deploy_sources', 'compose_deployed_containers', 'docker_volumes',
                      'docker_volume_roles'):
            assert db.execute('SELECT count(*) FROM ' + table).fetchone() == (0,), table
        assert db.execute('SELECT confirmed FROM compose_volume_attempts').fetchone() == (0,)
        assert db.execute('SELECT count(*) FROM recovery_version_refs').fetchone()[0] > 0
        db.execute('DROP TRIGGER fail_sample')
    recovered = await call(path + '/sync')
    assert recovered['deployed_revision'] == w['config_revision']
    assert (await call('tasks/' + lost['id'], method='GET'))['status'] == 'failed'
    assert target.generation == generation
    assert set(volume_states()) == {PROJECT + '_store', 'a' * 64}
    with closing(sqlite3.connect(root / 'data/trust.db')) as db:
        assert set(db.execute('SELECT container_id,sample_task_id FROM compose_deployed_containers')) == {
            (cid, lost['id']) for cid in target.containers}
        assert db.execute('SELECT count(*) FROM compose_deployed_mounts').fetchone() == (2,)
        assert db.execute('SELECT count(*) FROM recovery_version_refs').fetchone() == (0,)
    await call(path + '/sync')
    assert target.generation == generation
    print('M6 recovered Compose publication, container IDs, mounts and roles passed')
    assert json.loads(receipt.read_text())['service_image_ids']['api'] == IMAGES['local:platform']
    assert (target.dir / 'project/ops/.env').read_text() == 'TAG=default'
    assert set(volume_states()) == {PROJECT + '_store', 'a' * 64}
    detail = await call(path + '/sync')
    assert len(detail['compose_services'][0]['containers']) == 2
    assert detail['compose_services'][2]['containers'][0]['completed']
    await page.goto(url)
    await page.get_by_placeholder('输入 master_key').fill(key)
    button = lambda name: page.get_by_role('button', name=name, exact=True)
    await button('验证密钥').click()
    await page.locator('a[href="#/servers"]:visible').first.click()
    await page.locator('a[href="#/servers/' + server['id'] + '"]').first.click()
    await expect(page.get_by_role('region', name='主机监控')).to_be_visible()
    await expect(page.locator('a[href^="#/volumes"]')).to_have_count(0)
    await expect(page.get_by_role('region', name='Docker 卷清单')).to_have_count(0)
    await page.locator('a[href="#/workloads"]:visible').first.click()
    await page.locator('a[href="#/' + path + '"]').first.click()
    await expect(page.get_by_text('api-2', exact=True)).to_be_visible()
    await expect(page.get_by_text('已完成', exact=True)).to_be_visible()
    await expect(page.get_by_text('期望状态', exact=True).locator('..').locator('dd')).to_have_text('运行')
    observed = await page.get_by_text('最近观测', exact=True).locator('..').locator('dd').inner_text()
    with closing(sqlite3.connect(root / 'data/trust.db')) as db:
        previous, = db.execute('SELECT status FROM servers WHERE id=?', (server['id'],)).fetchone()
        with db:
            db.execute("UPDATE servers SET status='offline' WHERE id=?", (server['id'],))
        try:
            await page.reload()
            await expect(page.locator('.workload-heading').get_by_text('服务器离线', exact=True)).to_be_visible()
            await expect(page.get_by_text('暂无有效的容器观测')).to_be_visible()
            await expect(page.get_by_role('table', name='服务与容器')).to_have_count(0)
            await expect(page.get_by_text('最近观测', exact=True).locator('..').locator('dd')).to_have_text(observed)
        finally:
            with db:
                db.execute("UPDATE servers SET status=? WHERE id=?", (previous, server['id']))
    await page.reload()
    await expect(page.get_by_text('api-2', exact=True)).to_be_visible()
    await button('查看日志').click()
    logs = page.locator('pre.resources-output')
    await expect(logs).to_contain_text('db-1')
    await page.get_by_label('筛选服务').select_option(value='api')
    await expect(logs).not_to_contain_text('db-1')
    await expect(logs).to_contain_text('api-2')
    await expect(logs).not_to_contain_text('hidden-value')
    await expect(logs).not_to_contain_text('from-project')
    await page.get_by_label('筛选服务').select_option(value='')
    await expect(logs).to_contain_text('db-1')
    await page.keyboard.press("Escape")
    await expect(button("查看日志")).to_be_focused()
    for query in ('service=foreign', 'service=', 'service=api&service=db'):
        assert (await call(path + '/logs?' + query, method='GET', want=400))['code'] == 'VALIDATION_ERROR'
    for body in (dict(service='api'), dict(container='api-1')):
        await call(path + '/actions/restart', body, want=400)
    for n in (1, 2000):
        await call(path + '/logs?lines=' + str(n), method='GET')
        assert target.events[-1][1][2] == str(n)
    target.engine = 'replacement'
    await call(path + '/sync', want=422)
    previous = list(target.events)
    await call(path + '/deploy-preview', want=422)
    for verb, body in [('restart', None), ('stop', None), ('remove', dict(remove_mode='full'))]:
        r = await api.post(path + '/actions/' + verb, data=body)
        if r.status == 202:
            for _ in range(100):
                task = await call('tasks/' + (await r.json())['data']['task_id'], method='GET')
                if task['status'] == 'failed':
                    break
                await asyncio.sleep(.05)
            assert task['status'] == 'failed'
        else:
            assert r.status in (409, 422), r.status
    assert previous == target.events
    target.engine = 'test-engine'
    cid, replica = next(iter(target.containers.items()))
    replica['Config']['Healthcheck'] = dict(Test=['CMD', 'true'])
    for status, label in [(None, '未知'), ('starting', '检查中'), ('healthy', '健康'), ('unhealthy', '不健康')]:
        if status:
            replica['State']['Health'] = dict(Status=status)
        detail = await call(path + '/sync')
        first, second = detail['compose_services'][0]['containers']
        assert first['health'] == status and first['exit_code'] is None and second['health'] == 'none'
        await page.reload()
        row = page.get_by_role('row').filter(has_text='api-1')
        await expect(row.get_by_role('cell', name=label, exact=True)).to_be_visible()
        await expect(page.get_by_role('row').filter(has_text='api-2')).to_contain_text('未配置')
    del replica['Config']['Healthcheck']
    replica['State'].pop('Health')
    replica['State'].update(Status='exited', ExitCode=0)
    detail = await call(path + '/sync')
    assert not detail['compose_services'][0]['containers'][0].get('completed')
    await page.reload()
    await expect(row.get_by_role('cell', name='0', exact=True)).to_be_visible()
    await expect(row).to_contain_text('exited')
    await expect(page.get_by_role('row').filter(has_text='migrate-1')).to_contain_text('已完成')
    replica['State']['Status'] = 'running'
    fake = 'f' * 64
    target.containers[fake] = dict(replica, Id=fake)
    await call(path + '/logs?service=api', method='GET', want=409)
    assert 'deploy_token' not in await preview()
    del target.containers[fake]
    before = receipt.read_bytes()
    target.fault = 'retag'
    failed = await deploy(False)
    assert failed['error_details']['reason'] == 'image_mismatch' and receipt.read_bytes() == before
    assert target.generation == generation
    target.events.clear()
    await deploy()
    assert [e[0] for e in target.events] == ['build', 'pull', 'build', 'up'], target.events
    changed = json.loads(receipt.read_bytes())['service_image_ids']['api']
    assert changed != IMAGES['local:platform'] and changed == target.images['local:platform']
    assert all(c['Image'] == changed for c in target.containers.values() if c['Name'].startswith('/api-'))
    target.events.clear()
    for op in ('stop', 'start', 'restart'):
        await action(op)
    assert [e[0] for e in target.events] == ['stop', 'start', 'restart']

    # Same IDs and images. Neither ordinary sync nor a last-minute change
    # between the manager's check and the CLI action may authorize new mounts.
    def replica_named(name):
        return next(c for c in target.containers.values() if c['Name'] == '/' + name)

    for name, index, delta in [
            ('db-1', 0, dict(Name='different-volume')), ('db-1', 1, dict(Name='b' * 64)),
            ('db-1', 0, dict(Destination='/changed')), ('db-1', 0, dict(RW=False)),
            ('api-2', 0, dict(Source='/changed')), ('api-2', 0, dict(Type='volume'))]:
        await action('stop')
        container = replica_named(name)
        original = container['Mounts'][index]
        container['Mounts'][index] = dict(original, **delta)
        await call(path + '/sync')
        target.events.clear()
        failure = await action('start', success=False)
        assert failure['error_details']['reason'] == 'volume_mismatch' and not target.events
        container['Mounts'][index] = original
        assert (await call(path + '/sync'))['start_block_reason'] == 'release_unverified'
        await call(path + '/actions/restart', want=409)
        await deploy()
    await action('stop')
    replica_named('db-1')['Mounts'].reverse()
    await action('start')
    target.events.clear()
    target.fault = 'late_mount'
    failure = await action('restart', success=False)
    assert target.fault is None and not target.events and failure['error_details']['reason'] == 'volume_mismatch'
    assert (await call(path, method='GET'))['start_block_reason'] == 'release_unverified'
    await call(path + '/actions/start', want=409)
    await action('stop')
    await deploy()
    await action('restart')
    print('M6 Compose published mount checks for start and restart passed')
    target.fault = 'pull'
    before = receipt.read_bytes()
    await deploy(False)
    assert receipt.read_bytes() == before and (await call(path, method='GET'))['start_block_reason'] is None
    target.fault = 'build'
    ids = list(target.containers)
    target.events.clear()
    await deploy(False)
    assert list(target.containers) == ids and receipt.read_bytes() == before
    assert [event for event, args in target.events] == ['build']
    await call(path, {'desired_state': 'stopped'}, method='PATCH')
    await deploy()
    assert target.events[-2][0] == 'stop'
    await action('start')
    await call(path, {'desired_state': 'running'}, method='PATCH')
    database = model['services'].pop('db')
    declarations = model.pop('volumes')
    file.write_text(json.dumps(model))
    await scan()
    p = await preview()
    assert p['removed_services'] == [dict(service='db', container='db-1')], p
    target.fault = 'stop'
    await deploy(False)
    assert 'db' in (target.dir / 'project/ops/stack').read_text()
    before = receipt.read_bytes()
    target.fault = 'sync'
    await deploy(False)
    assert receipt.read_bytes() == before
    assert (await call(path, method='GET'))['start_block_reason'] == 'sync_incomplete'
    assert all(c['State']['Status'] != 'running' for c in target.containers.values())
    await call(path + '/logs?service=api', method='GET')
    target.shared = True
    target.fault = 'up'
    await deploy(False)
    assert receipt.read_bytes() == before
    status = await call(path, method='GET')
    assert status['synced_version'] == p['target_version'] and status['deployed_version'] == p['deployed_version']
    await page.reload()
    await expect(page.locator('.instance-versions')).to_contain_text(str(p['target_version']))
    await expect(page.locator('.instance-versions')).to_contain_text(str(p['deployed_version']))
    assert (await call(path, method='GET'))['start_block_reason'] == 'sync_incomplete'
    states = volume_states()
    assert states == {PROJECT + '_store': 'in_use', 'a' * 64: 'unused'}, states
    target.shared = False
    target.fault = 'restarting'
    failed = await deploy(False)
    assert failed['error_details']['stage'] == 'readiness'
    assert receipt.read_bytes() == before
    state = await call(path + '/sync')
    assert state['deployed_version'] == p['deployed_version']
    assert state['observed_state'] == 'failed'
    assert state['compose_services'][0]['containers'][0]['state'] == 'restarting'
    print('M6 restarting replica after Compose wait rejected without advancing release')
    await deploy()
    assert volume_states() == {PROJECT + '_store': 'unused', 'a' * 64: 'unused'}
    assert (await call(path, method='GET'))['start_block_reason'] is None
    before = receipt.read_bytes()
    target.fault = 'migration'
    failed = await deploy(False)
    assert failed['error_details']['stage'] == 'readiness'
    assert receipt.read_bytes() == before
    assert (await call(path, method='GET'))['start_block_reason'] == 'release_unverified'
    state = await call(path + '/sync')
    migration, = [s for s in state['compose_services'] if s['service'] == 'migrate']
    container, = migration['containers']
    assert container['exit_code'] == 17 and not container.get('completed')
    assert receipt.read_bytes() == before and (await call('tasks/' + failed['id'], method='GET'))['status'] == 'failed'
    await page.reload()
    failed_row = page.get_by_role('row').filter(has_text='migrate-1')
    await expect(failed_row).to_contain_text('exited')
    await expect(failed_row.get_by_role('cell', name='17', exact=True)).to_be_visible()
    await call(path + '/actions/restart', want=409)
    await call(path + '/logs?service=api', method='GET')
    await action('stop')
    model['services']['db'] = database
    model['volumes'] = declarations
    file.write_text(json.dumps(model))
    await scan()
    target.fault = 'receipt'
    await deploy()
    data = target.dir / 'project/data/cache/data.txt'
    data.write_text('retained')
    target.uncertain = True
    await action('remove', dict(remove_mode='keep_data'))
    assert set(volume_states().values()) == {'unknown'}
    target.uncertain = False
    assert data.read_text() == 'retained' and not receipt.exists()
    del model['services']['migrate']
    del model['services']['api']['build']
    del model['services']['api']['depends_on']
    file.write_text(json.dumps(model))
    await scan()
    target.events.clear()
    await deploy()
    assert [e[0] for e in target.events] == ['pull', 'pull', 'up']
    assert data.read_text() == 'retained'
    target.fault = 'lost_remove'
    await action('remove', dict(remove_mode='keep_data'), False)
    target.events.clear()
    await action('remove', dict(remove_mode='keep_data'))
    assert not target.events and data.read_text() == 'retained'
    await deploy()
    target.fault = 'lost_remove'
    await action('remove', dict(remove_mode='full'), False)
    assert not target.dir.exists()
    target.retained_volume = True
    target.events.clear()
    await action('remove', dict(remove_mode='full'))
    assert not target.dir.exists() and not target.events
    assert volume_states() == {PROJECT + '_store': 'unused', 'a' * 64: 'unused'}
    with closing(sqlite3.connect(root / 'data/trust.db')) as db:
        assert db.execute('SELECT count(DISTINCT volume_id) FROM docker_volume_mounts').fetchone() == (2,)
    print('M6 removed service, shared/unknown volume and full uninstall receipt checks passed')
    print('M6 Compose packaged Chrome / loopback SSH, SFTP, Docker CLI fixture passed')


async def main():
    with tempfile.TemporaryDirectory() as base:
        root = Path(base)
        key = secrets.token_hex(32)
        os.environ['TAG'] = 'manager-session'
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
