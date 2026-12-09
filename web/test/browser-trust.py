#!/usr/bin/env python3
# /// script
# requires-python = ">=3.10"
# dependencies = ["playwright>=1.49,<2", "asyncssh>=2.20,<3"]
# ///
"""WF-01 / WF-02 · 从 web/ 目录运行 uv run --script test/browser-trust.py

准备：仓库根目录 go.mod 所需的 Go、Node >=22.12、在 web/ 运行 npm ci 安装的依赖、
Chrome（或 --chromium PATH）。uv 按脚本声明安装 Python 依赖。构建显式启用 Node 的
--experimental-strip-types，使 22.12 也能加载 vite.config.ts。
默认用例要求页面显式重信。当前服务器详情仅显示指纹差异，缺少重信入口时退出 1。
uv run --script test/browser-trust.py --api-confirm 可单独验证重信合同及后续页面探测。
uv run --script test/browser-trust.py --monitor-offline 验证在线探测 → 后台采集失败 → 页面离线及最近错误。

每次从当前源码构建，独占随机临时目录、数据库、主密钥、Chrome 上下文、回环端口和 SSH 密钥。
正常结束、断言失败和 Ctrl+C 都会关闭夹具并删除本轮目录，可直接重跑。若进程被强杀，
按启动输出核对后端 PID 的可执行路径、Chrome 的 --user-data-dir（本轮目录/profile），
停止仍在运行的本轮进程后，仅删除该目录。
"""

import argparse
import asyncio
from contextlib import AsyncExitStack
import os
from pathlib import Path
import re
import secrets
import sys
import tempfile
import traceback
from urllib.parse import quote

# Keep fixture bytecode out of the shared checkout.
sys.dont_write_bytecode = True
for env_name in ('DEBUG', 'DEBUG_FILE', 'PWDEBUG'):
    os.environ.pop(env_name, None)

from playwright.async_api import TimeoutError as BrowserTimeout, async_playwright, expect

from browser_trust_fixture import LOOPBACK, backend, ssh_host


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def button(scope, name):
    return scope.get_by_role('button', name=name, exact=isinstance(name, str))


async def click_request(page, control, url, status, method='POST'):
    async with page.expect_response(lambda r: r.url == url and r.request.method == method) as result:
        await control.click()
    response = await result.value
    check(response.status == status, f'{method} {url} 返回 {response.status}，期望 {status}')
    return await response.json()


async def login(page, origin, key):
    response = await page.request.get(origin + '/api/v1/health', max_redirects=0)
    check(response.status == 200 and (await response.json())['data']['status'] == 'ok',
          '本轮实例健康检查失败。')
    await page.goto(origin + '/')
    check(page.url == origin + '/', '访问入口发生跳转。')
    dialog = page.get_by_role('dialog', name='输入访问密钥')
    await expect(dialog).to_be_visible()
    await expect(button(dialog, '浏览只读演示')).to_have_count(0)
    await dialog.locator('[name=key]').fill('invalid-wf01')
    verify = origin + '/api/v1/auth/verify'
    submit = button(dialog, '验证密钥')
    await click_request(page, submit, verify, 401, 'GET')
    await dialog.locator('[name=key]').fill(key)
    check((await click_request(page, submit, verify, 200, 'GET'))['data']['valid'] is True,
          '本轮主密钥验证失败。')
    await expect(button(page, '退出会话')).to_be_visible()


async def register(page, origin, host, name):
    await page.get_by_role('navigation', name='主导航').get_by_role('link', name='服务器', exact=True).click()
    await button(page, '新建服务器').click()
    form = page.get_by_role('dialog', name='新建服务器')
    root = '/opt/' + name
    for field, value in [('name', name), ('host', LOOPBACK), ('port', str(host.port)),
                         ('username', 'wf01'), ('ssh_secret', host.password), ('managed_root', root)]:
        await form.locator(f'[name={field}]').fill(value)
    await form.locator('[name=monitor_enabled]').uncheck()
    servers = origin + '/api/v1/servers'
    data = (await click_request(page, button(form, '保存服务器'), servers, 201))['data']
    check((data['host'], data['port'], data['managed_root'], data['monitor_enabled']) ==
          (LOOPBACK, host.port, root, False), '本轮服务器登记与准备的夹具不一致。')
    server_id = quote(data['id'], safe='')
    await page.wait_for_url(f'{origin}/#/servers/{server_id}')
    detail = page.get_by_role('region', name='服务器详情')
    await expect(detail.get_by_role('heading', name=name, exact=True)).to_be_visible()
    return detail, servers + '/' + server_id


async def visible_fact(scope, label, value):
    term = scope.get_by_text(label, exact=True).and_(scope.locator('dt'))
    definition = term.locator('xpath=following-sibling::dd[1]')
    await expect(definition).to_be_visible()
    await expect(definition).to_have_text(value)


