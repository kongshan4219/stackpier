"""Packaged M6 queue, version retention and third-uninstall restart on loopback."""
import asyncio
from contextlib import AsyncExitStack, closing
import importlib.util
import os
from pathlib import Path
import secrets
import shutil
import sqlite3
import tempfile

from playwright.async_api import async_playwright, expect
from browser_trust_fixture import LOOPBACK, backend, build, template_dir
from deletion_fixture import open_deletion, submit_deletion

spec = importlib.util.spec_from_file_location("binary", Path(__file__).with_name("browser-binary.py"))
binary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(binary)


class Fleet(binary.Target):
    """One SSH/SFTP endpoint and stage namespace, independent units per slug."""
    def __init__(self, root, count, db=None):
        super().__init__(root)
        self.db = db
        self.apps = {s: binary.Target(root / s, s) for s in (f"app{i+1}" for i in range(count))}
        self.third = asyncio.Event()
        self.release = asyncio.Event()
        self.hold_check = False
        self.checking = asyncio.Event()
        self.resume = asyncio.Event()
        self.trace = []

        if count >= 3:
            self.apps['app3'].before_inventory = self.check_removal
        self.prechecked = False

    async def verify_file(self, path):
        if len(self.apps) == 1:
            app = next(iter(self.apps.values()))
        else:
            # The stage name carries the task ID, independent of concurrent inspections.
            task = path.parent.name.removeprefix("stackpier-stage-").rsplit("-", 1)[0]
            with closing(sqlite3.connect(self.db.as_uri() + "?mode=ro", uri=True)) as db:
                row = db.execute("SELECT w.slug FROM tasks t JOIN workloads w ON w.id=t.workload_id "
                                 "WHERE t.id=?", (task,)).fetchone()
            assert row, task
            app = self.apps[row[0]]
        await app.verify_file(path)

    async def check_removal(self):
        # The manager inventories once during preflight and again before stop.
        if self.third.is_set():
            self.prechecked = False
        elif not self.prechecked:
            self.prechecked = True
        else:
            self.third.set()
            await asyncio.wait_for(self.release.wait(), 30)


