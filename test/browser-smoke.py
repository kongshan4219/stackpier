#!/usr/bin/env python3
# /// script
# requires-python = ">=3.10"
# dependencies = ["playwright>=1.49,<2", "paramiko>=3,<6"]
# ///
"""隔离实例 Chromium 验收。uv run --no-project --with playwright --with paramiko test/browser-smoke.py --run RUN

环境端先将 test/mapping-source 放在 .211 后端可执行文件旁，命名为
stackpier-smoke-input。message.txt 初始为 smoke-v1，重部署阶段使用 smoke-v2，.213 备好 busybox:1.37.0。
每轮使用独立 RUN。失败后保留现场，同一 RUN 加 --cleanup-only 可回收。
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
from pathlib import Path

TEST = Path(__file__).resolve().parent
ORIGIN = 'http://192.168.5.211:18082'
HOST = '192.168.5.213'
KINDS = {'binary': 'binary', 'service': 'systemd_service',
         'compose': 'docker_compose', 'timer': 'systemd_timer'}
VERSION = '1.0.0'
TASK_MS = 240_000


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
            field(form, 'mapping_file').fill('stackpier-smoke-input/message.txt:smoke-data/message.txt')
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
        p.get_by_role('heading', name=slug, exact=True).wait_for()

    def deploy(self, kind):
        self.create(kind)
        p = self.page
        workload_url = p.url
        self.step('部署 ' + self.slug(kind))
        button(p, '部署').click()
        receipt = p.locator('.workloads-notice').filter(has_text='操作已受理')
        self.task_success(receipt, '部署')
        receipt.get_by_role('link').click()
        row = p.get_by_role('row').filter(has=text(p, self.target(kind)))
        text(row, '已确认').wait_for()
        p.goto(workload_url)
        observed = p.locator('.workloads-states section').filter(has=p.get_by_role('heading', name='观测'))
        text(observed, '已启用' if kind == 'timer' else '运行中').wait_for()
        if kind == 'timer':
            button(p, '立即触发').click()
            self.task_success(receipt, '立即触发')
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

    def task_success(self, receipt, action):
        notice = receipt.filter(has_text=action + ' ·')
        notice.locator('.badge').filter(has_text=re.compile('^(成功|失败)$')).wait_for(timeout=TASK_MS)
        if text(notice, '失败').count():
            raise SmokeError(f'{action}任务失败，任务 ID={notice.locator("a .mono").inner_text()}')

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
        receipt = p.locator('.workloads-notice').filter(has_text='操作已受理')
        for kind in KINDS:
            self.nav('工作负载')
            link(p.get_by_role('main'), self.slug(kind)).click()
            if kind == 'binary':
                button(p, '重启').click()
                self.task_success(receipt, '重启')
                self.expect_log(kind, 'smoke-v1')
            self.step('重新部署 ' + self.slug(kind))
            button(p, '重新部署').click()
            self.task_success(receipt, '部署')
            if kind == 'timer':
                button(p, '立即触发').click()
                self.task_success(receipt, '立即触发')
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
    parser.add_argument('--cleanup-only', action='store_true', help='按同一 run 的服务器、slug 和完整路径回收')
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
            if not args.cleanup_only:
                smoke.upload()
                for kind in KINDS:
                    smoke.deploy(kind)
                smoke.check_storage()
                smoke.redeploy()
            smoke.cleanup(args.cleanup_only)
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