async def probe_ok(page, detail, url, fp, version):
    body = await click_request(page, button(detail, '同步探测'), url + '/probe', 200)
    data = body['data']
    check((data['status'], data['host_key_fingerprint'], data['os_info']) ==
          ('online', fp, 'WF01 ' + version), '探测回执的状态、指纹或系统信息不符。')
    await expect(detail.get_by_text('在线', exact=True)).to_be_visible()
    await visible_fact(detail, 'SSH 主机指纹（SHA-256）', fp)
    await visible_fact(detail, '操作系统', 'WF01 ' + version)
    await expect(detail.get_by_role('alert')).to_have_count(0)


async def ui_confirm(page, detail, trust_url):
    action = button(detail, re.compile('信任|重信'))
    try:
        await action.wait_for(timeout=4000)
    except BrowserTimeout:
        raise RuntimeError('页面已显示指纹冲突，服务器详情缺少显式重新信任入口。') from None
    try:
        async with page.expect_response(lambda r: r.url == trust_url and r.request.method == 'POST') as result:
            await action.click()
        response = await result.value
    except BrowserTimeout:
        raise RuntimeError('发现重信入口，尚未观察到确认请求。请按该版本实际的确认交互核对用例。') from None
    payload = response.request.post_data_json
    check(isinstance(payload, dict) and payload.keys() == {'confirm_change'} and payload['confirm_change'] is True,
          '页面重信请求未按合同仅提交布尔 confirm_change=true。')
    check(response.status == 200, f'页面重信返回 HTTP {response.status}')
    return (await response.json())['data']


async def workflow(page, origin, key, host, api_confirm):
    print('检查生产入口、401 和本轮主密钥，登记专用 SSH 端点。', flush=True)
    await login(page, origin, key)
    old = await host.present_key('A')
    detail, url = await register(page, origin, host, 'wf01-' + secrets.token_hex(6))
    headers = {'Authorization': 'Bearer ' + key}
    trust = url + '/trust-host-key'
    submitted = []
    page.on('request', lambda req: submitted.append(req.method) if req.url == trust else None)

    print('首次探测保存 A，二次探测复用 A。', flush=True)
    await probe_ok(page, detail, url, old, 'A')
    await probe_ok(page, detail, url, old, 'A')
    new = await host.present_key('B')
    check(new != old, '夹具两枚公钥意外相同。')
    count = host.probes
    print('保持 SSH 端口，换为 B，核对 409、两枚指纹及离线状态。', flush=True)
    mismatch = (await click_request(page, button(detail, '同步探测'), url + '/probe', 409))['error']
    check(mismatch['code'] == 'SSH_HOSTKEY_MISMATCH' and
          mismatch['details'].get('expected_fingerprint') == old and
          mismatch['details'].get('observed_fingerprint') == new, '409 指纹或错误码不符。')
    alert = detail.get_by_role('alert')
    await visible_fact(alert, '已保存指纹', old)
    await visible_fact(alert, '本次检测指纹', new)
    await expect(detail.get_by_text('离线', exact=True)).to_be_visible()
    await visible_fact(detail, 'SSH 主机指纹（SHA-256）', old)

    refused = await page.request.post(trust, headers=headers, data={'confirm_change': False}, max_redirects=0)
    check(refused.status == 400 and (await refused.json())['error']['code'] == 'VALIDATION_ERROR',
          '后端未拒绝 confirm_change=false。')
    stored = await page.request.get(url, headers=headers, max_redirects=0)
    check(stored.status == 200 and (await stored.json())['data']['host_key_fingerprint'] == old,
          '显式重信前，已存指纹被改写。')
    check(host.probes == count and not submitted, '冲突后发生了探测命令或自动重信请求。')

    if api_confirm:
        print('合同验证：从 API 显式重信 B，再从页面重新探测。', flush=True)
        accepted = await page.request.post(trust, headers=headers, data={'confirm_change': True}, max_redirects=0)
        check(accepted.status == 200, f'显式重信接口返回 HTTP {accepted.status}')
        trusted = (await accepted.json())['data']
        await page.reload()
    else:
        print('从页面显式确认重信 B，再从页面重新探测。', flush=True)
        trusted = await ui_confirm(page, detail, trust)
    check(trusted['host_key_fingerprint'] == new, '重信回执未返回 B。')
    await visible_fact(detail, 'SSH 主机指纹（SHA-256）', new)
    await probe_ok(page, detail, url, new, 'B')
    await page.reload()
    await visible_fact(detail, 'SSH 主机指纹（SHA-256）', new)
    await expect(detail.get_by_text('在线', exact=True)).to_be_visible()
    check(host.probes > count, '重信后夹具未收到新的探测命令。')
    check(submitted == ([] if api_confirm else ['POST']), '页面重信请求次数或方法不符。')


