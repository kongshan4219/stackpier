"""Playwright acceptance against an isolated, packaged StackPier Linux site."""
import argparse
import asyncio
from contextlib import asynccontextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import secrets
import ssl

import asyncssh
from playwright.async_api import async_playwright, expect

HERE = Path(__file__).resolve().parent
vm_password = runpy.run_path(str(HERE / "live-lifecycle.py"))["password"]


@asynccontextmanager
async def site(vm, binary):
    # The only host socket is a temporary loopback listener. The manager and
    # all provider fixtures run inside a network namespace with no uplink.
    scratch = "/var/tmp/spm8-ui-" + secrets.token_hex(8)
    host = "192.168.5." + vm
    async with asyncssh.connect(host, username="root", password=vm_password(), client_keys=[]) as ssh:
        async with ssh.start_sftp_client() as ftp:
            await ssh.run(f"umask 077; mkdir {scratch}", check=True)
            files = ("loopback-certificates.py", "certificate_fixture.py")
            try:
                for name in files:
                    await ftp.put(HERE / name, scratch + "/" + name)
                await ftp.put(binary, scratch + "/stackpier")
                digest = hashlib.sha256(binary.read_bytes()).hexdigest()
                await ssh.run(f"cd {scratch} && echo '{digest}  stackpier' | sha256sum -c", check=True)
                cmd = f"cd {scratch} && exec python3 -B loopback-certificates.py ./stackpier --browser"
                async with ssh.create_process(cmd) as proc:
                    line = await asyncio.wait_for(proc.stdout.readline(), 35)
                    ready = re.fullmatch("M8 browser site ready (" + scratch + "/cert-[a-z0-9_]+)\n", line)
                    if not ready:
                        raise RuntimeError("fixture startup failed: " + (await proc.stderr.read())[-800:])
                    work = ready[1]

                    async def read(name):
                        async with ftp.open(work + "/" + name, "rb") as f:
                            return await f.read()

                    async def mark(name, on=True):
                        path = work + "/" + name
                        if on:
                            async with ftp.open(path, "wb"):
                                pass
                        else:
                            await ftp.remove(path)

                    try:
                        data = json.loads(await read("site.json"))
                        async with ssh.forward_local_port("127.0.0.1", 0, "127.0.0.1", data["port"]) as listener:
                            url = "http://127.0.0.1:" + str(listener.get_port())
                            print("Testing VM", vm, digest, url, flush=True)
                            yield url, data, read, mark
                    finally:
                        await mark("close")
                        result = await proc.wait(timeout=30)
                        print(result.stdout, flush=True)
                        if result.exit_status != 0:
                            raise RuntimeError("fixture failed: " + result.stderr[-800:])
            finally:
                for name in (*files, "stackpier"):
                    if await ftp.exists(scratch + "/" + name):
                        await ftp.remove(scratch + "/" + name)
                await ftp.rmdir(scratch)


