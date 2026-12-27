"""Packaged UI + authenticated loopback SSH/SFTP. No commands run on the host."""
import asyncio
import hashlib
import os
from pathlib import Path
import secrets
import shlex
import tempfile

import asyncssh
from playwright.async_api import async_playwright, expect
from browser_trust_fixture import Host, ProbeSSH, LOOPBACK, backend


class RootSSH(ProbeSSH):
    def validate_password(self, username, password):
        return username == "root" and password == self.fixture.password


def respond(root, process):
    cmd = process.command or ""
    if cmd == "LC_ALL=C id -u":
        out = "0"
    elif "STACKPIER_DIR_ABSENT" in cmd:
        out = "STACKPIER_DIR_ABSENT"
    elif "OS_PRETTY_NAME=" in cmd:
        out = "OS_PRETTY_NAME=Debian 12\nARCH=x86_64\nCPU_CORES=2\nMEM_TOTAL_BYTES=1073741824\nCAP_SYSTEMD=true\nCAP_DOCKER_COMPOSE=false"
    else:
        args = shlex.split(cmd)
        item = (root / args[-1].lstrip("/")).resolve()
        assert item.is_relative_to(root)
        if args[1] == "stat":
            st = item.stat()
            out = str(st.st_ino)
            if args[3] == "%u:%a:%F:%d:%i":
                out = "\n".join(f"0:{(root / name.lstrip('/')).stat().st_mode & 0o7777:o}:directory:{(root / name.lstrip('/')).stat().st_dev}:{(root / name.lstrip('/')).stat().st_ino}" for name in args[5:])
            elif args[3] == "%d:%i:%u:%a:%F":
                out = f"{st.st_dev}:{st.st_ino}:0:700:directory"
            elif args[3] == "%d":
                out = str(st.st_dev)
            elif args[2] == "-c":
                out += ":" + str(st.st_mtime_ns)
        elif args[1] == "mkdir":
            item.mkdir(mode=0o700)
            out = ""
        elif args[1:4] == ["rm", "-r", "--one-file-system"]:
            import shutil
            shutil.rmtree(item)
            out = ""
        elif args[1] == "chmod":
            # GNU chmod needs an extra zero to clear set-ID bits on directories.
            if args[2:] != ["--", "00755", "/html"]:
                process.exit(1)
                return
            out = ""
        elif args[1] == "sha256sum":
            out = hashlib.sha256(item.read_bytes()).hexdigest() + "  data"
        elif args[1:3] == ["cp", "--attributes-only"]:
            out = ""
        else:
            process.exit(1)
            return
    process.stdout.write(out + "\n")
    process.exit(0)


