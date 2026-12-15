"""M7 打包版控制台。临时管理端、回环 SSH 和空白测试库，不接触真实业务。"""

import asyncio
from datetime import datetime, timedelta, timezone
import hashlib
import json
import re
import struct
import asyncssh
from playwright.async_api import expect

from boundary_fixture import concurrency, run_cases
from browser_trust_fixture import LOOPBACK


DATA = b"-- isolated sample\nSELECT 1;\n"
SPEC = dict(
    schema_version=1,
    methods=[dict(id="full", name="Full", kind="paths", sources=["sample.sql"],
                  run_as="root", env_names=[], requires_running=True, container_access=False,
                  timeout_sec=120, max_bytes=1048576, max_entries=100, format_id="sample", format_version=1,
                  outputs=[dict(path="sample.sql", type="file", required=True, allow_empty=False)])],
    restore_profiles=[dict(id="init", format_id="sample", format_version=1, workload_types=["binary"],
                           compatibility="sample-v1", mode="copy_before_start", target="data",
                           owner="root", permissions=0o700)],
)


class ExportTarget(concurrency.Fleet):
    """Serve fixture bytes over the actual framed SSH transport without running a shell."""

    def __init__(self, root):
        super().__init__(root, 1)
        self.third.set()
        self.exports = []
        self.fail_next = False
        self.responses = {}
        self.errors = []
        self.on_export = None

    async def launch(self):
        # The existing project fixture serves text commands. Latin-1 also
        # round-trips each byte in the separate length-prefixed SSH frames.
        self.listener = await asyncssh.listen(
            LOOPBACK, 0, server_factory=lambda: concurrency.binary.BinaryServer(self),
            server_host_keys=[asyncssh.generate_private_key("ssh-ed25519")], encoding="latin1",
            process_factory=self.respond, public_key_auth=False, kbdint_auth=False, config=None,
            sftp_factory=lambda channel: asyncssh.SFTPServer(channel, chroot=str(self.root)))
        self.port = self.listener.get_port()

    async def respond(self, process):
        if "def do_export(" not in (process.command or ""):
            return await super().respond(process)
        try:
            size, = struct.unpack(">I", (await process.stdin.readexactly(4)).encode("latin1"))
            assert 0 < size <= 65536
            request = json.loads((await process.stdin.readexactly(size)).encode("latin1"))
            action, attempt = request["action"], request["attempt_id"]
            assert request["identity"]["server_id"] == self.server["id"]
            assert request["identity"]["slug"] == "app1"
            data = (self.apps["app1"].dir / "project/sample.sql").read_bytes()
            manifest = json.dumps([dict(path="sample.sql", type="file", size=len(data),
                                        sha256=hashlib.sha256(data).hexdigest())]).encode()
            digest = hashlib.sha256(manifest).hexdigest()
            body = b""
            response = dict(protocol=1, action=action, attempt_id=attempt, request_id=request["request_id"],
                            status="sealed", manifest_digest=digest, length=0, sha256="")
            if action == "begin":
                assert attempt not in self.exports
                self.exports.append(attempt)
                if self.on_export:
                    self.on_export()
                    self.on_export = None
                self.responses[attempt] = self.fail_next
                self.fail_next = False
            if action in ("begin", "status"):
                if self.responses[attempt]:
                    response.update(status="failed", manifest_digest="", reason="timeout")
            elif action in ("manifest", "fetch"):
                assert request["manifest_digest"] == digest
                body = manifest if action == "manifest" else data
                response.update(length=len(body), sha256=hashlib.sha256(body).hexdigest())
            elif action == "ack":
                response.update(status="acknowledged", manifest_digest="")
            else:
                raise AssertionError(action)
            header = json.dumps(response).encode()
            process.stdout.write((struct.pack(">I", len(header)) + header + body).decode("latin1"))
            process.exit(0)
        except Exception as exc:
            self.errors.append(type(exc).__name__ + " " + str(exc))
            process.exit(1)


async def source_on(lab, name):
    host = ExportTarget(lab.root / name)
    await host.launch()
    lab.stack.push_async_callback(host.stop_listening)
    await lab.register(host)
    app = await lab.draft(host, env_json={"DEMO_PASSWORD": "private-fixture-value"})
    await lab.action(app)
    (app.dir / "project/sample.sql").write_bytes(DATA + name.encode())
    return host, app.path.split("/")[-1]