async def exercise(root, manager, pw, browser, stack, concurrency):
    key = secrets.token_hex(32)
    limit = concurrency or 4
    a, b = Fleet(root / "alpha", 5, root / "data/trust.db"), Fleet(root / "beta", 1)
    for host in (a, b):
        await host.launch()
        stack.push_async_callback(host.stop_listening)
    session = await stack.enter_async_context(AsyncExitStack())

    async def start():
        url = await session.enter_async_context(backend(root, key, binary=manager, crash=True, concurrency=concurrency))
        api = await pw.request.new_context(base_url=url + "/api/v1/", extra_http_headers={"Authorization": "Bearer " + key})
        session.push_async_callback(api.dispose)
        return url, api

    async def call(path, data=None, method="POST", want=200):
        r = await api.fetch(path, method=method, data=data, timeout=10000)
        body = await r.json()
        assert r.status == want, (path, r.status, body.get("error", {}).get("code"))
        return body.get("data", body.get("error"))

    async def get(path):
        return await call(path, method="GET")

    async def poll(path, expected):
        for _ in range(400):
            result = await get(path)
            if result["status"] not in ("pending", "running"):
                assert result["status"] == expected, (path, result["status"], result.get("error_code"), result.get("reason"))
                return result
            await asyncio.sleep(.05)
        raise TimeoutError(path)

    async def scan(i):
        (template / "app").write_text(str(i))
        (template / "z-last").write_text(str(i))
        op = await call("project-templates/demo/scan", want=202)
        await poll("template-operations/" + op["operation_id"], "completed")
        return (await get("project-templates/demo/versions"))[0]["version"]

    async def submit(app):
        plan = await call(app.path + "/deploy-preview")
        assert not plan["conflicts"], plan["conflicts"]
        receipt = await call(app.path + "/actions/deploy", dict(deploy_token=plan["deploy_token"]), want=202)
        return "tasks/" + receipt["task_id"]

    async def deploy(app):
        return await poll(await submit(app), "succeeded")

    async def inspect_pins(status):
        t = await get(last)
        assert t["status"] == status and t["target_version"] == versions[4], t["status"]
        if status == "failed":
            assert t["error_code"] == "TASK_INTERRUPTED"
            query, owner = "recovery_version_refs WHERE workload_id=?", queued.path.split("/")[1]
        else:
            query, owner = "task_version_refs WHERE task_id=?", last.split("/")[1]
        with closing(sqlite3.connect(root / "data/trust.db")) as db:
            assert [v for v, in db.execute("SELECT version FROM " + query + " ORDER BY version", (owner,))] == versions[1:5]
        op = await call("project-templates/demo/cleanup", want=202)
        result = await poll("template-operations/" + op["operation_id"], "completed")
        assert result["cleanup_before_version"] == versions[1], result
        assert result["processed"] == (1 if status == "pending" and concurrency is None else 0), result
        for i, v in enumerate(versions):
            d = template / ".history" / str(v)
            assert (d / "version.json").is_file() and (d / ".pruned").exists() == (i == 0)
            if i:
                assert (d / "app").read_text() == str(i + 1)

    async def page_at(path):
        page = await browser.new_page()
        await page.goto(url)
        await page.get_by_placeholder("输入 master_key").fill(key)
        await page.get_by_role("button", name="验证密钥", exact=True).click()
        await expect(page.locator('a[href="#/workloads"]:visible').first).to_be_visible()
        await page.goto(url + "/#/" + path)
        return page

    url, api = await start()
    template = root / "data/artifacts/demo"
    template.mkdir()
    versions = [await scan(1)]
    template = template_dir(root)
    versions.append(await scan(2))
    for host in (a, b):
        host.server = await call("servers", dict(name=host.root.name, host=LOOPBACK, port=host.port, username="root",
                                 auth_type="password", ssh_secret=host.password, monitor_enabled=False), want=201)
        for slug, app in host.apps.items():
            draft = await call("workloads", dict(server_id=host.server["id"], name=slug, slug=slug, type="binary",
                               template_name="demo", desired_state="running", spec_json=dict(executable="app")), want=201)
            app.path = "workloads/" + draft["id"]
            app.first = await deploy(app)
    versions.extend([await scan(i) for i in (3, 4, 5)])
    workers = [b.apps["app1"], *list(a.apps.values())[:limit-1]]
    queued = a.apps["app5"]
    for app in workers + [queued]:
        app.fault = "hold"
    jobs = [await submit(app) for app in workers]
    await asyncio.wait_for(asyncio.gather(*(app.sync_started.wait() for app in workers)), 10)
    if concurrency is None:
        last = await submit(queued)
    else:
        # The cleanup reader waits on B's SSH while A commits the queued task and pins.
        b.hold_check = True
        cleanup = await call("project-templates/demo/cleanup", want=202)
        await asyncio.wait_for(b.checking.wait(), 8)
        try:
            last = await submit(queued)
            assert (await get(last))["status"] == "pending"
            with closing(sqlite3.connect(root / "data/trust.db")) as db:
                pins = db.execute("SELECT version FROM task_version_refs WHERE task_id=? ORDER BY version",
                                  (last.split("/")[1],))
                assert [v for v, in pins] == versions[1:5]
        finally:
            b.resume.set()
        cleaned = await poll("template-operations/" + cleanup["operation_id"], "completed")
        assert [item["version"] for item in cleaned["items"]] == versions[:1]
    for app, job in [(workers[0], jobs[0]), (queued, last)]:
        for action in ("stop", "restart", "remove"):
            data = {"remove_mode": "full"} if action == "remove" else None
            err = await call(app.path + "/actions/" + action, data, want=409)
            assert err["code"] == "WORKLOAD_BUSY" and err["details"]["active_task_id"] == job.split("/")[1], err
    versions.append(await scan(6))
    await inspect_pins("pending")
    assert not queued.sync_started.is_set()
    workers[0].allow_sync.set()
    await asyncio.wait_for(queued.sync_started.wait(), 10)
    for app in workers[1:]:
        app.allow_sync.set()
    for job in jobs:
        done = await poll(job, "succeeded")
        assert done["target_version"] == versions[4]
    for app in workers:
        assert (app.dir / "project/app").read_text() == "5" and app.running
    await inspect_pins("running")
    await session.aclose()
    await a.disconnect()
    queued.allow_sync.set()
    url, api = await start()
    await inspect_pins("failed")
    with closing(sqlite3.connect(root / "data/trust.db")) as db:
        assert db.execute("SELECT count(*) FROM tasks").fetchone()[0] == 6 + limit + 1
    assert (await deploy(queued))["target_version"] == versions[5]
    assert (queued.dir / "project/app").read_text() == "6"
    print(f"Concurrency {limit}, queue, v2-v5 pins, v6, cleanup, restart and manual recovery passed")

    server_path = "servers/" + a.server["id"]
    third = a.apps["app3"]
    if concurrency:
        third.fault = "lost_remove"
    a.trace.clear()
    page = await page_at(server_path)
    await open_deletion(page, a.server)
    await page.get_by_label("输入完整服务器名称以确认").fill(a.server["name"])
    async with page.expect_response(lambda r: r.request.method == "DELETE" and r.url.endswith(server_path)) as response:
        await page.get_by_role("button", name="确认彻底删除").click()
    accepted = await response.value
    assert accepted.status == 202
    op = "server-deletions/" + (await accepted.json())["data"]["operation_id"]
    await page.close()
    await asyncio.wait_for(a.third.wait(), 10)
    page = await page_at("servers")
    await expect(page.get_by_text("删除中 · 完全卸载 · 2/5")).to_be_visible()
    progress = await get(op)
    assert (progress["status"], progress["phase"], progress["completed"], progress["total"]) == ("running", "uninstall", 2, 5)
    assert [i["result"] for i in progress["items"]] == ["uninstalled"]*2 + ["running"] + ["not_started"]*2
    assert all(not a.apps[f"app{i}"].dir.exists() for i in (1, 2))
    assert all(a.apps[f"app{i}"].running for i in (3, 4, 5))
    await call(server_path, dict(name="blocked"), "PATCH", 409)
    await call(queued.path + "/actions/stop", want=409)
    await call(queued.path, dict(name="blocked"), "PATCH", 409)
    await call("workloads", dict(server_id=a.server["id"], name="blocked", slug="blocked", type="binary",
                                template_name="demo", desired_state="running", spec_json=dict(executable="app")), want=409)
    await call(server_path + "/docker-volumes/blocked", method="DELETE", want=409)
    await call(server_path, accepted.request.post_data_json, "DELETE", 409)
    assert "delete_token" not in await call(server_path + "/delete-preview")
    await page.goto(url + "/#/" + server_path)
    await expect(page.get_by_role("button", name="编辑服务器")).to_be_disabled()
    await expect(page.get_by_role("button", name="彻底删除", exact=True).filter(visible=True).and_(
        page.locator(":enabled"))).to_have_count(0)
    await expect(page.get_by_role("button", name="刷新卷清单")).to_have_count(0)
    await page.goto(url + "/#/" + queued.path)
    await expect(page.get_by_role("button", name="编辑配置")).to_be_disabled()
    await page.goto(url + "/#/workloads")
    await page.get_by_role("button", name="新建工作负载").click()
    await expect(page.locator(f'select[name=server_id] option[value="{a.server["id"]}"]')).to_be_disabled()
    assert (await get(op))["completed"] == 2
    await call(b.apps["app1"].path, dict(name="peer"), "PATCH")
    await page.close()
    if concurrency:
        a.release.set()
        failed = await poll(op, "failed")
        assert failed["completed"] == 2 and not third.dir.exists()
    await session.aclose()
    await a.disconnect()
    a.release.set()
    trace = a.trace.copy()
    url, api = await start()
    after = await get(op)
    if concurrency:
        assert after == failed
    else:
        assert after["status"] == "interrupted" and third.running
    assert [i["result"] for i in after["items"]] == ["uninstalled"]*2 + ["unknown"] + ["not_started"]*2, after
    assert after["items"][2]["reason"]
    page = await page_at(server_path)
    status = "删除失败" if concurrency else "删除中断"
    await expect(page.get_by_text(status + " · 完全卸载 · 2/5")).to_be_visible()
    await expect(page.locator("details p").filter(has_text=third.path.split("/")[1])).to_contain_text("待核实")
    assert a.trace == trace
    a.trace.clear()
    retry = await submit_deletion(api, a.server)
    assert retry != op.split("/")[1]
    receipt = await poll("server-deletions/" + retry, "succeeded")
    assert receipt == dict(status="succeeded", result="uninstalled")
    assert {s for s, _ in a.trace} == {"app3", "app4", "app5"}, a.trace
    assert [s for s, cmd in a.trace if cmd == "remove"] == (["app4", "app5"] if concurrency else ["app3", "app4", "app5"])
    assert all(not app.dir.exists() and not app.unit.exists() for app in a.apps.values())
    assert b.apps["app1"].running and (await get(b.apps["app1"].path))["deployed_version"] == versions[4]
    await call(server_path, method="GET", want=404)
    await call(op, method="GET", want=404)
    await page.close()
    print(status, "2/5, restart, recheck of last three only, successful retry and isolation passed")
    if concurrency is None:
        page = await page_at("project-templates")
        await cleanup_progress(page, root, versions, poll)
        await template_deletion(page, root, api, b, call, poll)
        await page.close()
    elif os.name == "nt":
        page = await page_at("project-templates")
        await partial_cleanup(page, root, versions, poll, b)
        await page.close()


