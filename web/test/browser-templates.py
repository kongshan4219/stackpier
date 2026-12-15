"""M6 template evidence on the embedded console. No external connections."""
import asyncio
from contextlib import closing
import http.client
import json
import os
from pathlib import Path
import secrets
import tempfile
from urllib.parse import urlsplit

from playwright.async_api import async_playwright, expect
from browser_trust_fixture import backend, build, template_dir

BASE = "project-templates"
RESERVED = (".history", ".stackpier-scan", ".stackpier-lock", ".pruned", "version.json")


def inventory(root):
    return {p.relative_to(root).as_posix(): p.read_bytes() if p.is_file() else None for p in root.rglob("*")}


def multipart(meta, parts, *, manifest_index=0):
    boundary = secrets.token_hex(16)
    body = bytearray()
    fields = list(parts)
    if manifest_index is not None:
        fields.insert(manifest_index, ("manifest", None, json.dumps(meta).encode()))
    for field, name, content in fields:
        filename = f'; filename="{name}"' if name else ''
        body.extend(f'--{boundary}\r\nContent-Disposition: form-data; name="{field}"{filename}\r\n\r\n'.encode())
        body.extend(content + b'\r\n')
    body.extend(f'--{boundary}--\r\n'.encode())
    return "multipart/form-data; boundary=" + boundary, bytes(body)


async def check_api(root, api):
    label = "上传"
    folder = template_dir(root, label)
    entries = [dict(path=name, type="directory") for name in ("config", "子目录", "子目录/空")]
    files = {"config/app": b"one", "子目录/app": b"two", ".env": b"", ".dockerignore": b"skip"}
    entries += [dict(path=name, type="file", file_index=i) for i, name in enumerate(files)]
    parts = [(f"file_{i}", Path(name).name, data) for i, (name, data) in enumerate(files.items())][::-1]

    async def preview(name):
        r = await api.post(BASE + "/upload-preview", data=dict(template_name=name))
        assert r.status == 200
        return (await r.json())["data"]["upload_token"]

    async def upload(meta, fields, status, **options):
        content, data = multipart(meta, fields, **options)
        r = await api.post(BASE + "/upload", headers={"Content-Type": content}, data=data)
        result = await r.json()
        assert r.status == status, (r.status, status, result.get("error"))
        if status >= 400:
            assert inventory(folder) == before
            return result["error"]
        return result["data"]

    meta = dict(template_name=label, upload_token=await preview(label), entries=entries)
    uploaded = await upload(meta, parts, 200)
    folder = template_dir(root, label)
    assert folder.name == uploaded["template_id"]
    expected = inventory(folder)
    assert expected.pop(".history") is None
    expected.pop(".history/template.json")
    assert expected == {**files, "config": None, "子目录": None, "子目录/空": None}
    assert not uploaded["auto_scan"] and not uploaded["latest_version"]
    path = BASE + "/" + folder.name
    scan = await api.post(path + "/scan")
    assert scan.status == 202
    op = await wait_operation(api, (await scan.json())["data"]["operation_id"])
    assert op["items"] == [dict(template_name=label, result="registered")]
    item, = (await (await api.get(BASE)).json())["data"]
    version = str(item["latest_version"])
    disk = json.loads((folder / ".history" / version / "version.json").read_bytes())
    manifest = (await (await api.get(path + "/versions/" + version)).json())["data"]
    assert manifest == disk and uploaded["template_name"] == item["template_name"] == disk["template_name"] == label
    assert all(e["mode"] == (0o644 if e["type"] == "file" else 0o755) for e in disk["entries"])
    (folder / ".stackpier-scan").touch()
    (folder / "local").write_bytes(b"preserve")
    before = inventory(folder)
    meta.update(upload_token=await preview(label))
    await upload(meta, parts, 400)
    meta["confirm_overwrite"] = True
    for token in ("", "invalid", await preview("other")):
        await upload(dict(meta, upload_token=token), parts, 400)
    await upload({k: v for k, v in meta.items() if k != "upload_token"}, parts, 400)
    for name in RESERVED:
        for rel in (name, "config/" + name, "config/" + name + "/app"):
            error = await upload(dict(meta, entries=entries + [dict(type="directory", path=rel)]), parts, 400)
            assert error["code"] == "VALIDATION_ERROR" and error["details"] == dict(reason="reserved_name", path=rel), error
    await upload(meta, parts + [parts[0]], 400)
    await upload(meta, parts + [("file_7", "app", b"extra")], 400)
    await upload(meta, parts + [("manifest", None, json.dumps(meta).encode())], 400)
    for position in (None, 1):
        await upload(meta, parts, 400, manifest_index=position)
    for extra in (entries[0], dict(type="directory", path="d", file_index=9),
                  dict(type="directory", path="config/app"), dict(type="directory", path=".env/d"),
                  dict(type="directory", path="absent/d"), dict(type="directory", path="../escape"),
                  dict(type="file", path="other", file_index=0), dict(type="file", path="other", file_index=9)):
        await upload(dict(meta, entries=entries + [extra]), parts, 400)
    for filename in RESERVED:
        await upload(meta, parts[:-1] + [("file_0", filename, b"one")], 400)
    check = (await (await api.post(path + "/delete-preview")).json())["data"]
    other = root / "data/artifacts/other"
    other.mkdir()
    (other / "app").write_bytes(b"fixture")
    wrong = (await (await api.post(BASE + "/other/delete-preview")).json())["data"]
    for name, token in ((label, ""), (label, wrong["delete_token"]),
                        (label, meta["upload_token"]), ("Other", wrong["delete_token"])):
        r = await api.delete(BASE + "/" + (other.name if name == "Other" else label),
                             data=dict(confirm_template_name=name, delete_token=token))
        assert r.status == 400 and inventory(folder) == before and (other / "app").exists()
    assert check["delete_token"]
    await upload(meta, parts[:-1], 400)
    await upload(meta, parts[:-1] + [("file_0", "app", b"x" * 1025)], 413)
    print("247, 401, 402, 407, 408, 411: upload contract, indexed content, markers, limits and intact history passed")