async def monitor_offline(page, origin, key, host):
    await login(page, origin, key)
    fp = await host.present_key('A')
    detail, url = await register(page, origin, host, 'wf02-' + secrets.token_hex(6))
    await probe_ok(page, detail, url, fp, 'A')
    error_label = detail.get_by_text('最近连接错误', exact=True)
    await expect(error_label).to_have_count(0)
    # A probe failure can persist the very same last_error as the monitoring worker.
    extra_probes = asyncio.Event()
    page.on('request', lambda req: extra_probes.set() if req.url == url + '/probe' else None)
    print('UI 探测 HTTP 200、在线；关闭本轮 SSH 监听及连接，再启用监控。', flush=True)
    await host.take_offline()
    await button(detail, '编辑服务器').click()
    form = page.get_by_role('dialog', name='编辑服务器')
    await form.locator('[name=monitor_enabled]').check()
    await form.locator('[name=monitor_interval_sec]').fill('5')
    saved = (await click_request(page, button(form, '保存服务器'), url, 200, 'PATCH'))['data']
    check(saved['monitor_enabled'] is True and saved['monitor_interval_sec'] == 5 and
          saved['status'] == 'online' and not saved['last_error'], '启用监控后未得到预期的在线基线。')
    await visible_fact(detail, '监控采集', '每 5 秒采集')

    # Only reload/read from here: a second manual probe would itself mark the server offline.
    started = asyncio.get_running_loop().time()
    while True:
        async with page.expect_response(lambda r: r.url == url and r.request.method == 'GET') as result:
            await page.reload()
        response = await result.value
        check(response.status == 200, f'刷新服务器详情返回 HTTP {response.status}')
        data = (await response.json())['data']
        if data['status'] == 'offline':
            break
        check(data['status'] == 'online', '等待后台采集期间服务器进入了非预期状态。')
        await asyncio.sleep(2)

    error = data['last_error']
    check(error == 'failed to connect to remote ssh server', '离线详情缺少本轮的 SSH 连接错误。')
    await expect(detail.get_by_text('离线', exact=True)).to_be_visible()
    await expect(error_label).to_be_visible()
    await expect(error_label.locator('..')).to_have_text('最近连接错误 ' + error)
    check(not extra_probes.is_set(), 'SSH 下线后页面另发了探测，无法归因于后台监控。')
    elapsed = asyncio.get_running_loop().time() - started
    print(f'启用监控后 {elapsed:.1f}s：详情 GET 200 / offline；页面最近连接错误：{error}', flush=True)


async def run(args):
    scenario = 'wf02' if args.monitor_offline else 'wf01'
    with tempfile.TemporaryDirectory(prefix=f'stackpier-{scenario}-') as directory:
        root = Path(directory)
        print(f'本轮临时目录 {root}', flush=True)
        key = secrets.token_hex(32)
        async with AsyncExitStack() as stack:
            host = await stack.enter_async_context(ssh_host())
            origin = await stack.enter_async_context(backend(root, key))
            pw = await stack.enter_async_context(async_playwright())
            launch = {'executable_path': args.chromium} if args.chromium else {'channel': 'chrome'}
            context = await pw.chromium.launch_persistent_context(root / 'profile', headless=not args.headed,
                                                                  viewport={'width': 1440, 'height': 960}, **launch)
            stack.push_async_callback(context.close)
            page = await context.new_page()
            page.set_default_timeout(12_000)
            if args.monitor_offline:
                try:
                    await asyncio.wait_for(monitor_offline(page, origin, key, host), timeout=90)
                except asyncio.TimeoutError:
                    raise RuntimeError('WF-02 在 90 秒内未完成后台监控离线验收。') from None
                summary = 'WF-02 真实后台监控离线反馈'
            else:
                await workflow(page, origin, key, host, args.api_confirm)
                summary = 'API 显式重信 + 页面重新探测（合同验证）' if args.api_confirm else 'WF-01 页面重信闭环'
    print('通过：' + summary)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument('--api-confirm', action='store_true', help='单独验证重信接口和页面恢复')
    modes.add_argument('--monitor-offline', action='store_true', help='WF-02：真实后台采集失败与页面离线反馈（限 90 秒）')
    parser.add_argument('--headed', action='store_true', help='显示浏览器窗口')
    parser.add_argument('--chromium', type=Path, help='指定 Chrome/Chromium 可执行文件')
    try:
        asyncio.run(run(parser.parse_args()))
    except KeyboardInterrupt:
        sys.exit(130)
    except Exception as exc:
        # Playwright call logs can include field values. Report only test-owned messages or a location.
        frames = [f for f in traceback.extract_tb(exc.__traceback__)
                  if Path(f.filename).resolve().parent == Path(__file__).resolve().parent]
        frame = frames[-1]
        diagnostic = str(exc) if type(exc) is RuntimeError else type(exc).__name__
        sys.exit(f'失败 · {Path(frame.filename).name}:{frame.lineno} {frame.name} · {diagnostic}')