async def wait_batch(lab, batch, hosts):
    for _ in range(60):
        assert not any(h.errors for h in hosts), [h.errors for h in hosts]
        result = await lab.get("backup-batches/" + batch)
        if result["status"] not in ("queued", "running"):
            return result
        await asyncio.sleep(.4)
    raise TimeoutError("batch " + batch)


async def batch_id(page, previous=None):
    await page.wait_for_url(re.compile(r"#/backups/batches:[0-9a-f-]+$"))
    if previous:
        await expect(page).not_to_have_url(previous)
    return page.url.split(":")[-1]


async def copy_and_schedule(lab, page, plan_id, hosts):
    button = lambda title: page.get_by_role("button", name=title, exact=True)
    plan_url = lab.url + "/#/backups/plans:" + plan_id
    plan_api = "backup-plans/" + plan_id
    await page.goto(plan_url)
    # Make this destination disappear *after* dispatch without touching a real mount.
    marker = lab.root / "copies/store.json"
    offline = marker.with_name("offline.json")
    hosts[0].on_export = lambda: marker.rename(offline)
    try:
        await button("立即执行").click()
        await button("确认执行").click()
        original = await batch_id(page)
        completed = await wait_batch(lab, original, hosts)
        assert completed["status"] == "partial" and completed["counts"]["succeeded"] == 2, completed["counts"]
        assert completed["archives"][0]["copies"][0]["status"] == "failed"
        await expect(page.get_by_text("缺失 1 个副本")).to_be_visible(timeout=10000)
        await page.goto(lab.url + "/#/backups/plans")
        await expect(page.get_by_role("alert").get_by_text("缺失 1 个副本")).to_be_visible()
    finally:
        if offline.exists():
            offline.rename(marker)
    await page.goto(lab.url + "/#/backups/batches:" + original)
    await button("重试复制").click()
    await button("确认重试").click()
    await expect(page.get_by_role("status").get_by_text("成功", exact=True)).to_be_visible(timeout=10000)
    copied = await lab.get("backup-batches/" + original)
    assert copied["archives"][0]["copies"][0]["status"] == "succeeded"
    assert [len(h.exports) for h in hosts] == [2, 3]
    assert sorted(i["server_id"] for i in copied["items"]) == sorted(h.server["id"] for h in hosts)
    for i in copied["items"]:
        record = await lab.get("workload-backups/" + i["backup_id"])
        assert record["server_id"] == i["server_id"] and record["workload_id"] == i["workload_id"]
        assert any(o.get("destination_id") == "second" for o in record["objects"])

    # Wait for the actual next minute. No database writes or fake browser clocks.
    await page.goto(plan_url)
    await button("停用计划").click()
    await button("确认停用").click()
    await expect(button("启用计划")).to_be_visible()
    await button("编辑计划").click()
    await page.get_by_label("五段 Cron").fill("* * * * *")
    await button("保存计划").click()
    await expect(page.get_by_role("dialog")).to_have_count(0)
    await button("启用计划").click()
    await button("确认批准").click()
    await expect(button("停用计划")).to_be_visible()
    for _ in range(75):
        scheduled = (await lab.get(plan_api)).get("last_batch_id")
        if scheduled and scheduled != original:
            break
        await asyncio.sleep(1)
    else:
        raise TimeoutError("scheduled trigger")
    result = await wait_batch(lab, scheduled, hosts)
    assert result["trigger"] == "scheduled" and result["status"] == "succeeded", result["status"]
    assert [len(h.exports) for h in hosts] == [3, 4]
    await button("停用计划").click()
    await button("确认停用").click()
    await expect(button("启用计划")).to_be_visible()
    stats = page.locator(".backup-stats")
    await expect(stats.locator("dt").filter(has_text=re.compile(r" UTC$"))).to_have_count(3)
    await expect(stats.locator("dd").filter(has_text=re.compile(r" \+08:00$"))).to_have_count(3)
    trigger = page.get_by_role("link", name="定时", exact=True)
    await expect(trigger).to_have_attribute("href", "#/backups/batches:" + scheduled)
    await trigger.click()
    await expect(page.get_by_text("定时", exact=True)).to_be_visible()
    await expect(page.get_by_text("副本 · second", exact=True)).to_be_visible()
    await page.get_by_role("link", name="查看任务").first.click()
    await expect(page.get_by_role("link", name=scheduled)).to_be_visible()
    await page.goto(plan_url)
    return result