async def wait_operation(api, operation):
    for _ in range(200):
        r = await api.get("template-operations/" + operation)
        assert r.status == 200
        item = (await r.json())["data"]
        if item["status"] not in ("running", "pending"):
            return item
        await asyncio.sleep(.05)
    raise TimeoutError(operation)


async def projects(page, url, key):
    await page.goto(url)
    await page.get_by_placeholder("输入 master_key").fill(key)
    await page.get_by_role("button", name="验证密钥").click()
    await page.locator('a[href="#/project-templates"]:visible').first.click()
    await expect(page.get_by_role("button", name="上传目录")).to_be_enabled()


async def check_web(root, api, page):
    button = lambda name: page.get_by_role("button", name=name, exact=True)
    activity = []
    page.on("request", lambda r: activity.append(r) if r.method in ("POST", "DELETE") else None)
    uploads = lambda: [r for r in activity if r.url.endswith("/upload")]
    await button("上传目录").click()
    for kind, message in (("missing", "无法完整枚举"), ("error", "无法完整读取"), ("empty", "至少需要一个普通文件"),
                          *((name, "config/" + name) for name in RESERVED)):
        await page.evaluate("""kind => {
          const nested = {kind:'directory', name:'config', async *values(){
            if(kind === 'error') throw new DOMException('unreadable','NotReadableError')
            if(kind !== 'empty') yield {name:kind, kind:'directory'}
          }}
          window.showDirectoryPicker = kind === 'missing' ? undefined :
            async () => ({name:'demo', async *values(){yield nested}})
        }""", kind)
        await button("选择目录").click()
        await expect(page.get_by_role("dialog")).to_contain_text(message)
        await expect(button("检查并上传")).to_be_disabled()
        assert not activity
    await button("取消").click()
    await page.evaluate("""() => {
      window.showDirectoryPicker = async () => ({name:'demo', async *values(){
        yield {name:'app', kind:'file', getFile:async () => new File(['content'], 'app')}
      }})
    }""")

    async def select():
        await button("上传目录").click()
        await button("选择目录").click()
        async with page.expect_response(lambda r: r.url.endswith("/upload-preview")) as result:
            await button("检查并上传").click()
        r = await result.value
        assert r.status == 200 and r.request.post_data_json == {"template_name": "demo"}
        return (await r.json())["data"]

    async def replace(confirm):
        count = len(uploads())
        if confirm:
            assert (await select())["requires_overwrite_confirmation"]
            await button("取消").click()
            assert len(uploads()) == count
        async with page.expect_response(lambda r: r.url.endswith("/upload")) as sent:
            check = await select()
            assert check["requires_overwrite_confirmation"] == confirm
            if confirm:
                await button("确认覆盖").click()
        assert (await sent.value).status == 200 and len(uploads()) == count + 1
        await expect(page.get_by_role("dialog")).to_have_count(0)

    await replace(False)
    folder = template_dir(root)
    await replace(True)
    checkbox = page.locator("article.project-row").filter(has_text="demo").get_by_role("checkbox")
    async with page.expect_response(lambda r: r.request.method == "PATCH" and r.status == 200):
        await checkbox.click()
    await expect(checkbox).to_be_checked()
    assert (folder / ".stackpier-scan").is_file()
    scan = await api.post(BASE + "/demo/scan")
    await wait_operation(api, (await scan.json())["data"]["operation_id"])
    history = inventory(folder / ".history")
    await replace(False)
    (folder / "app").write_text("changed")
    await replace(True)
    assert inventory(folder / ".history") == history and (folder / ".stackpier-scan").exists()
    (folder / "app").write_text("pending")
    assert (await select())["requires_overwrite_confirmation"]
    (folder / "app").write_text("altered")
    async with page.expect_response(lambda r: r.url.endswith("/upload") and r.status == 409):
        await button("确认覆盖").click()
    await expect(button("检查并上传")).to_be_enabled()
    assert len(uploads()) == 5 and (folder / "app").read_text() == "altered"
    await button("取消").click()
    for state, reason in (("locked", "已锁定"), ("missing", "缺失"), ("foreign", "历史归属")):
        if state == "locked":
            (folder / ".stackpier-lock").touch()
        elif state == "missing":
            (folder / ".stackpier-lock").unlink()
            folder.rename(root / "absent")
        else:
            (root / "absent").rename(folder)
            file, = (folder / ".history").glob("*/version.json")
            data = json.loads(file.read_bytes())
            data["template_name"] = "foreign"
            file.write_text(json.dumps(data))
        check = await select()
        assert check["blockers"] and not check.get("upload_token")
        assert all(b["reason"] and b["message"] for b in check["blockers"])
        await expect(page.get_by_role("dialog")).to_contain_text(reason)
        await expect(button("确认覆盖")).to_have_count(0)
        await button("取消").click()
        assert len(uploads()) == 5
    print("245, 248, 403, 408, 410, 413, 414: directory reader, four upload states, stale/blocked previews and request counts passed")


