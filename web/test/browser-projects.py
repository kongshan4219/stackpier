"""打包版模板流程。仅用浏览器私有目录代替系统文件选择器，HTTP 走真实回环后端。"""

import asyncio
import os
from pathlib import Path
import secrets
import tempfile

from playwright.async_api import async_playwright, expect
from browser_trust_fixture import backend, template_dir


async def edit_files(page, template):
    path = "nested/" + "中文配置" * 10 + ".yaml"
    config = template / path
    config.write_bytes(b"old\r\n" * 100)
    (template / "binary").write_bytes(b"\x00")
    shell = template / "start.sh"
    shell.write_bytes(b'#!/bin/bash\n# launch\nif true; then\n  echo "ready"\nfi\n')
    python = template / "app.py"
    python.write_text('def hello(name):\n    return "hello " + name\n', encoding="utf-8")
    trigger = page.get_by_role("button", name="编辑文件 订单服务")
    drawer = page.get_by_role("dialog", name="编辑文件")
    button = lambda name: drawer.get_by_role("button", name=name, exact=True)
    text = drawer.get_by_label("文件内容")
    lines = text.locator(".cm-line")
    numbers = drawer.locator(".cm-lineNumbers")
    scroller = drawer.locator(".cm-scroller")
    find = drawer.get_by_label("查找内容", exact=True)
    replace = drawer.get_by_label("替换为", exact=True)

    async def replace_yaml(version):
        await text.press("Control+a")
        await page.keyboard.insert_text(f"version: {version}")
        await text.press("Enter")
        await expect(lines).to_have_text([f"version: {version}", ""])

    if await page.get_by_role("button", name="切换深色主题").count():
        await page.get_by_role("button", name="切换深色主题").click()
    await trigger.click()
    await button("start.sh").click()
    await expect(text.locator(".tok-keyword").first).to_have_text("if")
    await expect(text.locator(".tok-comment")).to_have_text("# launch")
    await expect(numbers.get_by_text("6", exact=True)).to_be_visible()
    assert await text.evaluate("""el => {
        const color = selector => getComputedStyle(el.querySelector(selector)).color;
        return new Set(['.tok-keyword', '.tok-builtin', '.tok-string', '.tok-comment'].map(color)).size === 4;
    }""")
    await text.press("Control+End")
    await page.keyboard.insert_text("echo 'done'")
    await text.press("Enter")
    await expect(numbers.get_by_text("7", exact=True)).to_be_visible()
    await button("全屏编辑").click()
    await expect(button("start.sh")).to_be_hidden()
    await expect(text).to_be_focused()
    assert await drawer.evaluate("el => el.offsetWidth === innerWidth && el.offsetHeight === innerHeight")
    await page.keyboard.press("Control+f")
    await expect(find).to_be_focused()
    await expect(replace).to_have_count(0)
    await find.fill("echo")
    await expect(text.locator(".cm-searchMatch")).to_have_count(2)
    await find.press("Enter")
    await expect(lines.nth(5).locator(".cm-searchMatch-selected")).to_have_text("echo")
    await page.keyboard.press("Control+h")
    await expect(replace).to_be_focused()
    await replace.fill("printf")
    await button("全部替换").click()
    await expect(text).to_be_focused()
    await expect(lines.nth(3)).to_contain_text("printf")
    await expect(lines.nth(5)).to_contain_text("printf")
    assert b"printf" not in shell.read_bytes()
    await page.keyboard.press("Escape")
    await expect(find).to_have_count(0)
    await expect(button("退出全屏")).to_be_visible()
    await page.keyboard.press("Escape")
    await expect(button("start.sh")).to_be_visible()
    await expect(text).to_be_focused()
    await page.keyboard.press("Control+z")
    await expect(lines.nth(5)).to_have_text("echo 'done'")
    await text.press("Control+s")
    await expect(drawer.get_by_text("已保存到工作目录")).to_be_visible()
    assert shell.read_bytes() == b'#!/bin/bash\n# launch\nif true; then\n  echo "ready"\nfi\necho \'done\'\n'
    await button("binary").click()
    await expect(drawer.get_by_role("alert")).to_contain_text("UTF-8")
    await drawer.get_by_role("searchbox").fill("中文配置")
    await expect(button(".env")).to_have_count(0)
    await button(path).click()
    await expect(lines.first).to_have_text("old")
    await text.press("Control+End")
    await expect(numbers.get_by_text("101", exact=True)).to_be_in_viewport()
    assert await scroller.evaluate("""el => {
        const top = selector => el.querySelector(selector).getBoundingClientRect().top;
        return el.scrollTop > 0 && Math.abs(top('.cm-activeLineGutter') - top('.cm-activeLine')) < 2;
    }""")
    await text.press("Control+h")
    await expect(find).to_be_focused()
    await expect(replace).to_have_value("")
    await find.fill("old")
    await expect(numbers.get_by_text("1", exact=True)).to_be_in_viewport()
    await find.press("Shift+Enter")
    await expect(numbers.get_by_text("100", exact=True)).to_be_in_viewport()
    await button("关闭查找").click()
    await expect(text).to_be_focused()
    await replace_yaml(2)
    await text.press("Control+s")
    await expect(drawer.get_by_text("已保存到工作目录")).to_be_visible()
    assert config.read_bytes() == b"version: 2\r\n"
    await replace_yaml(3)
    config.write_bytes(b"version: 4\r\n")
    await button("保存文件").click()
    await expect(drawer.get_by_role("alert")).to_contain_text("文件已变化")
    await expect(lines).to_have_text(["version: 3", ""])
    assert config.read_bytes() == b"version: 4\r\n"
    for width, height in [(390, 844), (640, 400)]:
        await page.set_viewport_size({"width": width, "height": height})
        assert await drawer.evaluate("""el =>
            el.scrollWidth <= el.clientWidth &&
            el.querySelector('.file-editor').scrollWidth <= el.querySelector('.file-editor').clientWidth &&
            el.querySelector('.file-paths').getBoundingClientRect().bottom <=
                el.querySelector('.file-toolbar').getBoundingClientRect().top &&
            el.querySelector('footer').getBoundingClientRect().bottom <= innerHeight
        """)
    page.once("dialog", lambda dialog: dialog.dismiss())
    await page.keyboard.press("Escape")
    await expect(lines).to_have_text(["version: 3", ""])
    # In-app navigation changes only the hash, so beforeunload does not run.
    page.once("dialog", lambda dialog: dialog.dismiss())
    await page.evaluate("location.hash = '#/overview'")
    await expect(page).to_have_url(page.url.split('#')[0] + "#/project-templates")
    await expect(lines).to_have_text(["version: 3", ""])
    page.once("dialog", lambda dialog: dialog.accept())
    await button("重新读取").click()
    await expect(lines).to_have_text(["version: 4", ""])
    await page.set_viewport_size({"width": 1280, "height": 800})
    await button("完成").click()
    await expect(trigger).to_be_focused()
    await page.get_by_role("button", name="切换浅色主题").click()
    await trigger.click()
    await button("app.py").click()
    await expect(text.locator(".tok-keyword")).to_have_text(["def", "return"])
    await text.press("Control+End")
    await page.keyboard.insert_text("# comment")
    await expect(text.locator(".tok-comment")).to_have_text("# comment")
    await text.press("Control+z")
    await expect(button("保存文件")).to_be_disabled()
    await page.set_viewport_size({"width": 390, "height": 844})
    await button("全屏编辑").click()
    await button("替换").click()
    await find.fill("hello")
    await replace.fill("greet")
    await expect(button("全部替换")).to_be_in_viewport()
    assert await drawer.locator(".editor-search").evaluate("el => el.scrollWidth <= el.clientWidth")
    await replace.press("Enter")
    await expect(lines.first).to_have_text("def greet(name):")
    await expect(lines.nth(1)).to_contain_text("hello")
    await replace.press("Control+s")
    await expect(drawer.get_by_text("已保存到工作目录")).to_be_visible()
    assert python.read_text(encoding="utf-8").startswith("def greet(name):")
    await button("退出全屏").click()
    await page.set_viewport_size({"width": 1280, "height": 800})
    await button(".env").click()
    await expect(find).to_have_count(0)
    await expect(lines).to_have_text(["fixture"])
    await text.press("Control+a")
    await text.press("Backspace")
    await button("保存文件").click()
    await expect(drawer.get_by_text("已保存到工作目录")).to_be_visible()
    assert (template / ".env").read_bytes() == b""
    assert [f.read_bytes() for f in template.glob(".history/*/.env")] == [b"fixture"]
    await page.keyboard.press("Escape")