async def disaster_recovery(lab, page, record_id, other_host):
    button = lambda title: page.get_by_role("button", name=title, exact=True)
    record_url = lab.url + "/#/backups/records:" + record_id
    await page.goto(record_url)
    await button("从备份新建").click()
    await page.get_by_role("combobox", name="兼容版本和恢复方式").select_option(index=1)
    await page.get_by_role("checkbox", name="使用灾备包中的运行配置和环境变量").check()
    await button("填写新实例").click()
    await page.get_by_role("combobox", name="服务器", exact=True).select_option(other_host["id"])
    await page.get_by_label("实例标识", exact=True).fill("disaster")
    await page.get_by_label("显示名称", exact=True).fill("灾备演练草稿")
    await expect(page.get_by_role("combobox", name="程序文件")).to_have_count(0)
    async with page.expect_request(lambda r: r.method == "POST" and r.url.endswith("/workloads")) as draft:
        await button("保存草稿").click()
    data = (await draft.value).post_data_json
    assert data["config_source"] == "disaster" and "spec_json" not in data and "env_json" not in data
    assert data["initial_backup"]["backup_id"] == record_id
    await expect(page.get_by_text("初始数据与恢复演练", exact=True)).to_be_visible()
    saved = await lab.get("workloads/" + page.url.split("/")[-1])
    assert saved["server_id"] == other_host["id"] and saved["initial_backup"]["backup_id"] == record_id

    await page.goto(lab.url + "/#/project-templates")
    async with page.expect_response("**/project-templates/*/cleanup-preview") as review:
        await button("清理历史版本").click()
    view = (await (await review.value).json())["data"]
    assert view["requires_confirmation"] and view["backup_impact"]["pending_restores"] >= 1
    await expect(page.get_by_role("dialog", name="清理历史版本")).to_be_visible()
    await button("取消").click()
    await page.goto(record_url)
    await button("从灾备包恢复模板").click()
    await page.get_by_label("新模板名称").fill("restored-sample")
    await button("预览模板").click()
    await button("确认登记").click()
    await expect(page.get_by_role("link", name="审核新模板")).to_be_visible(timeout=10000)
    assert "private-fixture-value" not in await page.locator("body").inner_text()
    restored = next(t for t in await lab.get("project-templates") if t["template_name"] == "restored-sample")
    info = await lab.get(f"project-templates/{restored['template_id']}/versions/{restored['latest_version']}/backup-definition")
    assert not info["enabled"]


async def fits(page):
    await page.set_viewport_size({"width": 390, "height": 844})
    assert await page.evaluate("""() => {
        const dialog = document.querySelector('dialog[open]:last-of-type');
        return document.documentElement.scrollWidth <= innerWidth && (!dialog ||
          (dialog.scrollWidth <= dialog.clientWidth &&
           [...dialog.querySelectorAll('.dialog-body')].every(el => el.scrollWidth <= el.clientWidth)));
    }""")
    await page.set_viewport_size({"width": 1280, "height": 800})