async def check_scans(root, api, page, url, key):
    base = root / "data/artifacts"
    for name in ("a-read", "b-lock", "c-copy", "d-same", "e-new"):
        d = base / name
        d.mkdir()
        (d / "app").write_bytes(b"original")
    (base / "b-lock/.stackpier-lock").touch()
    await page.reload()
    operations = []
    page.on("request", lambda r: operations.append(r) if r.method == "POST" and
            r.url.endswith(("/scan", "/cleanup")) else None)

    async def reopen(label, suffix, row=None):
        count = len(operations)
        await page.route("**/api/v1/template-operations/*", lambda route: route.abort(), times=1)
        scope = page if not row else page.locator("article.project-row").filter(has_text=row)
        async with page.expect_response(lambda r: r.url.endswith(suffix) and r.status == 202) as sent:
            await scope.get_by_role("button", name=label, exact=True).click()
        oid = (await (await sent.value).json())["data"]["operation_id"]
        await expect(page.get_by_role("button", name="重新查询进度")).to_be_visible()
        async with page.expect_response(lambda r: r.url.endswith("/template-operations/" + oid)) as response:
            await page.reload()
        assert (await response.value).status == 200 and len(operations) == count + 1
        op = await wait_operation(api, oid)
        await expect(page.get_by_role("button", name="扫描全部")).to_be_enabled()
        return op

    one = await reopen("立即扫描", "/d-same/scan", "d-same")
    assert one["counts"]["registered"] == 1
    cleanup = await reopen("清理历史版本", "/" + template_dir(root, "d-same").name + "/cleanup", "d-same")
    assert cleanup["status"] == "deferred"
    preview = await api.post(BASE + "/upload-preview", data=dict(template_name="c-copy"))
    token = (await preview.json())["data"]["upload_token"]
    meta = dict(template_name="c-copy", confirm_overwrite=True, upload_token=token,
                entries=[dict(path="app", type="file", file_index=0)])
    content, data = multipart(meta, [("file_0", "app", b"copy")])
    # Hold an actual upload before the last multipart boundary.
    port = urlsplit(url).port
    _, writer = await asyncio.open_connection("127.0.0.1", port)
    unreadable = base / "a-read/app"
    with unreadable.open("r+b") as stream:
        if os.name == "nt":
            import msvcrt
            msvcrt.locking(stream.fileno(), msvcrt.LK_NBLCK, 1)
        else:
            unreadable.chmod(0)
        try:
            writer.write((f"POST /api/v1/{BASE}/upload HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\n"
                          f"Authorization: Bearer {key}\r\nContent-Type: {content}\r\n"
                          f"Content-Length: {len(data)}\r\n\r\n").encode() + data[:-20])
            await writer.drain()
            for _ in range(100):
                if list((base.parent / ".artifacts.stackpier").glob("upload-*/record.json")):
                    break
                await asyncio.sleep(.05)
            else:
                raise AssertionError("upload not admitted")
            all_items = await reopen("扫描全部", "/project-templates/scan")
            assert all_items["counts"] == dict(registered=1, unchanged=1, skipped=2, failed=1), all_items
            panel = page.locator(".project-progress").filter(has_text="5/5")
            for label in ("a-read · 失败 读取失败", "b-lock · 已跳过 模板已锁定",
                          "c-copy · 已跳过 模板正被使用", "d-same · 未变化", "e-new · 已登记"):
                await expect(panel).to_contain_text(label)
        finally:
            writer.close()
            await writer.wait_closed()
            if os.name != "nt":
                unreadable.chmod(0o600)
    assert len({op["operation_id"] for op in (one, cleanup, all_items)}) == 3
    assert (await (await api.get("tasks")).json())["data"] == []
    assert (template_dir(root, "c-copy") / "app").read_bytes() == b"original"
    print("415, 416: all three original operation IDs recovered, 5/5 scan reasons and no workload tasks passed")


