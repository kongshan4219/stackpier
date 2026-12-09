"""WF-04 browser scenario for an already prepared, uniquely owned two-host run."""

from contextlib import ExitStack
from importlib import import_module
import re
import time
from urllib.parse import quote

# Share the environment worker protocol (including its long-lived per-run locks).
env = import_module('browser-env')
Refused = env.Refused

# systemd supplies TRIGGER_* on timer activation. A direct service start can run
# this same script but its output cannot qualify without the timer and its time.
SCRIPT = '''#!/usr/bin/env python3
import os
from pathlib import Path
import time

boot_id = Path('/proc/sys/kernel/random/boot_id').read_text().strip()
value = Path('smoke-data/message.txt').read_text().strip()
print('stackpier-offline', os.environ.get('TRIGGER_UNIT', 'none'), boot_id,
      os.environ.get('TRIGGER_TIMER_MONOTONIC_USEC', '0'), time.monotonic_ns() // 1000,
      os.environ['INVOCATION_ID'], value, flush=True)
'''


def offline_message(content, timer, start, end):
    boot_id, lower = start
    end_boot, upper = end
    if boot_id != end_boot or upper <= lower:
        raise Refused('目标机重启或离线窗口无效。')
    pattern = re.compile(r'(?:^|: )(stackpier-offline ' + re.escape(timer + ' ' + boot_id) +
                         r' (\d+) (\d+) [a-f0-9]{32} smoke-v1)$', re.MULTILINE)
    for match in pattern.finditer(content):
        if lower < int(match[2]) <= int(match[3]) < upper:
            return match[1]
    raise Refused(f'日志缺少窗口内的计划执行。boot={boot_id}，窗口=({lower}, {upper}) 微秒。')


def run_offline_timer(smoke, password):
    page = smoke.page
    with ExitStack() as stack:
        api, target = (env.Peer(stack, host, smoke.run, password) for host in (env.API, env.TARGET))
        a, b = (peer.call('status') for peer in (api, target))
        token = a['token']
        if not (token and b['token'] == token and b['phase'] == 'reserved' and
                a['phase'] == 'ready' and a['service'] == 'active' and a.get('healthy')):
            raise Refused('两机所有权或临时实例状态不符。')

        smoke.create('timer')
        page.get_by_role('button', name='编辑配置', exact=True).click()
        form = page.get_by_role('region', name='编辑期望配置')
        form.locator('[name="script_content"]').fill(SCRIPT)
        form.get_by_role('button', name='保存配置', exact=True).click()
        page.get_by_text('配置已保存。通过部署将变更应用到目标服务器。', exact=True).wait_for()
        smoke.step('部署每分钟计划 ' + smoke.slug('timer'))
        smoke.action('timer', 'deploy', '部署')
        observed = page.locator('.workloads-states section').filter(has=page.get_by_role('heading', name='观测'))
        observed.get_by_text('已启用', exact=True).wait_for()

        smoke.step('停止本轮控制实例，等待目标机独立调度')
        api.call('pause', token=token)
        try:
            api.call('offline-check', token=token)
            start = target.call('target-clock', token=token)
            # One calendar minute plus systemd's default 60 s AccuracySec and margin.
            time.sleep(135)
            end = target.call('target-clock', token=token)
            api.call('offline-check', token=token)
        finally:
            api.call('resume', token=token)

        smoke.step('恢复后从同一工作负载读取目标机 journal')
        page.reload()
        if page.url != smoke.workload_url('timer'):
            raise Refused('恢复后工作负载地址发生变化。')
        page.get_by_role('heading', name=smoke.slug('timer'), exact=True).wait_for()
        workload_id = smoke.workload_ids['timer']
        endpoint = f'http://{env.API}:18082/api/v1/workloads/{quote(workload_id, safe="")}/logs?'
        with page.expect_response(lambda r: r.request.method == 'GET' and r.url.startswith(endpoint)) as fetched:
            page.get_by_role('button', name='读取日志', exact=True).click()
        if fetched.value.status != 200:
            raise Refused(f'恢复后读取日志返回 HTTP {fetched.value.status}。')
        logs = fetched.value.json()['data']
        if logs['workload_id'] != workload_id:
            raise Refused('恢复后日志回执的工作负载 ID 不符。')
        timer = 'stackpier-' + smoke.slug('timer') + '.timer'
        message = offline_message(logs['content'], timer, start, end)
        page.locator('.workloads-logs pre').filter(has_text=message).wait_for()
        print(f'.213 单调时钟窗口 ({start[1]}, {end[1]}) 微秒，工作负载 {workload_id}\n{message}', flush=True)