async def check(page, url, data, read, mark):
    headers = {"Authorization": "Bearer " + data["master"]}
    errors = []
    requests = []
    page.on("pageerror", lambda e: errors.append(type(e).__name__))
    page.on("request", lambda req: requests.append((req.method, req.url)))
    page.set_default_timeout(10000)
    expect.set_options(timeout=10000)

    async def get(path):
        result = await page.request.get(url + "/api/v1/" + path, headers=headers)
        assert result.ok, (path, result.status)
        text = await result.text()
        assert all(s not in text for s in (*data["tokens"], "PRIVATE KEY", data["master"]))
        return json.loads(text)["data"]

    async def clean():
        stores = await page.evaluate("JSON.stringify({local: localStorage, session: sessionStorage})")
        artifacts = [stores, await page.locator("body").inner_text(), *(v for _, v in requests)]
        for s in (*data["tokens"], "PRIVATE KEY", "BEGIN%20PRIVATE", data["key"].splitlines()[1]):
            assert not any(s in a for a in artifacts)
        assert not errors, errors
        assert not any("/deploy" in v or "/reload" in v for _, v in requests)

    def button(name):
        return page.get_by_role("button", name=name, exact=True)

    def label(name):
        if name in {"ACME 账户", "默认凭据", "指定凭据 1", "Zone 1", "操作", "状态"}:
            return page.get_by_role("combobox", name=name, exact=True)
        return page.get_by_label(name, exact=True)

    async def tab(name):
        await page.get_by_role("link", name=name, exact=True).first.click()

    async def finish(action, *, refresh=False):
        await page.wait_for_url(re.compile(r"/certificates/runs:[\da-f-]+$"))
        run_id = page.url.split(":")[-1]
        if refresh:
            await page.reload()
        for _ in range(150):
            item = await get("certificate-runs/" + run_id)
            if item["status"] not in ("pending", "running"):
                break
            await asyncio.sleep(.2)
        assert item["action"] == action and item["status"] == "succeeded", (action, item["status"], item["reason"])
        print("UI", action, run_id[:8], item["status"], item["stage"], item["reason"], flush=True)
        await clean()
        return item

    async def verify(identity):
        cert = await get("certificates/" + identity)
        version = cert["current_version"]
        directory = cert["directory_name"]
        assert cert["paths"]["directory"] == "/tmp/data/cert/" + directory
        prefix = f"app/data/cert/{directory}/"
        leaf = await read(prefix + "cert.pem")
        chain = await read(prefix + "fullchain.pem")
        assert leaf + await read(prefix + "chain.pem") == chain
        fp = hashlib.sha256(ssl.PEM_cert_to_DER_cert(leaf.decode())).hexdigest()
        assert version["fingerprint_sha256"].replace(":", "").lower() == fp
        assert cert["not_after"] == version["not_after"] and cert["directory_state"] == "consistent"
        print("disk", directory, version["number"], fp[:16], cert["not_after"], flush=True)
        return cert, chain

    await page.goto(url)
    await page.locator("#access-key").fill(data["master"])
    await button("验证密钥").click()
    await tab("证书管理")
    await expect(button("导入证书")).to_be_visible()
    assert not await get("certificates") and not await get("servers") and not await get("workloads")

    # Hide one receipt after the server has committed. The only permitted
    # follow-up is a GET by idempotency key.
    async def drop(route):
        result = await route.fetch()
        assert result.status == 202
        await route.abort()

    await page.route("**/api/v1/certificates/import", drop, times=1)
    await button("导入证书").click()
    await label("证书名称").fill("Imported site")
    await label("完整证书链 PEM").fill(data["pem"])
    await label("私钥 PEM").fill(data["key"])
    await button("预览导入").click()
    await button("确认导入").click()
    item = await finish("import", refresh=True)
    assert sum(m == "POST" and u.endswith("/certificates/import") for m, u in requests) == 1
    assert any("/certificate-requests/" in u for _, u in requests)
    await tab("查看证书")
    cert, chain = await verify(item["certificate_id"])
    assert chain == data["pem"].encode()

    await button("复制私钥路径").click()
    assert await page.evaluate("navigator.clipboard.readText()") == cert["paths"]["private_key"]
    async with page.expect_download() as download:
        await button("下载公开链").first.click()
    public = await download.value
    assert public.suggested_filename == "fullchain.pem"
    assert (await public.path()).read_bytes() == chain

    await tab("Cloudflare 凭据")
    for token, zone in zip(data["tokens"], ("example.com", "example.net")):
        await button("新增凭据").click()
        await label("凭据名称").fill("DNS " + zone)
        await label("API Token").fill(token)
        await button("保存凭据").click()
        row = page.get_by_role("row").filter(has_text="DNS " + zone)
        await row.get_by_role("button", name="验证凭据").click()
        await expect(row).to_contain_text("Token 有效")
        await row.get_by_role("button", name="查看 Zone").click()
        await expect(page.get_by_role("dialog")).to_contain_text(zone)
        await button("返回").click()
        await clean()
    await tab("ACME 账户")
    await button("注册账户").click()
    await label("账户名称").fill("CA test")
    await label("邮箱").fill("m8@example.org")
    await label("我已阅读并同意服务条款").check()
    await button("确认注册").click()
    registration = await finish("account_register")
    assert registration["account_id"]
    await tab("检查设置")
    hour = label("每日检查时间（上海时间）")
    await expect(hour).to_have_value("02:00")
    await hour.fill("04:17")
    await button("保存设置").click()
    await expect(page.get_by_text("检查设置已保存")).to_be_visible()
    assert (await get("certificate-settings"))["check_time"] == "04:17"
    await tab("证书")
    await button("申请证书").click()
    await label("证书名称").fill("Multi SAN")
    await label("主域名").fill("example.com")
    await label("同时申请泛域名").check()
    await label("附加域名").fill("api.example.net")
    await label("ACME 账户").select_option(value=registration["account_id"])
    await label("默认凭据").select_option(label="DNS example.com")
    await button("按 Zone 指定凭据").click()
    await label("指定凭据 1").select_option(label="DNS example.net")
    await label("Zone 1").select_option(label="example.net")
    await button("预览申请").click()
    await expect(page.get_by_role("dialog")).to_contain_text("*.example.com")
    await expect(page.get_by_role("dialog")).to_contain_text("example.net · Zone 已核实")
    assert json.loads(await read("stats.json"))["orders"] == 0
    await button("确认申请").click()
    issued = await finish("issue", refresh=True)
    cid = issued["certificate_id"]
    first, _ = await verify(cid)
    assert set(first["current_version"]["domains"]) == {"example.com", "*.example.com", "api.example.net"}
    assert first["auto_renew"]
    await tab("查看证书")
    await expect(button("强制续签")).to_be_enabled()
    await clean()

    async def capture(name):
        await page.evaluate("document.fonts.ready")
        assert await page.evaluate("document.documentElement.scrollWidth <= innerWidth"), name
        if os.getenv("STACKPIER_CERT_EVIDENCE"):
            await page.screenshot(path=str(Path(os.environ["STACKPIER_CERT_EVIDENCE"]) / (name + ".png")),
                                  full_page=True, animations="disabled")

    await capture("detail")
    await page.set_viewport_size({"width": 390, "height": 844})
    await capture("narrow")
    await page.set_viewport_size({"width": 1440, "height": 900})

    async def confirm(action, verb):
        await button(action).click()
        await button("预览" + verb).click()
        await button("确认" + verb).click()

    await mark("deny-cleanup")
    await confirm("强制续签", "续签")
    renewal = await finish("renew", refresh=True)
    assert renewal["cleanup_state"] == "pending" and renewal["reason"] == "cleanup_failed"
    second, _ = await verify(cid)
    assert second["current_version_id"] != first["current_version_id"]
    await mark("deny-cleanup", False)
    await button("重试DNS 清理").click()
    await page.wait_for_url(lambda v: not v.endswith(renewal["id"]) and "/runs:" in v)
    retry = await finish("retry")
    assert retry["parent_run_id"] == renewal["id"]
    stats = json.loads(await read("stats.json"))
    assert stats["orders"] == stats["finalized"] == 2
    assert stats["created"] == stats["deleted"] == 6 and stats["shared"] == 2
    await tab("查看证书")
    await button("恢复版本").and_(page.locator(":enabled")).first.click()
    await button("预览恢复").click()
    await button("确认恢复").click()
    await finish("restore")
    restored, _ = await verify(cid)
    assert restored["current_version_id"] == first["current_version_id"] and not restored["auto_renew"]
    await tab("查看证书")
    for action, verb, enabled in (("开启自动续签", "开启", True), ("暂停自动续签", "暂停", False),
                                  ("开启自动续签", "开启", True)):
        await confirm(action, verb)
        await expect(button("暂停自动续签" if enabled else "开启自动续签")).to_be_visible()
        assert (await get("certificates/" + cid))["auto_renew"] is enabled
    await tab("全部执行记录")
    await expect(label("证书 ID")).to_have_value(cid)
    await label("操作").select_option(value="renew")
    await label("状态").select_option(value="succeeded")
    await label("起始时间").fill("2020-01-01T00:00")
    await label("结束时间").fill("2099-12-31T23:59")
    await expect(page.locator('a[href$="' + renewal["id"] + '"]').first).to_be_visible()
    await tab("证书")
    await expect(page.get_by_text("Multi SAN").first).to_be_visible()
    await capture("list")
    await page.locator('a[href$="' + cid + '"]').first.click()
    await button("彻底删除").click()
    await button("预览彻底删除").click()
    await label("输入完整目录名以确认").fill("wrong")
    await expect(button("确认彻底删除")).to_be_disabled()
    await label("输入完整目录名以确认").fill("example.com")
    await button("确认彻底删除").click()
    await finish("delete", refresh=True)
    assert [item["id"] for item in await get("certificates")] == [cert["id"]]
    assert len(await get("cloudflare/credentials")) == 2 and len(await get("certificate-accounts")) == 1
    await clean()
    print("M8 same-site browser checks passed")


async def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--authorized-vm", required=True, choices=("211", "213"))
    parser.add_argument("binary", type=Path)
    args = parser.parse_args()
    if not __debug__ or not args.binary.is_file():
        raise SystemExit("Requires assertions and a packaged Linux binary")
    async with site(args.authorized_vm, args.binary.resolve()) as (url, data, read, mark):
        async with async_playwright() as pw:
            browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            context = await browser.new_context(permissions=["clipboard-read", "clipboard-write"],
                                                viewport={"width": 1440, "height": 900})
            try:
                await check(await context.new_page(), url, data, read, mark)
            finally:
                await context.close()
                await browser.close()


if __name__ == "__main__":
    asyncio.run(main())