async def limits(root, api, url, key, size):

    def send(meta, extra):
        # Stream the large part without allocating a GiB or buffering it in Playwright.
        content, data = multipart(meta, [("file_0", "a", b"@split@"), ("file_1", "b", b"B" * (1 + extra))])
        head, tail = data.split(b"@split@")
        with closing(http.client.HTTPConnection("127.0.0.1", urlsplit(url).port, timeout=180)) as conn:
            conn.putrequest("POST", "/api/v1/" + BASE + "/upload")
            conn.putheader("Content-Type", content)
            conn.putheader("Content-Length", str(len(head) + len(tail) + size - 1))
            conn.putheader("Authorization", "Bearer " + key)
            conn.endheaders(head)
            remaining = size - 1
            block = b"a" * (1 << 20)
            while remaining:
                n = min(remaining, len(block))
                conn.send(block[:n])
                remaining -= n
            conn.send(tail)
            reply = conn.getresponse()
            reply.read()
            return reply.status

    for extra in (0, 1):
        preview = await api.post(BASE + "/upload-preview", data=dict(template_name="boundary"), timeout=120000)
        meta = dict(template_name="boundary", upload_token=(await preview.json())["data"]["upload_token"],
                    confirm_overwrite=True, entries=[dict(path=n, type="file", file_index=i) for i, n in enumerate("ab")])
        status = await asyncio.to_thread(send, meta, extra)
        assert status == (413 if extra else 200), status
        folder = template_dir(root, "boundary")
        assert (folder / "a").stat().st_size == size - 1 and (folder / "b").read_bytes() == b"B"
        assert not list((root / "data").glob("*/upload-*"))
    (folder / "b").write_bytes(b"BB")
    op = await api.post(BASE + "/boundary/scan")
    oid = (await op.json())["data"]["operation_id"]
    for _ in range(900):
        response = await api.get("template-operations/" + oid)
        result = (await response.json())["data"]
        if result["status"] == "completed":
            break
        await asyncio.sleep(.1)
    assert result["status"] == "completed" and result["counts"]["registered"] == 1
    print("409: accepted", size, "bytes, rejected +1, direct scan succeeded")


async def main():
    with tempfile.TemporaryDirectory() as tmp:
        base = Path(tmp)
        binary = build(base)
        async with async_playwright() as pw:
            browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            try:
                for scenario in ("api", "web", "scans", "limits"):
                    root = base / scenario
                    root.mkdir()
                    key = secrets.token_hex(32)
                    exe = root / binary.name
                    exe.hardlink_to(binary)
                    async with backend(root, key, binary=exe, max_artifact_size=None if scenario == "limits" else 1024) as url:
                        api = await pw.request.new_context(base_url=url + "/api/v1/",
                                                          extra_http_headers={"Authorization": "Bearer " + key})
                        page = await browser.new_page()
                        page.set_default_timeout(6000)
                        try:
                            if scenario == "api":
                                await check_api(root, api)
                                await limits(root, api, url, key, 1024)
                            elif scenario == "limits":
                                await limits(root, api, url, key, 1 << 30)
                            else:
                                await projects(page, url, key)
                                if scenario == "web":
                                    await check_web(root, api, page)
                                else:
                                    await check_scans(root, api, page, url, key)
                        finally:
                            await api.dispose()
                            await page.close()
            finally:
                await browser.close()


if __name__ == "__main__":
    asyncio.run(main())
