#!/usr/bin/env python3
# /// script
# requires-python = ">=3.10"
# dependencies = ["playwright>=1.49,<2", "paramiko>=3,<6"]
# ///
"""隔离实例 Chromium 验收。uv run --script test/browser-smoke.py --run RUN

环境端先将 test/mapping-source 放在 .211 后端可执行文件旁，命名为
stackpier-smoke-input。message.txt 初始为 smoke-v1，重部署阶段使用 smoke-v2，.213 备好 busybox:1.37.0。
每轮使用独立 RUN。监控仅在本轮服务器上临时启用；服务草稿先验证映射准备失败，再修正部署。
中断后等在途任务进入终态，用同一 RUN 加 --cleanup-only 回收。
脚本通过隔离 API 删除本轮服务器登记并在页面复查。退出后环境端可清理实例和空目录。
"""

import argparse
import hashlib
import os
import re
import subprocess
import sys
import time
import traceback
from datetime import datetime, timedelta
from pathlib import Path
from urllib.parse import parse_qs, quote, urlsplit

TEST = Path(__file__).resolve().parent
ORIGIN = 'http://192.168.5.211:18082'
HOST = '192.168.5.213'
KINDS = {'binary': 'binary', 'service': 'systemd_service',
         'compose': 'docker_compose', 'timer': 'systemd_timer'}
VERSION = '1.0.0'
TASK_MS = 240_000
FILE_MAPPING = 'stackpier-smoke-input/message.txt:smoke-data/message.txt'
# The fixture directory exists but cannot serve as a regular file. Keep the target identical.
INVALID_FILE_MAPPING = 'stackpier-smoke-input:smoke-data/message.txt'


class SmokeError(Exception):
    """Only non-secret diagnostics may be passed to this exception."""


def credentials():
    path = TEST.parent / '.agents/test-backend.local.md'
    rows = {}
    for line in path.read_text(encoding='utf-8-sig').splitlines():
        match = re.fullmatch(r'\|\s*([^|]+?)\s*\|\s*`([^`]+)`\s*\|\s*', line)
        if match:
            rows[match[1].replace('`', '')] = match[2]
    try:
        return rows['当前后端 master_key'], rows['SSH 用户'], rows['SSH 密码']
    except KeyError:
        raise SmokeError('本地凭据表缺少当前 master_key、SSH 用户或 SSH 密码。') from None


def verify_environment(run):
    """The environment helper verifies both hosts' run markers and the owned unit/PID."""
    result = subprocess.run([sys.executable, str(TEST / 'browser-env.py'), 'status', run],
                            stdin=subprocess.DEVNULL, capture_output=True, timeout=90)
    # Never relay helper output. Recovery hints from status may include the owner token.
    root = '/opt/sp-web-' + run
    required = (f'192.168.5.211 {root} phase=ready service=active health=True',
                f'{HOST} managed_root={root} phase=reserved', ORIGIN + '/')
    lines = {line.strip() for line in result.stdout.decode('utf-8', errors='replace').splitlines()}
    if result.returncode or not lines.issuperset(required):
        raise SmokeError(f'隔离环境未确认（status 返回 {result.returncode}）。核对两机 prepare 和本轮实例状态。')


def failure_location(exc):
    frames = [frame for frame in traceback.extract_tb(exc.__traceback__)
              if Path(frame.filename).resolve() == Path(__file__).resolve()]
    where = f'browser-smoke.py:{frames[-1].lineno} {frames[-1].name}' if frames else 'browser-smoke.py'
    # Only report known Playwright operation names and numeric timeout, never its call log.
    summary = str(exc) if isinstance(exc, SmokeError) else type(exc).__name__
    timeout = re.match(r'(Locator\.\w+|Page\.\w+): Timeout (\d+)ms exceeded', str(exc))
    if timeout:
        summary = f'{timeout[1]} 超时（{timeout[2]} ms）'
    return f'{where}，{summary}'


def button(scope, name):
    return scope.get_by_role('button', name=name, exact=True)


def link(scope, name):
    return scope.get_by_role('link', name=name, exact=True)


def text(scope, value):
    return scope.get_by_text(value, exact=True)


def field(scope, name):
    return scope.locator(f'[name="{name}"]')