async def partial_cleanup(page, root, versions, poll, host):
    history = template_dir(root) / ".history"
    first, partial, untouched = [history / str(v) for v in versions[1:4]]
    manifests = {p: (p / "version.json").read_bytes() for p in (first, partial, untouched)}
    host.checking.clear()
    host.resume.clear()
    host.hold_check = True
    url = page.url
    # Windows denies deletion of the open file. The other file sorts last
    # and has already been removed when the failure occurs.
    with (partial / "app").open("rb"):
        try:
            async with page.expect_response(lambda r: r.url.endswith("/" + template_dir(root).name + "/cleanup") and r.status == 202) as sent:
                await page.get_by_role("button", name="清理历史版本").click()
            oid = (await (await sent.value).json())["data"]["operation_id"]
            await asyncio.wait_for(host.checking.wait(), 8)
            await expect(page.locator(".project-progress")).to_be_visible()
            await page.goto("about:blank")
        finally:
            host.resume.set()
        result = await poll("template-operations/" + oid, "failed")
        assert [i["result"] for i in result["items"]] == ["cleaned", "incomplete", "not_started"]
        assert result["reason"] and result["processed"] == 1 and result["total"] == 3
    async with page.expect_response(lambda r: r.url.endswith("/template-operations/" + oid)):
        await page.goto(url)
    panel = page.locator(".project-progress")
    await expect(panel).to_contain_text("失败 · 1/3")
    for directory, state in zip(manifests, ("已清理", "清理未完成", "未开始")):
        await expect(panel).to_contain_text(directory.name + " · " + state)
    assert (first / ".pruned").exists() and (partial / "app").exists()
    assert not (partial / "z-last").exists() and not (partial / ".pruned").exists()
    assert (untouched / "z-last").exists() and (untouched / "app").exists()
    await page.get_by_role("button", name="关闭此结果").click()
    await page.get_by_role("button", name="清理历史版本").click()
    await expect(panel).to_contain_text("清理完成")
    for directory, manifest in manifests.items():
        assert (directory / ".pruned").exists() and (directory / "version.json").read_bytes() == manifest
    print("381, 384: actual partial body removal, closed view, same operation ID and manual recovery passed")