async def manage_entries(page, template, root):
    button = lambda name: page.get_by_role("button", name=name, exact=True)
    dialog = page.get_by_role("dialog")
    await button("新建目录").click()
    await dialog.get_by_label("目录名称").fill("assets")
    await button("确认新建").click()
    await button("展开目录 nested/assets").click()
    await button("新建文件").click()
    await dialog.get_by_label("文件名称").fill("new.txt")
    await button("确认新建").click()
    await expect(page.get_by_label("文件内容")).to_be_visible()
    await button("完成").click()
    await button("重命名 nested/assets/new.txt").click()
    await dialog.get_by_label("新名称").fill("改名.txt")
    await button("确认重命名").click()
    await expect(button("nested/assets/改名.txt")).to_be_visible()
    await button("上传文件").click()
    await dialog.locator("input[type=file]").set_input_files(
        {"name": "bytes.bin", "mimeType": "application/octet-stream", "buffer": b"abc\x00"})
    await button("确认上传").click()
    await expect(button("nested/assets/bytes.bin")).to_be_visible()
    assert (template / "nested/assets/bytes.bin").read_bytes() == b"abc\x00"
    await button("删除 nested/assets/bytes.bin").click()
    await button("确认删除").click()
    await expect(button("nested/assets/bytes.bin")).to_have_count(0)
    local = root / "images"
    (local / "icons").mkdir(parents=True)
    (local / "icons/logo.svg").write_text("<svg/>")
    await page.evaluate("window.showDirectoryPicker = undefined")
    await button("上传目录").click()
    await dialog.locator("input[type=file]").set_input_files(local)
    await button("确认上传").click()
    await expect(button("展开目录 nested/assets/images")).to_be_visible()
    assert (template / "nested/assets/images/icons/logo.svg").read_text() == "<svg/>"
    await button("nested").click()
    await button("重命名 nested/assets").click()
    await dialog.get_by_label("新名称").fill("static")
    await button("确认重命名").click()
    await button("删除 nested/static").click()
    await expect(dialog).to_contain_text("目录内共 4 项")
    await button("取消").click()
    assert (template / "nested/static/改名.txt").exists()
    await button("删除 nested/static").click()
    await button("确认删除").click()
    await expect(button("展开目录 nested/static")).to_have_count(0)
    assert not (template / "nested/static").exists()
    assert await page.evaluate("document.documentElement.scrollWidth <= window.innerWidth")