class Smoke:
    def __init__(self, page, run):
        self.page = page
        self.run = run
        self.root = '/opt/sp-web-' + run
        self.server = 'sp-web-' + run
        self.tag = hashlib.sha256(run.encode()).hexdigest()[:10]
        self.artifact = 'heartbeat-' + self.tag
        self.server_id = None
        self.workload_ids = {}
        self.stage = '启动'

    def step(self, stage):
        self.stage = stage
        print(stage, flush=True)

    def slug(self, kind):
        return f'web-{kind}-{self.tag}'

    def target(self, kind):
        directory = f'{self.root}/workloads/{self.slug(kind)}/smoke-data'
        return directory if kind == 'compose' else directory + '/message.txt'

    def nav(self, title):
        link(self.page.get_by_role('navigation', name='主导航'), title).click()

    def login(self, key):
        self.step('首次访问和密钥验证')
        self.page.goto(ORIGIN + '/')
        if self.page.url != ORIGIN + '/':
            raise SmokeError('页面来源与隔离入口不符。')
        dialog = self.page.get_by_role('dialog', name='输入访问密钥')
        dialog.wait_for()
        if button(dialog, '浏览只读演示').count():
            raise SmokeError('页面包含开发演示入口。')
        field(dialog, 'key').fill('invalid-browser-test-key-' + self.tag)
        with self.page.expect_response(lambda response: response.url == ORIGIN + '/api/v1/auth/verify') as probe:
            button(dialog, '验证密钥').click()
        if probe.value.status != 401:
            raise SmokeError('无效密钥未收到预期的 HTTP 401。')
        dialog.wait_for()
        field(dialog, 'key').fill(key)
        button(dialog, '验证密钥').click()
        button(self.page, '退出会话').wait_for()
        self.page.reload()
        button(self.page, '退出会话').wait_for()

    def logout(self):
        self.step('退出会话并重新打开页面')
        button(self.page, '退出会话').click()
        dialog = self.page.get_by_role('dialog', name='输入访问密钥')
        dialog.wait_for()
        self.page.reload()
        dialog.wait_for()
        if field(dialog, 'key').input_value():
            raise SmokeError('退出后密钥框仍有内容。')

    def server_detail(self, user, password, cleanup):
        self.step('核对本轮服务器 ' + self.server)
        p = self.page
        self.nav('服务器')
        p.locator('.servers-header').get_by_text(re.compile(r'^共 \d+ 台服务器')).wait_for()
        existing = link(p, self.server)
        if existing.count():
            if not cleanup:
                raise SmokeError('run 已有服务器登记。请先回收，另选唯一 run 重试。')
            existing.click()
        elif cleanup:
            raise SmokeError('未找到本轮服务器登记，请环境端核对。')
        else:
            button(p, '新建服务器').click()
            form = p.get_by_role('dialog', name='新建服务器')
            for name, value in [('name', self.server), ('host', HOST), ('username', user),
                                ('managed_root', self.root), ('ssh_secret', password)]:
                field(form, name).fill(value)
            field(form, 'monitor_enabled').uncheck()
            button(form, '保存服务器').click()
        detail = p.get_by_role('region', name='服务器详情')
        detail.get_by_role('heading', name=self.server, exact=True).wait_for()
        text(detail, f'{user}@{HOST}:22').wait_for()
        text(detail, self.root).wait_for()
        self.server_id = p.url.split('#/servers/')[1]
        self.step(f'服务器 ID={self.server_id}，managed_root={self.root}')
        if not cleanup:
            button(detail, '同步探测').click()
            text(detail, '探测完成，主机信息已更新。').wait_for(timeout=120_000)
            text(detail, '在线').wait_for()

    def set_monitoring(self, enabled):
        p = self.page
        detail = p.get_by_role('region', name='服务器详情')
        detail.get_by_role('heading', name=self.server, exact=True).wait_for()
        text(detail, self.root).wait_for()
        button(detail, '编辑服务器').click()
        form = p.get_by_role('dialog', name='编辑服务器')
        field(form, 'monitor_enabled').set_checked(enabled)
        button(form, '保存服务器').click()
        form.wait_for(state='hidden')
        detail.get_by_text(re.compile(r'^每 \d+ 秒采集$') if enabled else '已停用', exact=True).wait_for()

    def monitoring(self):
        self.step('核对在线主机最新采样与三个历史范围')
        self.set_monitoring(True)
        try:
            self.check_metrics()
        finally:
            self.set_monitoring(False)

    def check_metrics(self):
        from playwright.sync_api import expect
        p = self.page
        panel = p.get_by_role('region', name='主机监控')
        endpoint = ORIGIN + '/api/v1/servers/' + quote(self.server_id, safe='') + '/metrics'
        refresh = button(panel, '刷新监控')
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            with p.expect_response(lambda r: r.request.method == 'GET' and r.url == endpoint + '/latest') as latest:
                refresh.click()
            if latest.value.status != 200:
                raise SmokeError(f'最新采样 HTTP {latest.value.status}')
            sample = latest.value.json()['data']
            if sample is not None:
                if sample['server_id'] != self.server_id:
                    raise SmokeError('最新采样的服务器 ID 不符。')
                break
            time.sleep(2)
        else:
            raise SmokeError('启用监控后 90 秒内未读到首个样本。')

        expect(refresh).to_be_enabled()
        panel.get_by_text(re.compile(r'^最近采集 .*\d.*$')).wait_for()
        if panel.get_by_text(re.compile('样本已过期')).count():
            raise SmokeError('在线主机最近采样已过期。')
        values = (sample['cpu_percent'], 100 * sample['mem_used_bytes'] / sample['mem_total_bytes'],
                  100 * sample['disk_used_bytes'] / sample['disk_total_bytes'])
        labels = ('CPU', '内存', '根分区磁盘')
        for label, value in zip(labels, values):
            card = panel.locator('.servers-metric').filter(has=text(p, label))
            rendered = card.locator('strong').inner_text()
            # The UI rounds to one decimal percentage point.
            if not re.fullmatch(r'\d+(\.\d)?%', rendered) or abs(float(rendered[:-1]) - value) > 0.050001:
                raise SmokeError(label + ' 最新使用率与采样不符。')

        picker = panel.get_by_role('combobox', name='时间范围')
        # Switch back to the default last so each assertion sees a new request after collection.
        for label, hours, minutes in [('最近 24 小时', 24, 10), ('最近 7 天', 168, 60), ('最近 1 小时', 1, 1)]:
            with p.expect_request(lambda r: r.method == 'GET' and r.url.startswith(endpoint + '?')) as history:
                picker.select_option(label=label)
            request = history.value
            query = parse_qs(urlsplit(request.url).query)
            start, end = (datetime.fromisoformat(query[k][0].replace('Z', '+00:00')) for k in ('from', 'to'))
            if query.get('step') != [f'{minutes * 60}s'] or end - start != timedelta(hours=hours):
                raise SmokeError(label + ' 历史查询的时间窗口或汇总间隔不符。')
            response = request.response()
            if response is None or response.status != 200:
                raise SmokeError(label + ' 历史查询未取得 HTTP 200。')
            samples = response.json()['data']
            if not samples or any(point['server_id'] != self.server_id for point in samples):
                raise SmokeError(label + ' 缺少本轮服务器的历史样本。')
            text(panel, f'每 {minutes} 分钟汇总，时间为区间起点').wait_for()
            for resource in labels:
                panel.get_by_role('img', name=re.compile('^' + resource + '使用率趋势，最低')).wait_for()

    def delete_server(self, key, user):
        self.step('删除本轮服务器登记 ' + self.server)
        verify_environment(self.run)
        url = ORIGIN + '/api/v1/servers/' + self.server_id
        options = {'headers': {'Authorization': 'Bearer ' + key}, 'max_redirects': 0}
        api = self.page.context.request
        current = api.get(url, **options)
        if current.status != 200:
            raise SmokeError(f'服务器身份复查 HTTP {current.status}')
        record = current.json()['data']
        identity = (self.server_id, self.server, HOST, 22, user, self.root)
        fields = ('id', 'name', 'host', 'port', 'username', 'managed_root')
        if tuple(record.get(k) for k in fields) != identity:
            raise SmokeError('服务器身份或受管目录已改变。')
        deleted = api.delete(url, **options)
        if deleted.status != 200 or deleted.json()['data'].get('deleted') is not True:
            raise SmokeError(f'删除服务器缺少成功回执（HTTP {deleted.status}）')
        self.nav('服务器')
        self.page.locator('.servers-header').get_by_text(re.compile(r'^共 \d+ 台服务器')).wait_for()
        if link(self.page, self.server).count():
            raise SmokeError('服务器列表仍有本轮登记。')

    def upload(self):
        self.step('上传 ' + self.artifact)
        p = self.page
        self.nav('成品库')
        button(p, '上传成品').click()
        form = p.get_by_role('form', name='上传新成品')
        field(form, 'name').fill(self.artifact)
        field(form, 'version').fill(VERSION)
        field(form, 'file').set_input_files(TEST / 'binary/heartbeat.sh')
        button(form, '开始上传').click()
        link(p, f'{self.artifact}（{VERSION}）').click()
        self.check_artifact()

    def check_artifact(self):
        p = self.page
        p.get_by_role('heading', name=self.artifact, exact=True).wait_for()
        text(p, VERSION).wait_for()
        text(p, hashlib.sha256((TEST / 'binary/heartbeat.sh').read_bytes()).hexdigest()).wait_for()

    def create(self, kind):
        slug = self.slug(kind)
        self.step('创建 ' + slug)
        p = self.page
        self.nav('工作负载')
        button(p, '新建工作负载').click()
        form = p.locator('.workloads-form')
        field(form, 'server_id').select_option(self.server_id)
        field(form, 'slug').fill(slug)
        field(form, 'name').fill(slug)
        form.locator('select').filter(has=p.locator('option[value="binary"]')).select_option(KINDS[kind])
        if kind == 'binary':
            field(form, 'artifact_id').select_option(label=f'{self.artifact} · {VERSION}')
        elif kind == 'service':
            command = (TEST / 'systemd-service/exec-start.txt').read_text(encoding='utf-8').strip()
            field(form, 'exec_start').fill(command)
        elif kind == 'compose':
            field(form, 'compose_yaml').fill((TEST / 'docker-compose/compose.yaml').read_text(encoding='utf-8'))
        else:
            field(form, 'schedule_type').select_option('cron')
            field(form, 'schedule').fill('* * * * *')
            field(form, 'script_content').fill((TEST / 'systemd-timer/run.sh').read_text(encoding='utf-8'))
        if kind == 'compose':
            field(form, 'mapping_directory').fill('stackpier-smoke-input:smoke-data')
        else:
            field(form, 'mapping_file').fill(INVALID_FILE_MAPPING if kind == 'service' else FILE_MAPPING)
        with p.expect_response(lambda r: r.request.method == 'POST' and r.url == ORIGIN + '/api/v1/workloads',
                               timeout=130_000) as submitted:
            button(form, '创建配置').click()
        response = submitted.value
        if not response.ok:
            error = response.json().get('error', {})
            details = error.get('details') or {}
            code = error.get('code')
            diagnostic = code if code in ('CONFLICT', 'INTERNAL_ERROR', 'VALIDATION_ERROR', 'SSH_TIMEOUT',
                                          'SSH_AUTH_FAILED', 'SSH_CONNECT_FAILED') else '创建失败'
            if details.get('step') == 'check workload directory absent':
                diagnostic += ' / check workload directory absent（请核对受管目录及所有祖先的权限）'
            raise SmokeError(f'HTTP {response.status} {diagnostic}')
        item = response.json()['data']
        if (item['server_id'], item['slug'], item['name'], item['type']) != (self.server_id, slug, slug, KINDS[kind]):
            raise SmokeError('创建回执与本轮工作负载不符。')
        self.workload_ids[kind] = item['id']
        p.wait_for_url(self.workload_url(kind))
        p.get_by_role('heading', name=slug, exact=True).wait_for()

    def workload_url(self, kind):
        return ORIGIN + '/#/workloads/' + quote(self.workload_ids[kind], safe='')

    def action(self, kind, operation, label, expected='成功'):
        p = self.page
        if p.url != self.workload_url(kind):
            raise SmokeError('当前页面与本轮工作负载 ID 不符。')
        workload_id = self.workload_ids[kind]
        endpoint = ORIGIN + '/api/v1/workloads/' + quote(workload_id, safe='') + '/actions/' + operation
        with p.expect_response(lambda r: r.request.method == 'POST' and r.url == endpoint) as submitted:
            button(p, label).click()
        response = submitted.value
        if response.status != 202:
            raise SmokeError(f'{label}未受理（HTTP {response.status}）。')
        task = response.json()['data']
        if (task['server_id'], task['workload_id'], task['action']) != (self.server_id, workload_id, operation):
            raise SmokeError(label + '受理回执与本轮目标或动作不符。')
        task_id = task['id']
        href = '#/tasks/' + quote(task_id, safe='')
        details = p.locator(f'a[href="{href}"]')
        action_label = '部署' if operation == 'deploy' else label
        notice = p.locator('.workloads-notice').filter(has=details, has_text='操作已受理').filter(has_text=action_label + ' ·')
        badge = notice.locator('.badge').filter(has_text=re.compile('^(成功|失败)$'))
        badge.wait_for(timeout=TASK_MS)
        if badge.inner_text() != expected:
            raise SmokeError(f'{label}任务终态与预期的{expected}不符，任务 ID={task_id}')
        return notice.get_by_role('link')

    def failed_deploy(self):
        from playwright.sync_api import expect
        kind = 'service'
        self.step('核对可控部署失败并修复 ' + self.slug(kind))
        p = self.page
        receipt = self.action(kind, 'deploy', '部署', expected='失败')
        task_id = receipt.locator('.mono').inner_text()
        receipt.click()
        detail = p.get_by_role('region', name='部署任务', exact=True)
        text(detail, '失败').wait_for()
        for label, value in [('任务 ID', task_id), ('服务器 ID', self.server_id), ('工作负载 ID', self.workload_ids[kind]),
                             ('工作负载标识', self.slug(kind)), ('失败阶段', '准备与校验（prepare）'),
                             ('错误代码', 'VALIDATION_ERROR')]:
            pair = detail.locator('.resources-details > div').filter(has=text(p, label))
            expect(pair.locator('dd')).to_have_text(value)
        reason = detail.locator('.resources-details > div').filter(has=text(p, '失败原因')).locator('dd')
        reason.filter(has_text='reason=invalid_source_type').filter(has_text=self.target(kind)).wait_for()
        for label in ('开始时间', '结束时间'):
            detail.locator('.resources-details > div').filter(has=text(p, label)).locator('time[datetime]').wait_for()
        output = p.get_by_role('region', name='任务输出').locator('pre')
        output.filter(has_text=re.compile(r'\S')).wait_for()
        row = p.get_by_role('row').filter(has=text(p, self.target(kind)))
        text(row, INVALID_FILE_MAPPING).wait_for()
        text(row, '未开始').wait_for()

        p.goto(self.workload_url(kind))
        button(p, '编辑配置').click()
        form = p.get_by_role('region', name='编辑期望配置')
        mapping = field(form, 'mapping_file')
        if mapping.input_value() != INVALID_FILE_MAPPING:
            raise SmokeError('待恢复的文件映射已变化。')
        mapping.fill(FILE_MAPPING)
        button(form, '保存配置').click()
        text(p, '配置已保存。通过部署将变更应用到目标服务器。').wait_for(timeout=130_000)

    def deploy(self, kind):
        self.create(kind)
        p = self.page
        if kind == 'service':
            self.failed_deploy()
        self.step('部署 ' + self.slug(kind))
        self.action(kind, 'deploy', '部署').click()
        row = p.get_by_role('row').filter(has=text(p, self.target(kind)))
        text(row, '已确认').wait_for()
        p.goto(self.workload_url(kind))
        observed = p.locator('.workloads-states section').filter(has=p.get_by_role('heading', name='观测'))
        timer = kind == 'timer'
        initial = '已启用' if timer else '运行中'
        text(observed, initial).wait_for()
        self.step(('停用、启用计划 ' if timer else '停止、启动 ') + self.slug(kind))
        self.action(kind, 'stop', '停用计划' if timer else '停止')
        text(observed, '已停用' if timer else '已停止').wait_for()
        self.action(kind, 'start', '启用计划' if timer else '启动')
        text(observed, initial).wait_for()
        if timer:
            self.action(kind, 'trigger', '立即触发')
        self.expect_log(kind, 'smoke-v1')

    def expect_log(self, kind, version):
        p = self.page
        self.step('读取日志 ' + self.slug(kind) + ' ' + version)
        expected = 'stackpier-smoke-' + kind + ' ' + version
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            button(p, '读取日志').click()
            logs = p.locator('.workloads-logs')
            logs.get_by_text(re.compile('^本次读取最多')).wait_for()
            output = logs.locator('pre')
            if output.count():
                markers = [line for line in output.inner_text().splitlines() if f'stackpier-smoke-{kind} smoke-' in line]
                if markers and markers[-1].rstrip().endswith(expected):
                    return
            time.sleep(2)
        raise SmokeError('运行日志未出现 ' + expected)

    def storage(self):
        self.nav('服务器存储')
        picker = self.page.locator('#volume-server')
        picker.wait_for()
        if picker.input_value() != self.server_id:
            picker.select_option(self.server_id)
            self.page.wait_for_url(ORIGIN + '/#/volumes/' + self.server_id)
        link(self.page, '服务器详情').and_(self.page.locator(f'a[href="#/servers/{self.server_id}"]')).wait_for()
        inventory = self.page.get_by_role('region', name='工作负载映射目标', exact=True)
        button(inventory, '读取本地清单').wait_for()
        from playwright.sync_api import expect
        expect(button(inventory, '读取本地清单')).to_be_enabled(timeout=30_000)
        if inventory.get_by_role('alert').count():
            raise SmokeError('映射清单读取失败。')
        return inventory

    def redeploy(self):
        self.step('更新本轮映射源到 smoke-v2')
        subprocess.run([sys.executable, str(TEST / 'browser-env.py'), 'update-source', self.run], check=True)
        p = self.page
        for kind in KINDS:
            self.nav('工作负载')
            item = link(p.get_by_role('main'), self.slug(kind))
            href = '#' + urlsplit(self.workload_url(kind)).fragment
            item.and_(p.locator(f'a[href="{href}"]')).click()
            if kind == 'binary':
                self.action(kind, 'restart', '重启')
                self.expect_log(kind, 'smoke-v1')
            self.step('重新部署 ' + self.slug(kind))
            self.action(kind, 'deploy', '重新部署')
            if kind == 'timer':
                self.action(kind, 'trigger', '立即触发')
            self.expect_log(kind, 'smoke-v2')

    def check_storage(self):
        self.step('核对四个绝对路径及同步状态')
        inventory = self.storage()
        for kind in KINDS:
            row = inventory.get_by_role('row').filter(has=text(self.page, self.target(kind)))
            text(row, '已引用').wait_for()
            text(row, '已同步').wait_for()

    def remove_workload(self, kind, recovery):
        slug = self.slug(kind)
        self.step('卸载 ' + slug)
        p = self.page
        self.nav('工作负载')
        p.locator('.workloads-filters select').filter(has=p.locator('option', has_text='全部目标')).select_option(self.server_id)
        p.get_by_role('status').filter(has_text=re.compile(r'\d+ / \d+ 项工作负载')).wait_for()
        row = p.get_by_role('row').filter(has=link(p, slug))
        if recovery and not row.count():
            return
        text(row, HOST).wait_for()
        link(row, slug).click()
        p.locator('.workloads-identity').get_by_text(slug, exact=True).wait_for()
        def confirm(dialog):
            if dialog.type == 'confirm' and dialog.message.startswith(f'确认从 {self.server} 卸载「{slug}」（{slug}）？'):
                dialog.accept()
            else:
                dialog.dismiss()
        p.once('dialog', confirm)
        button(p, '卸载').click(timeout=TASK_MS)
        terminal = p.get_by_role('status').filter(has_text=re.compile('已卸载$'))
        terminal.or_(p.locator('.workloads-notice').filter(has_text='卸载 ·').get_by_text('失败', exact=True)).wait_for(timeout=TASK_MS)
        if not terminal.is_visible():
            raise SmokeError('卸载任务失败，请查看任务详情。')

    def clean_storage(self, recovery):
        inventory = self.storage()
        p = self.page
        for kind in KINDS:
            path = self.target(kind)
            self.step('回收 ' + path)
            row = inventory.get_by_role('row').filter(has=text(p, path))
            if recovery and not row.count():
                continue
            row.wait_for()
            receipt = row.get_by_text(re.compile('^(已删除|现场确认已不存在)'))
            remote = button(row, '删除远端内容')
            if remote.count():
                remote.click()
                dialog = p.get_by_role('dialog', name='删除远端内容')
                text(dialog, path).wait_for()
                text(dialog, self.server + ' · ' + HOST).wait_for()
                dialog.get_by_role('textbox').fill(path)
                button(dialog, '确认删除远端内容').click()
                receipt.wait_for(timeout=140_000)
            elif not (recovery and (receipt.count() or text(row, '仅配置').count())):
                raise SmokeError('缺少可确认的远端删除回执，请环境端核对 ' + path)
            button(row, '删除历史记录').click()
            dialog = p.get_by_role('dialog', name='删除本地历史记录')
            text(dialog, path).wait_for()
            button(dialog, '确认删除历史记录').click()
            text(inventory, path + ' · 本地历史记录已删除').wait_for()
            row.wait_for(state='detached')

    def cleanup(self, recovery):
        for kind in reversed(KINDS):
            self.remove_workload(kind, recovery)
        self.clean_storage(recovery)
        self.step('删除成品 ' + self.artifact)
        self.nav('成品库')
        self.page.locator('.resources-count').wait_for()
        item = link(self.page, self.artifact)
        if recovery and not item.count():
            return
        item.click()
        self.check_artifact()
        button(self.page, '删除成品').click()
        button(self.page, '确认删除').click()
        text(self.page, '成品已删除。').wait_for()


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--run', required=True, help='与环境端相同的 run，1–64 位 ASCII 字母、数字、下划线或连字符，以字母或数字开头')
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--cleanup-only', action='store_true', help='按同一 run 的服务器、slug 和完整路径回收')
    mode.add_argument('--offline-timer', action='store_true', help='单独验收控制实例停机期间目标机按计划执行')
    parser.add_argument('--headed', action='store_true', help='显示 Chromium 窗口')
    parser.add_argument('--chromium', type=Path, help='指定 Chromium/Chrome 可执行文件')
    args = parser.parse_args()
    if not re.fullmatch('[A-Za-z0-9][A-Za-z0-9_-]{0,63}', args.run):
        parser.error('run 格式无效')
    # Playwright debug output can include arguments to fill().
    for name in ('DEBUG', 'PWDEBUG', 'DEBUG_FILE'):
        os.environ.pop(name, None)
    try:
        from playwright.sync_api import sync_playwright
    except ImportError:
        raise SmokeError('当前 Python 缺少 Playwright。可用 uv run --script test/browser-smoke.py --run RUN。') from None
    key, user, password = credentials()
    with sync_playwright() as playwright:
        launch = {'executable_path': args.chromium} if args.chromium else {'channel': 'chrome'}
        browser = playwright.chromium.launch(**launch, headless=not args.headed)
        page = browser.new_page(viewport={'width': 1440, 'height': 1000})
        page.set_default_timeout(30_000)
        smoke = Smoke(page, args.run)
        try:
            smoke.step('登录前核对两机 run 标识、服务和健康状态')
            verify_environment(args.run)
            smoke.login(key)
            smoke.server_detail(user, password, args.cleanup_only)
            if args.offline_timer:
                sys.dont_write_bytecode = True
                from browser_offline_timer import Refused, run_offline_timer
                try:
                    run_offline_timer(smoke, password)
                except Refused as exc:
                    raise SmokeError(str(exc)) from None
            elif not args.cleanup_only:
                smoke.monitoring()
                smoke.upload()
                for kind in KINDS:
                    smoke.deploy(kind)
                smoke.check_storage()
                smoke.redeploy()
            smoke.cleanup(args.cleanup_only or args.offline_timer)
            smoke.delete_server(key, user)
            smoke.logout()
        except Exception as exc:
            # Playwright call logs and server error strings may contain form data.
            detail = failure_location(exc)
            raise SmokeError(f'{smoke.stage}：{detail}。回收参数 --run {args.run} --cleanup-only') from None
        finally:
            browser.close()
    print(f'已删除服务器 {smoke.server_id} 并退出。环境端可清理 {HOST}:{smoke.root} 和隔离实例。')


if __name__ == '__main__':
    try:
        main()
    except (Exception, KeyboardInterrupt) as exc:
        print(str(exc) if isinstance(exc, SmokeError) else '执行中断：' + failure_location(exc), file=sys.stderr)
        sys.exit(1)
