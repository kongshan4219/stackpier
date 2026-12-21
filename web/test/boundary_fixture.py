"""M6 cross-resource checks on packaged, isolated managers and loopback SSH."""
import asyncio
from contextlib import AsyncExitStack
import importlib.util
import os
from pathlib import Path
import secrets
import shutil
import tempfile

from playwright.async_api import async_playwright, expect
from browser_trust_fixture import LOOPBACK, backend, build, template_dir


def fixture(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


concurrency = fixture("loopback-concurrency")
templates = fixture("browser-templates")


class Lab:
    def __init__(self, root, manager, pw, browser, stack):
        self.root, self.manager, self.pw, self.browser, self.stack = root, manager, pw, browser, stack
        self.key = secrets.token_hex(32)
        self.db = root / "data/trust.db"
        self.session = AsyncExitStack()

    @property
    def folder(self):
        return template_dir(self.root)

    async def start(self, *, crash=False, backup_destination=False, denied_webhook=False):
        self.url = await self.session.enter_async_context(
            backend(self.root, self.key, binary=self.manager, graceful=not crash, crash=crash,
                    backup_destination=backup_destination, denied_webhook=denied_webhook))
        self.api = await self.pw.request.new_context(
            base_url=self.url + "/api/v1/", extra_http_headers={"Authorization": "Bearer " + self.key})
        self.session.push_async_callback(self.api.dispose)

    async def page(self, path):
        page = await self.browser.new_page()
        self.session.push_async_callback(page.close)
        page.set_default_timeout(6000)
        await page.goto(self.url)
        await page.get_by_placeholder("输入 master_key").fill(self.key)
        await page.get_by_role("button", name="验证密钥", exact=True).click()
        await expect(page.locator('a[href="#/workloads"]:visible').first).to_be_visible()
        await page.goto(self.url + "/#/" + path)
        return page

    async def call(self, path, data=None, method="POST", want=200, **kwargs):
        r = await self.api.fetch(path, method=method, data=data, timeout=15000, **kwargs)
        body = await r.json()
        assert r.status == want, (path, r.status, body.get("error", {}).get("code"),
                                  body.get("error", {}).get("details", {}).get("reason"))
        return body.get("data", body.get("error"))

    async def get(self, path):
        return await self.call(path, method="GET")

    async def poll(self, path, expected):
        for _ in range(350):
            item = await self.get(path)
            if item["status"] not in ("pending", "running"):
                assert item["status"] == expected, (path, item["status"], item.get("error_code"),
                                                     item.get("reason"), item.get("error_details"))
                return item
            await asyncio.sleep(.05)
        raise TimeoutError(path)

    async def operation(self, op="scan", expect_status="completed", name="demo"):
        item = await self.call(f"project-templates/{name}/" + op, want=202)
        return await self.poll("template-operations/" + item["operation_id"], expect_status)

    async def scan(self, value, name="demo"):
        folder = template_dir(self.root, name)
        folder.mkdir(exist_ok=True)
        (folder / "app").write_text(value)
        op = await self.operation(name=name)
        assert op["counts"]["registered"] == 1
        return (await self.get(f"project-templates/{name}/versions"))[0]["version"]

    async def host(self, name, count=1):
        host = concurrency.Fleet(self.root / name, count, self.db)
        host.third.set()
        await host.launch()
        self.stack.push_async_callback(host.stop_listening)
        await self.register(host)
        return host

    async def register(self, host):
        host.server = await self.call("servers", dict(name=host.root.name, host=LOOPBACK, port=host.port,
            username="root", auth_type="password", ssh_secret=host.password, monitor_enabled=False), want=201)
        host.path = "servers/" + host.server["id"]

    async def draft(self, host, i=1, name="demo", want=201, **changes):
        app = host.apps[f"app{i}"]
        spec = dict(server_id=host.server["id"], name=app.dir.name, slug=app.dir.name, type="binary",
                    template_name=name, desired_state="running", spec_json=dict(executable="app"))
        spec.update(changes)
        draft = await self.call("workloads", spec, want=want)
        if want != 201:
            return draft
        app.path = "workloads/" + draft["id"]
        return app

    async def preview(self, app):
        return await self.call(app.path + "/deploy-preview")

    async def action(self, app, name="deploy", data=None, status="succeeded"):
        if name == "deploy" and data is None:
            plan = await self.preview(app)
            assert not plan["conflicts"] and plan.get("deploy_token"), plan.get("conflicts")
            data = dict(deploy_token=plan["deploy_token"])
        task = await self.call(app.path + "/actions/" + name, data, want=202)
        return await self.poll("tasks/" + task["task_id"], status)


async def run_cases(*cases, backup_destination=False, denied_webhook=False):
    requested = os.getenv("M6_CASE")
    if requested and requested not in {case.__name__ for case in cases}:
        raise ValueError("Unknown case " + requested)
    with tempfile.TemporaryDirectory() as base:
        binary = build(Path(base))
        async with async_playwright() as pw:
            browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            for case in cases:
                if requested and requested != case.__name__:
                    continue
                root = Path(base) / case.__name__
                root.mkdir()
                async with AsyncExitStack() as stack:
                    lab = Lab(root, shutil.copy2(binary, root), pw, browser, stack)
                    stack.push_async_callback(lab.session.aclose)
                    await lab.start(backup_destination=backup_destination, denied_webhook=denied_webhook)
                    await case(lab)
            await browser.close()