async def exercise(page, url, key, root):
    await page.goto(url)
    await page.get_by_placeholder("输入 master_key").fill(key)
    button = lambda name: page.get_by_role("button", name=name, exact=True)
    await button("验证密钥").click()
    await button("快速跳转").click()
    search = page.get_by_role("combobox", name="搜索页面和资源")
    await search.fill("服务器")
    await search.press("Enter")
    await expect(page.get_by_role("dialog", name="快速跳转")).to_have_count(0)
    await button("新建服务器").click()
    drawer = page.get_by_role("dialog", name="新建服务器")
    await drawer.get_by_label("认证方式").select_option("private_key")
    await page.set_viewport_size({"width": 1120, "height": 560})
    assert await drawer.evaluate("""async el => {
        await Promise.all(el.getAnimations().map(animation => animation.finished));
        const top = () => el.querySelector('h2').getBoundingClientRect().top;
        const bottom = () => el.querySelector('button[type=submit]').getBoundingClientRect().bottom;
        const content = el.querySelector('.sheet-content');
        const before = [top(), bottom()];
        content.scrollTop = content.scrollHeight;
        return el.getBoundingClientRect().right === innerWidth && el.clientWidth < innerWidth &&
            content.scrollTop > 0 && el.scrollTop === 0 && before[0] === top() && before[1] === bottom();
    }""")
    await page.keyboard.press("Escape")
    await expect(button("新建服务器")).to_be_focused()
    await page.set_viewport_size({"width": 1280, "height": 800})
    await page.locator('a[href="#/project-templates"]:visible').first.click()
    await button("上传目录").click()
    await page.keyboard.press("Escape")
    await expect(button("上传目录")).to_be_focused()
    await button("上传目录").click()
    await page.evaluate("""async () => {
        const root = await navigator.storage.getDirectory();
        const demo = await root.getDirectoryHandle("example", {create: true});
        const dir = await demo.getDirectoryHandle("nested", {create: true});
        await dir.getDirectoryHandle("empty", {create: true});
        await dir.getDirectoryHandle(".history", {create: true});
        const file = await demo.getFileHandle(".env", {create: true});
        const writer = await file.createWritable();
        await writer.write("fixture");
        await writer.close();
        window.showDirectoryPicker = async () => demo;
    }""")
    await button("选择目录").click()
    await expect(page.get_by_text("目录包含平台保留内容", exact=False)).to_be_visible()
    await expect(button("检查并上传")).to_be_disabled()
    await page.evaluate("""async () => {
        const dir = await (await showDirectoryPicker()).getDirectoryHandle("nested");
        await dir.removeEntry(".history");
    }""")
    for i in range(2):
        if i:
            await button("上传目录").click()
        await button("选择目录").click()
        await button("检查并上传").click()
        if i:
            await button("确认覆盖").click()
        await expect(page.get_by_role("dialog")).to_have_count(0)
    await page.set_viewport_size({"width": 390, "height": 844})
    assert await page.evaluate("document.documentElement.scrollWidth <= window.innerWidth")
    await button("立即扫描").click()
    await expect(page.get_by_text("最新登记版 ", exact=False)).to_be_visible()
    template, = (root / "data/artifacts").iterdir()
    assert len(template.name) == 36
    rename = button("重命名模板 example")
    await rename.click()
    await page.keyboard.press("Escape")
    await expect(rename).to_be_focused()
    await rename.click()
    name = page.get_by_label("新模板名称")
    await name.fill("../无效目录")
    await name.press("Enter")
    await expect(page.get_by_role("alert")).to_contain_text("有效的模板名称")
    await page.emulate_media(color_scheme="dark")
    await name.fill("长名称" * 28)
    assert await page.get_by_role("dialog").evaluate("el => el.scrollWidth <= el.clientWidth")
    await name.fill("订单服务")
    assert await page.get_by_role("dialog").evaluate("el => el.scrollWidth <= el.clientWidth")
    await name.press("Enter")
    await expect(page.get_by_role("link", name="订单服务", exact=True)).to_be_visible()
    await page.reload()
    await page.emulate_media(color_scheme="light")
    await expect(page.get_by_role("link", name="订单服务", exact=True)).to_be_visible()
    assert (template / ".env").read_text() == "fixture"
    assert not (root / "data/artifacts/example").exists()
    draft = template / "nested" / "draft.conf"
    draft.write_text("unregistered")
    await page.get_by_role("link", name="订单服务", exact=True).click()
    await expect(page.get_by_role("heading", level=1, name="工作目录")).to_be_visible()
    await expect(button(".env")).to_be_visible()
    await expect(button("nested/draft.conf")).to_have_count(0)
    await button("展开目录 nested").click()
    await expect(button("展开目录 nested/empty")).to_be_visible()
    assert await page.evaluate("document.documentElement.scrollWidth <= window.innerWidth")
    await button("nested/draft.conf").click()
    text = page.get_by_label("文件内容")
    await expect(text.locator(".cm-line")).to_have_text("unregistered")
    await text.press("Control+a")
    await page.keyboard.insert_text("saved")
    await button("保存文件").click()
    await expect(page.get_by_text("已保存到工作目录", exact=True)).to_be_visible()
    await button("完成").click()
    assert draft.read_text() == "saved"
    await expect(button("nested/draft.conf")).to_be_visible()
    await manage_entries(page, template, root)
    await page.get_by_role("link", name="版本历史").click()
    await expect(page.get_by_role("heading", level=1, name="版本历史")).to_be_visible()
    await page.reload()
    await expect(page.get_by_text(".env", exact=True)).to_be_visible()
    await expect(button("展开目录 nested/empty")).to_have_count(0)
    await button("展开目录 nested").click()
    await expect(page.get_by_text("draft.conf", exact=True)).to_have_count(0)
    await button("展开目录 nested/empty").click()
    await expect(page.get_by_text("空目录", exact=True)).to_be_visible()
    await button("根目录").click()
    await expect(page.get_by_text(".env", exact=True)).to_be_visible()
    await expect(page.get_by_text("fixture", exact=True)).to_have_count(0)
    assert await page.evaluate("document.documentElement.scrollWidth <= window.innerWidth")
    await page.set_viewport_size({"width": 1280, "height": 800})
    await page.get_by_role("link", name="返回列表").click()
    await edit_files(page, template)
    await button("删除模板 订单服务").click()
    await expect(button("确认删除")).to_be_disabled()
    await page.get_by_label("输入完整模板名称以确认").fill("订单服务")
    async with page.expect_response(
        lambda reply: reply.request.method == "DELETE" and "/project-templates/" in reply.url,
        timeout=15000,
    ) as receipt:
        await button("确认删除").click()
    response = await receipt.value
    assert response.status == 200 and (await response.json())["data"]["deleted"]
    await expect(page.get_by_text("还没有项目模板")).to_be_visible()
    await page.locator('a[href="#/workloads"]:visible').first.click()
    await expect(page.get_by_text("暂无工作负载", exact=True)).to_be_visible()

    template = root / "data/artifacts/worker"
    (template / "ops/bin").mkdir(parents=True)
    (template / "ops/bin/tool").write_text("fixture")
    (template / "ops/compose.prod.yaml").write_text("services: {}")
    await button("新建工作负载").click()
    # Lose only the first progress request. The accepted operation continues on the manager.
    polls = []
    scans = []

    def record(request):
        if "/template-operations/" in request.url:
            polls.append(request.url)
        if request.method == "POST" and request.url.endswith("/scan"):
            scans.append(request.url)

    page.on("request", record)
    await page.route("**/api/v1/template-operations/*", lambda route: route.abort(), times=1)
    async with page.expect_response(lambda r: r.url.endswith("/worker/scan") and r.status == 202) as response:
        await button("立即扫描 · worker").click()
    operation = (await (await response.value).json())["data"]["operation_id"]
    await expect(button("重新查询进度")).to_be_visible()
    await page.reload()
    await button("新建工作负载").click()
    await expect(page.locator(".project-progress")).to_contain_text("worker · 已登记")
    assert len(scans) == 1 and len(polls) >= 2 and all(p.endswith("/" + operation) for p in polls)
    await page.get_by_role("combobox", name="项目模板", exact=True).select_option(template_dir(root, "worker").name)
    await button("展开目录 ops").click()
    await button("设为工作目录 ops/bin").click()
    await button("展开目录 ops/bin").click()
    await button("选择程序文件 ops/bin/tool").click()
    await expect(page.get_by_role("combobox", name="程序文件")).to_have_value("ops/bin/tool")
    await expect(page.get_by_role("combobox", name="工作目录")).to_have_value("ops/bin")
    await page.set_viewport_size({"width": 390, "height": 844})
    dialog = page.get_by_role("dialog")
    assert await dialog.evaluate("el => el.scrollWidth <= el.clientWidth")
    await page.get_by_role("combobox", name="工作负载类型").select_option("docker_compose")
    await page.get_by_label("搜索相对路径").fill("compose.prod")
    await button("选择 Compose 文件 ops/compose.prod.yaml").click()
    await expect(page.get_by_role("combobox", name="Compose 文件")).to_have_value("ops/compose.prod.yaml")
    await expect(page.get_by_role("combobox", name="工作目录")).to_have_count(0)
    assert await dialog.evaluate("el => el.scrollWidth <= el.clientWidth")
    await button("取消").click()
    await expect(button("新建工作负载")).to_be_focused()