async def cleanup_progress(page, root, versions, poll):
    # B still uses v5. v1 was pruned in the queue test, leaving v2-v4 eligible.
    with closing(sqlite3.connect(root / "data/trust.db")) as db:
        db.execute(f"""CREATE TRIGGER interrupt_cleanup BEFORE UPDATE OF state ON template_versions
            WHEN NEW.version={int(versions[2])} AND NEW.state='pruned'
            BEGIN SELECT RAISE(ABORT,'fixture cleanup write failure'); END""")
        try:
            async with page.expect_response(lambda r: r.url.endswith("/" + template_dir(root).name + "/cleanup") and r.status == 202) as response:
                await page.get_by_role("button", name="清理历史版本").click()
            operation = (await (await response.value).json())["data"]["operation_id"]
            result = await poll("template-operations/" + operation, "failed")
            assert [i["result"] for i in result["items"]] == ["cleaned", "incomplete", "not_started"]
            await expect(page.locator(".project-progress")).to_contain_text("失败 · 1/3")
        finally:
            db.execute("DROP TRIGGER interrupt_cleanup")
    async with page.expect_response(lambda r: r.url.endswith("/template-operations/" + operation)):
        await page.reload()
    for version, label in zip(versions[1:4], ["已清理", "清理未完成", "未开始"]):
        await expect(page.locator(".project-progress")).to_contain_text(f"{version} · {label}")
    await page.get_by_role("button", name="关闭此结果").click()
    await page.get_by_role("button", name="清理历史版本").click()
    await expect(page.locator(".project-progress")).to_contain_text("清理完成")
    history = template_dir(root) / ".history"
    assert [v for v in versions if (history / str(v) / ".pruned").exists()] == versions[:4]
    print("Cleanup failure, reopening by operation ID, per-version progress and manual completion passed")