async def exercise(app, key, site, port, password, root):
    api = await app.request.new_context(base_url=site + "/api/v1/",
                                        extra_http_headers={"Authorization": "Bearer " + key})
    async def post(path, data, status=200, headers=None):
        r = await api.post(path, data=data, headers=headers)
        assert r.status == status, (path, r.status, (await r.json()).get("error"))
        return (await r.json()).get("data")

    server = await post("servers", dict(name="边缘网关", host=LOOPBACK, port=port, username="root",
                                        auth_type="password", ssh_secret=password, monitor_enabled=False,
                                        managed_root="/custom"), 201)
    endpoint = "servers/" + server["id"]
    await post(endpoint + "/probe", {})
    template = root.parent / "data/artifacts/demo/bin"
    template.mkdir(parents=True)
    (template / "app").write_bytes(b"fixture")
    scan = await post("project-templates/scan", {}, 202)
    for _ in range(100):
        result = await api.get("template-operations/" + scan["operation_id"])
        if (await result.json())["data"]["status"] == "completed":
            break
        await asyncio.sleep(.05)
    workload = await post("workloads", dict(server_id=server["id"], slug="demo", name="Demo",
                          type="binary", template_name="demo", desired_state="running",
                          spec_json=dict(executable="bin/app", args=[]), env_json={}), 201)
    files = endpoint + "/files/"
    name = "站点 'a'.conf"
    original = b"listen 80;\n"
    (root / name).write_bytes(original)
    (root / ".hidden").write_bytes(b"")
    (root / "html").mkdir()
    for mode in ("755", "0755"):
        plan = await post(files + "prepare", dict(action="chmod", path="/html", mode=mode))
        await post(files + "commit", dict(operation_id=plan["operation_id"]))
    (root / "binary").write_bytes(b"a\0b")
    await post(files + "read", {"path": "/binary"}, 400)
    req = dict(path="/" + name, action="upload", size=10)
    preview = await post(files + "prepare", req)
    headers = {"X-Operation-ID": preview["operation_id"]}
    await post(files + "upload", b"short", 400, headers)
    assert (root / name).read_bytes() == original
    await post(files + "upload", b"0123456789", 409, headers)
    read = await post(files + "read", {"path": "/" + name})
    (root / name).write_bytes(b"listen 81;\n")
    await post(files + "prepare", dict(req, action="save", version=read["version"]), 409)
    assert not list(root.glob(".stackpier-*"))
    large = b"0123456789abcdef" * (256 * 1024)
    payload = dict(path="/archive.bin", action="upload", size=len(large))
    plan = await post(files + "prepare", payload)
    ticket = {"operation_id": plan["operation_id"]}
    await post(files + "upload", large, headers={"X-Operation-ID": plan["operation_id"]})
    result = await post(files + "result", ticket)
    assert result["transferred"] == len(large) and result["status"] == "completed"
    await post(files + "read", dict(path=payload["path"]), 413)
    download = await api.post(files + "download", data=dict(path=payload["path"]))
    assert download.status == 200 and await download.body() == large
    for action, path, destination in [("move", "/archive.bin", "/new.bin"), ("delete", "/new.bin", "")]:
        preview = await post(files + "prepare", dict(path=path, action=action, destination=destination))
        await post(files + "commit", dict(operation_id=preview["operation_id"]))
        assert not (root / path[1:]).exists()
    browser = await app.chromium.launch(channel=os.getenv("STACKPIER_BROWSER"))
    try:
        page = await browser.new_page(viewport={"width": 1440, "height": 900})
        page.set_default_timeout(8000)
        await page.goto(site + "/#/" + endpoint)
        await page.get_by_placeholder("输入 master_key").fill(key)
        button = lambda name: page.get_by_role("button", name=name, exact=True)
        await button("验证密钥").click()
        await page.get_by_role("link", name="文件管理", exact=True).click()
        await expect(button(name)).to_be_visible()

        async def shot(stem):
            if folder := os.getenv("STACKPIER_FILES_EVIDENCE"):
                await page.screenshot(path=Path(folder) / (stem + ".png"), animations="disabled")

        await shot("desktop")
        await button(name).click()
        editor = page.locator(".cm-content")
        await editor.click()
        await page.keyboard.press("Control+a")
        await page.keyboard.insert_text("listen 8080;")
        await button("保存").click()
        await expect(button("确认覆盖")).to_be_visible()
        await shot("confirm")
        await button("返回").click()
        await expect(editor).to_contain_text("listen 8080;")
        await button("保存").click()
        await button("确认覆盖").click()
        await expect(page.get_by_text("已保存，未触发重启或重新部署。")).to_be_visible()
        assert (root / name).read_bytes() == b"listen 8080;"
        await button("html").click()
        await expect(page.get_by_text("目录为空，可新建或上传文件。")).to_be_visible()
        await button("根目录").click()
        await expect(button(name)).to_be_visible()
        await button("新建").click()
        await button("新建目录").click()
        await page.get_by_label("名称", exact=True).fill("中文 目录")
        await button("下一步").click()
        await button("确认新建目录").click()
        await expect(button("中文 目录")).to_be_visible()
        await page.locator('[aria-label*="深色"]').first.click()
        await expect(page.locator("html")).to_have_attribute("data-theme", "dark")
        await page.set_viewport_size({"width": 390, "height": 844})
        assert await page.locator(".fm").evaluate("e=>e.scrollWidth<=e.clientWidth")
        await shot("narrow-dark")
        await page.set_viewport_size({"width": 1440, "height": 900})
        await page.goto(site + "/#/workloads/" + workload["id"])
        await page.get_by_role("link", name="打开目录", exact=True).click()
        await expect(button("demo")).to_be_visible()
        await expect(page.get_by_role("alert")).to_be_visible()
        instance = root / "custom/workloads/demo"
        assert not instance.exists()
        (instance / "project").mkdir(parents=True)
        (instance / "state").mkdir()
        (instance / ".env").touch()
        await button("刷新目录").click()
        await expect(button("project")).to_be_visible()
        await shot("workload")
        await button("根目录").click()
        await expect(button(name)).to_be_visible()
        await page.go_back()
        await expect(button("project")).to_be_visible()
        assert not list(root.glob(".stackpier-*"))
    finally:
        await browser.close()
        await api.dispose()


async def main():
    with tempfile.TemporaryDirectory() as tmp:
        base = Path(tmp)
        root = base / "ssh"
        root.mkdir(mode=0o700)
        (root / "proc/self").mkdir(parents=True)
        (root / "proc/self/mountinfo").write_text("1 0 0:1 / / rw - tmpfs tmpfs rw\n")
        host = Host()
        key = secrets.token_hex(32)
        async with backend(base, key) as site, async_playwright() as app:
            host.listener = await asyncssh.listen(
                LOOPBACK, 0, server_factory=lambda: RootSSH(host),
                server_host_keys=[asyncssh.generate_private_key("ssh-ed25519")],
                process_factory=lambda p: respond(root, p), public_key_auth=False,
                kbdint_auth=False, config=None,
                sftp_factory=lambda channel: asyncssh.SFTPServer(channel, chroot=str(root)))
            try:
                await exercise(app, key, site, host.listener.get_port(), host.password, root)
            finally:
                await host.stop_listening()


if __name__ == "__main__":
    asyncio.run(main())