async def backup_console(lab):
    lab.folder.mkdir(exist_ok=True)
    (lab.folder / "stackpier-backup.json").write_text(json.dumps(SPEC), encoding="utf-8")
    version = await lab.scan("test")
    template_id = lab.folder.name
    page = await lab.page("project-templates/" + template_id)
    errors, unexpected = [], []
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.on("response", lambda r: unexpected.append((r.request.method, r.url, r.status)) if r.status >= 400 else None)
    page.set_default_timeout(10000)
    button = lambda title: page.get_by_role("button", name=title, exact=True)
    link = lambda title: page.get_by_role("link", name=title, exact=True)
    field = lambda label: page.get_by_role("dialog").get_by_label(label, exact=True)
    combo = lambda label: page.get_by_role("combobox", name=label, exact=True)
    await button("备份定义").click()
    await expect(page.get_by_text("Full · sample v1", exact=True)).to_be_visible()
    await button("启用定义").click()
    await expect(button("确认启用")).to_be_enabled()
    await fits(page)
    await button("确认启用").click()
    await expect(page.get_by_role("dialog", name="启用定义")).to_have_count(0)
    await expect(page.get_by_text("已启用", exact=True)).to_be_visible()
    await page.keyboard.press("Escape")
    await expect(button("备份定义")).to_be_focused()
    assert (await lab.get(f"project-templates/{template_id}/versions/{version}/backup-definition"))["enabled"]

    # The loopback target simulates deployment and publication. No backup script runs here.
    host, first = await source_on(lab, "loopback")
    other, second = await source_on(lab, "another")
    hosts = [host, other]
    await page.goto(lab.url + "/#/backups/plans")
    await button("新建计划").click()
    await field("计划名称").fill("夜间导出")
    # Start far from the first daily trigger while exercising the manual path.
    hour = (datetime.now(timezone.utc) + timedelta(hours=10)).hour
    await field("五段 Cron").fill(f"0 {hour} * * *")
    await combo("工作负载").select_option(first)
    await combo("备份方法").select_option("full")
    await combo("备份内容").select_option("disaster")
    await button("添加成员").click()
    await combo("工作负载").last.select_option(second)
    await combo("备份方法").nth(1).select_option("full")
    await combo("归档方式").select_option("custom")
    await page.get_by_role("checkbox", name=re.compile("^second")).check()
    await page.get_by_role("checkbox", name="blocked").check()
    await fits(page)
    await button("保存计划").click()
    await expect(page.get_by_role("heading", name="夜间导出")).to_be_visible()
    plan_id = page.url.split(":")[-1]
    plan = await lab.get("backup-plans/" + plan_id)
    assert plan["enabled"] is False and plan["rules"][0]["destination_ids"] == ["second"]
    async with page.expect_response("**/backup-plans/*/preview") as preview:
        await button("启用计划").click()
    result = await (await preview.value).json()
    assert not result.get("error") and not result["data"]["blockers"], result.get("error") or result["data"]["blockers"]
    await expect(button("确认批准")).to_be_enabled()
    await expect(page.get_by_text("备份以明文保存", exact=False)).to_be_visible()
    assert "private-fixture-value" not in await page.locator("body").inner_text()
    await fits(page)
    await button("确认批准").click()
    await expect(button("停用计划")).to_be_visible()
    other.fail_next = True
    sent = []

    async def lose_receipt(route):
        sent.append(route.request.headers["idempotency-key"])
        response = await route.fetch()
        assert response.status == (201 if route.request.url.endswith("/backup-imports") else 202)
        await route.abort()

    await page.route("**/backup-plans/*/run", lose_receipt, times=1)
    await button("立即执行").click()
    async with page.expect_response("**/backup-requests/*") as receipt:
        await button("确认执行").click()
    assert sent == [(await receipt.value).url.split("/")[-1]]
    failed_id = await batch_id(page)
    failed = await wait_batch(lab, failed_id, hosts)
    assert failed["status"] == "partial", (failed["status"], failed["counts"],
        [(i.get("reason"), [(a["stage"], a.get("reason")) for a in i["attempts"]]) for i in failed["items"]])
    assert failed["cleanup"] == "skipped"
    assert [len(h.exports) for h in hosts] == [1, 1]
    await page.reload()
    await expect(page.get_by_text("部分成功", exact=True)).to_be_visible()
    await expect(page.get_by_text("1 个成员失败")).to_be_visible()
    await expect(page.get_by_text("1 条通知未送达")).to_be_visible(timeout=10000)
    await button("重发通知").click()
    await button("确认重试").click()
    await expect(page.get_by_role("status").get_by_text("失败", exact=True)).to_be_visible(timeout=10000)
    notified = await lab.get("backup-batches/" + failed_id)
    assert notified["notifications"][0]["tries"] == 2
    assert [len(h.exports) for h in hosts] == [1, 1]
    await page.get_by_role("checkbox", name=re.compile("重试 ")).check()
    await button("重试所选成员").click()
    old_url = page.url
    await button("确认重试").click()
    retried = await wait_batch(lab, await batch_id(page, old_url), hosts)
    assert retried["status"] == "succeeded" and retried["origin_id"] == failed_id
    assert [len(h.exports) for h in hosts] == [1, 2]
    assert retried["items"][0]["workload_id"] == second
    scheduled = await copy_and_schedule(lab, page, plan_id, hosts)
    await button("删除计划").click()
    await expect(button("确认删除")).to_be_disabled()
    await page.get_by_label("输入 夜间导出 以确认").fill("夜间导出")
    await button("确认删除").click()
    await expect(button("新建计划")).to_be_visible()
    assert not await lab.get("backup-plans")

    await link("执行批次").click()
    await expect(page.get_by_role("table", name="执行批次")).to_be_visible()
    await link("存储设置").click()
    await expect(page.get_by_text("业务备份库", exact=True)).to_be_visible()
    await fits(page)
    source = next(i for i in scheduled["items"] if i["workload_id"] == first)
    await disaster_recovery(lab, page, source["backup_id"], other.server)
    await link("备份记录").click()
    await button("导入备份").click()
    await combo("项目模板").select_option(template_id)
    await expect(combo("数据格式")).to_have_value("sample · v1")
    await field("来源说明（可选）").fill("回环样本")
    await field("选择文件").set_input_files(dict(name="sample.sql", mimeType="application/octet-stream", buffer=DATA))
    await button("预览导入").click()
    await expect(button("确认导入")).to_be_enabled()
    await fits(page)
    await page.route("**/backup-imports", lose_receipt, times=1)
    async with page.expect_response("**/backup-requests/*") as receipt:
        await button("确认导入").click()
    assert len(sent) == 2 and sent[-1] == (await receipt.value).url.split("/")[-1]
    await expect(link("查看备份")).to_be_visible()
    assert "#/backups/records::" in page.url
    await page.reload()
    await link("查看备份").click()
    await expect(button("校验文件")).to_be_visible()
    record = page.url.split(":")[-1]
    endpoint = "workload-backups/" + record
    assert (await lab.get(endpoint))["size_bytes"] == len(DATA)
    await button("保护备份").click()
    await button("确认保护").click()
    await expect(button("解除保护")).to_be_visible()
    assert (await lab.get(endpoint))["protected"]
    async with page.expect_response("**/workload-backups/*/delete-preview") as preview:
        await button("删除备份").click()
    assert (await (await preview.value).json())["data"]["blockers"]
    await expect(button("确认删除")).to_be_disabled()
    await button("取消").click()
    await button("解除保护").click()
    await button("确认解除").click()
    await expect(button("保护备份")).to_be_visible()
    await button("校验文件").click()
    await button("开始校验").click()
    await expect(page.get_by_role("status").get_by_text("成功", exact=True)).to_be_visible()
    assert "#/backups/records:" + record + ":" in page.url
    await page.reload()
    await expect(page.get_by_role("status").get_by_text("成功", exact=True)).to_be_visible()
    if await button("切换深色主题").count():
        await button("切换深色主题").click()
    await fits(page)

    # Headless Chrome has no interactive system save dialog. Exercise the bounded fallback.
    await page.evaluate("window.showSaveFilePicker = undefined")
    await button("下载此备份").click()
    async with page.expect_download() as pending:
        await button("确认下载").click()
    download = await pending.value
    assert (await download.path()).read_bytes() == DATA
    await button("从备份新建").click()
    await expect(combo("兼容版本和恢复方式")).to_have_value("")
    await combo("兼容版本和恢复方式").select_option(index=1)
    await button("填写新实例").click()
    await combo("服务器").select_option(host.server["id"])
    await field("实例标识").fill("restore")
    await field("显示名称").fill("演练草稿")
    await combo("程序文件").select_option("app")
    await button("保存草稿").click()
    await expect(page.get_by_text("初始数据与恢复演练", exact=True)).to_be_visible()
    draft = "workloads/" + page.url.split("/")[-1]
    assert (await lab.get(draft))["initial_backup"]["backup_id"] == record
    await button("编辑配置").click()
    await button("清除绑定").click()
    await button("保存配置").click()
    await expect(button("编辑配置")).to_be_visible()
    await expect(page.get_by_text("初始数据与恢复演练", exact=True)).to_have_count(0)
    assert not (await lab.get(draft)).get("initial_backup")
    await page.goto(lab.url + "/#/backups/records:" + record)
    await button("删除备份").click()
    await page.get_by_label("输入 " + record + " 以确认").fill(record)
    await button("确认删除").click()
    await expect(page.get_by_role("status").get_by_text("成功", exact=True)).to_be_visible()
    assert not errors, errors
    assert not unexpected, unexpected
    print("打包版备份控制台检查通过")


if __name__ == "__main__":
    asyncio.run(run_cases(backup_console, backup_destination=True, denied_webhook=True))