async def concurrent_scans(browser, url, key, root):
    # Both tabs open before either scan is accepted. Drop progress reads only.
    context = await browser.new_context()
    context.set_default_timeout(6000)
    polls, posts = [], []

    def record(request):
        if request.url.endswith("/scan") and request.method == "POST":
            posts.append(request.url)
        if "/template-operations/" in request.url:
            polls.append(request.url.split("/")[-1])

    async def open_form():
        page = await context.new_page()
        await page.goto(url)
        if await page.get_by_placeholder("输入 master_key").is_visible():
            await page.get_by_placeholder("输入 master_key").fill(key)
            await page.get_by_role("button", name="验证密钥", exact=True).click()
        await page.locator('a[href="#/workloads"]:visible').first.click()
        await page.get_by_role("button", name="新建工作负载", exact=True).click()
        return page

    try:
        context.on("request", record)
        names = ("first", "second")
        for name in names:
            folder = root / "data/artifacts" / name
            folder.mkdir()
            (folder / "app").write_text("test")
        tabs = [await open_form() for _ in names]
        ids = []
        for name, tab in zip(names, tabs):
            await tab.route("**/api/v1/template-operations/*", lambda route: route.abort())
            async with tab.expect_response(lambda r: r.url.endswith("/" + name + "/scan") and r.status == 202) as response:
                await tab.get_by_role("button", name="立即扫描 · " + name, exact=True).click()
            ids.append((await (await response.value).json())["data"]["operation_id"])
            await expect(tab.get_by_text("重新查询进度")).to_be_visible()
        for tab in tabs:
            await tab.close()
        polls.clear()
        page = await open_form()
        for name in names:
            await expect(page.get_by_text(name + " · 已登记", exact=True)).to_be_visible()
        assert len(set(ids)) == 2 and set(polls) == set(ids) and len(posts) == 2
        await expect(page.get_by_role("combobox", name="项目模板", exact=True)).to_have_value("")
    finally:
        await context.close()


async def main():
    with tempfile.TemporaryDirectory() as tmp:
        key = secrets.token_hex(32)
        async with backend(Path(tmp), key) as url, async_playwright() as playwright:
            browser = await playwright.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            try:
                page = await browser.new_page()
                page.set_default_timeout(6000)
                errors = []
                page.on("pageerror", lambda error: errors.append(str(error)))
                await exercise(page, url, key, Path(tmp))
                await concurrent_scans(browser, url, key, Path(tmp))
                assert not errors, errors
                print("项目模板打包版浏览器检查通过")
            finally:
                await browser.close()


if __name__ == "__main__":
    asyncio.run(main())