async def template_deletion(page, root, api, host, call, poll):
    app = host.apps["app1"]
    remove = await call(app.path + "/actions/remove", {"remove_mode": "full"}, want=202)
    await poll("tasks/" + remove["task_id"], "succeeded")
    folder = template_dir(root)
    template = "project-templates/demo"
    draft = dict(server_id=host.server["id"], name="new draft", slug="app1", type="binary",
                 template_name="demo", desired_state="running", spec_json=dict(executable="app"))
    button = lambda name: page.get_by_role("button", name=name, exact=True)
    for missing in (True, False):
        if missing:
            folder.rename(root / "outside")
        await page.reload()
        await button("删除模板 demo").click()
        await page.get_by_label("输入完整模板名称以确认").fill("demo")
        if missing:
            await expect(page.get_by_text("目录已缺失，仅删除管理机上的索引记录。")).to_be_visible()
            assert (await call("workloads", draft, want=409))["details"]["reason"] == "directory_missing"
            (root / "outside").rename(folder)
        else:
            w = await call("workloads", draft, want=201)
        async with page.expect_response(lambda r: r.request.method == "DELETE" and r.url.endswith("project-templates/" + folder.name)) as response:
            await button("确认删除").click()
        reply = await response.value
        assert reply.status == 409 and (await reply.json())["error"]["details"]["reason"] == "preview_stale"
        await expect(button("确认删除")).to_be_disabled()
        await expect(page.get_by_label("输入完整模板名称以确认")).to_have_count(0)
        await button("取消").click()
        assert (folder / "app").read_text() == "6"
        if not missing:
            assert "delete_token" not in await call(template + "/delete-preview")
            await call("workloads/" + w["id"], method="DELETE")
    # A fresh pair of concurrent requests must never leave a dangling draft.
    check = await call(template + "/delete-preview")
    create, delete = await asyncio.gather(api.post("workloads", data=draft), api.delete(template, data=dict(
        confirm_template_name="demo", delete_token=check["delete_token"])))
    assert create.status in (201, 409) and delete.status in (200, 409), (create.status, delete.status)
    assert create.status != 201 or delete.status != 200
    assert folder.exists() == (delete.status != 200)
    if create.status == 201:
        assert "delete_token" not in await call(template + "/delete-preview")
        await call("workloads/" + (await create.json())["data"]["id"], method="DELETE")
    if folder.exists():
        token = (await call(template + "/delete-preview"))["delete_token"]
        await call(template, dict(confirm_template_name="demo", delete_token=token), "DELETE")
    folder = template_dir(root)
    folder.mkdir()
    (folder / "app").write_bytes(b"another template")
    op = await call(template + "/scan", want=202)
    await poll("template-operations/" + op["operation_id"], "completed")
    new = await call("workloads", draft, want=201)
    assert new["id"] != app.path.split("/")[1]
    job = "tasks/" + app.first["id"]
    old = await call(job, method="GET")
    assert old["workload_id"] is None
    for field in ("template_name", "target_version", "config_revision"):
        assert old[field] == app.first[field] and old[field] is not None
    oid = await submit_deletion(api, host.server)
    await poll("server-deletions/" + oid, "succeeded")
    await call(job, method="GET", want=404)
    assert (template_dir(root) / "app").read_bytes() == b"another template"
    assert app.calls.count("remove") == 1
    print("Missing directory recovery, new template reference and concurrent deletion protection passed")


async def main():
    with tempfile.TemporaryDirectory() as base:
        binary_path = build(Path(base))
        async with async_playwright() as pw:
            browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            for limit in (None, 2):
                root = Path(base) / str(limit or "default")
                root.mkdir()
                manager = shutil.copy2(binary_path, root)
                async with AsyncExitStack() as stack:
                    await exercise(root, manager, pw, browser, stack, limit)
            await browser.close()


if __name__ == "__main__":
    asyncio.run(main())
