"""M9 packaged loopback UI regression with simulated certificate API responses."""
import asyncio
import os
from pathlib import Path
import re
import secrets
import tempfile

from playwright.async_api import async_playwright, expect
from browser_trust_fixture import backend


CERT = dict(id="cert-1", name="泛域名证书", primary_domain="example.com",
            additional_domains=["*.example.com"], key_algorithm="ec_p256",
            revision=1, source="import", directory_name="example.com",
            directory_state="consistent", validity="valid", cleanup_state="completed",
            renewal_state="disabled", not_after="2030-01-01T00:00:00Z",
            paths={"directory": "/opt/stackpier-server/data/cert/example.com"},
            current_version_id="v1", current_version=dict(id="v1", number=1,
                domains=["example.com", "*.example.com"], issuer="test", fingerprint_sha256="test"))


async def check(page, base, key):
    await page.goto(base)
    await page.get_by_placeholder("输入 master_key").fill(key)
    await page.get_by_role("button", name="验证密钥", exact=True).click()
    await expect(page.locator('a[href="#/workloads"]:visible').first).to_be_visible()
    lookups, checks = 0, 0
    unexpected = []

    async def fixture(route):
        nonlocal lookups, checks
        url = route.request.url.split("/api/v1/")[-1]
        if url == "certificates/cert-1":
            data = CERT
        elif url == "certificates/cert-1/sync-targets":
            data = [dict(id=i, server_id=i, server_name="Edge-" + i, certificate_id=CERT["id"],
                         revision=1, auto_sync=True, directory="/opt/stackpier/cert/example.com",
                         current_version_id="v1", last_task_id="original",
                         state="needs_review" if i == "B" and checks < 2 else "pending")
                    for i in ("A", "B")]
        elif url.endswith("/A/sync"):
            return await route.abort()
        elif url.startswith("certificate-sync-requests/"):
            lookups += 1
            data = dict(status=0) if lookups == 1 else dict(status=202, data=dict(task_id="task-A"))
        elif url.endswith("/B/reconcile"):
            data = dict(task_id="check")
        elif url == "tasks/check":
            checks += 1
            data = dict(status="succeeded" if checks >= 2 else "running")
        elif route.request.method != "GET":
            unexpected.append(route.request.method)
            return await route.abort()
        elif url.startswith("certificates/cert-1/"):
            data = []
        else:
            return await route.continue_()
        await route.fulfill(json=dict(data=data))

    def button(name):
        return page.get_by_role("button", name=name, exact=True)

    await page.route("**/api/v1/**", fixture)
    await page.goto(base + "/#/certificates/list:cert-1")
    await button("同步").first.click()
    await expect(button("查询原同步请求")).to_be_visible()
    await expect(button("关闭").last).to_be_disabled()
    await button("查询原同步请求").click()
    await expect(page.get_by_text(re.compile("已受理 Edge-A"))).to_be_visible()
    await button("核实").click()
    await expect(page.get_by_text("正在核实", exact=True)).to_be_visible()
    await expect(button("同步")).to_have_count(2, timeout=10000)
    assert (lookups, checks, unexpected) == (2, 2, [])
    for width, theme in [(1440, "light"), (390, "dark")]:
        await page.set_viewport_size(dict(width=width, height=860))
        await page.emulate_media(color_scheme=theme)
        await expect(button("同步").first).to_be_visible()
        assert await page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    print("M9 receipt isolation and delayed reconciliation passed")


async def main():
    with tempfile.TemporaryDirectory(prefix="sp-m9-ui-") as tmp:
        key = secrets.token_hex(32)
        async with backend(Path(tmp), key) as base, async_playwright() as pw:
            browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            try:
                await check(await browser.new_page(), base, key)
            finally:
                await browser.close()


if __name__ == "__main__":
    asyncio.run(main())
