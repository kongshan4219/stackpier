"""M6 server removal, template relations and instance identity on loopback SSH."""
import asyncio
from contextlib import closing
import json
import os
import secrets
import shutil
import sqlite3

from playwright.async_api import expect
from boundary_fixture import run_cases, templates
from browser_trust_fixture import LOOPBACK
from deletion_fixture import open_deletion, submit_deletion


async def relations(lab):
    path = "project-templates/demo"
    history = lab.folder / ".history"
    v1, v2 = [await lab.scan(str(i)) for i in (1, 2)]
    old = (await lab.call(path + "/delete-preview"))["delete_token"]
    backup = lab.root / "before.db"
    with closing(sqlite3.connect(lab.db)) as db, closing(sqlite3.connect(backup)) as copy:
        db.backup(copy)
    a = await lab.draft(await lab.host("alpha"))
    assert (await lab.action(a))["target_version"] == v2
    v3 = await lab.scan("3")
    original = templates.inventory(history)
    await lab.session.aclose()

    async def protected():
        p = await lab.call(path + "/delete-preview")
        assert p["blockers"] and not p.get("delete_token") and not p["workloads"]
        error = await lab.call(path, dict(confirm_template_name="demo", delete_token=old), "DELETE", 400)
        assert error["details"]["reason"] == "invalid_token"
        assert not (await lab.get("project-templates"))[0]["deployment_relations_verified"]

    async def deferred():
        op = await lab.operation("cleanup", "deferred")
        assert op["reason"] == "relations_unverified" and op["cleanup_before_version"] is None

    for source in ("rollback", "fresh"):
        # Hold back the current DB, including any SQLite sidecars, with the manager offline.
        for file in lab.db.parent.glob("trust.db*"):
            file.rename(lab.root / (source + "-" + file.name))
        if source == "rollback":
            shutil.copy2(backup, lab.db)
            (lab.db.parent / ".stackpier-restored").touch()
        await lab.start()
        await protected()
        lab.folder.rename(lab.root / "outside")
        await protected()
        (lab.root / "outside").rename(lab.folder)
        await deferred()
        assert templates.inventory(history) == original
        if source == "rollback":
            await lab.session.aclose()

    assert [v["version"] for v in await lab.get(path + "/versions")] == [v3, v2, v1]
    token = await lab.call("project-templates/upload-preview", dict(template_name="demo"))
    content, body = templates.multipart(dict(template_name="demo", upload_token=token["upload_token"],
        confirm_overwrite=True, entries=[dict(path="app", type="file", file_index=0)]), [("file_0", "app", b"4")])
    await lab.call("project-templates/upload", body, headers={"Content-Type": content})
    assert (await lab.operation())["counts"]["registered"] == 1
    v4 = (await lab.get(path + "/versions"))[0]["version"]
    b = await lab.draft(await lab.host("beta"))
    assert v4 > v3 and (await lab.action(b))["target_version"] == v4
    all_versions = templates.inventory(history)
    assert original.items() <= all_versions.items()
    await deferred()
    assert (a.dir / "project/app").read_text() == "2" and (b.dir / "project/app").read_text() == "4"
    await lab.action(b, "remove", dict(remove_mode="full"))
    await lab.session.aclose()
    with closing(sqlite3.connect(lab.db)) as db, db:
        assert db.execute("UPDATE template_versions SET state='planned' WHERE version=?", (v2,)).rowcount == 1
    await lab.start()
    await lab.operation()
    await protected()
    await deferred()
    assert templates.inventory(history) == all_versions
    assert (history / str(v4) / "app").read_text() == "4"
    print("367-369: rollback, fresh DB, missing directory, upload v4, B, old token and stale plan passed")


def confirmation(host, token, destroyed=False):
    return dict(confirm_server_name=host.server["name"], delete_token=token,
                confirm_original_server_destroyed=destroyed)


async def purge_history(lab, host, records_only=False):
    # Include a previously fully removed workload and a volume-operation receipt.
    retired = await lab.draft(host, len(host.apps))
    task = await lab.action(retired)
    await lab.action(retired, "remove", dict(remove_mode="full"))
    sid = host.server["id"]
    with closing(sqlite3.connect(lab.db)) as db, db:
        db.execute("""INSERT INTO docker_volumes(id,server_id,endpoint,engine_id,name,first_seen_at,last_seen_at,state,state_at)
                      VALUES(?,?,'local','fixture','retained','','','absent','')""", (sid, sid))
        db.execute("INSERT INTO docker_volume_delete_results(volume_id,result,recorded_at) VALUES(?,'deleted','')", (sid,))
        ids = [i for i, in db.execute("SELECT id FROM tasks WHERE server_id=?", (sid,))]
        assert task["id"] in ids
    if records_only:
        await host.take_offline()
        lab.stack.callback(host.reserved.close)
        token = (await lab.call(host.path + "/delete-preview"))["delete_token"]
        op = (await lab.call(host.path, confirmation(host, token, True), "DELETE", 202))["operation_id"]
    else:
        op = await submit_deletion(lab.api, host.server)
    receipt = await lab.poll("server-deletions/" + op, "succeeded")
    assert receipt == dict(status="succeeded", result="records_only" if records_only else "uninstalled")
    await lab.session.aclose()
    await lab.start()
    for path in [host.path, host.path + "/docker-volumes", "server-deletions/" + op,
                 *[w.path for w in host.apps.values()], *["tasks/" + i for i in ids]]:
        assert (await lab.call(path, method="GET", want=404))["code"] == "NOT_FOUND"
    await lab.call(retired.path + "/actions/start", want=404)
    await lab.call(host.path + "/probe", want=404)
    assert sid not in [s["id"] for s in await lab.get("servers")]
    assert sid not in [w["server_id"] for w in await lab.get("workloads")]
    with closing(sqlite3.connect(lab.db)) as db:
        for table, field in (("tasks", "server_id"), ("docker_volumes", "server_id"),
                             ("docker_volume_delete_results", "volume_id")):
            assert not db.execute(f"SELECT 1 FROM {table} WHERE {field}=?", (sid,)).fetchone()


async def lifecycle(lab):
    await lab.scan("1")
    await lab.scan("only", "only")
    before = templates.inventory(lab.folder.parent)
    path = "project-templates/demo/delete-preview"
    host = await lab.host("alpha", 6)
    draft = host.apps["app1"]

    for web in (False, True):
        await lab.draft(host)
        await lab.preview(draft)
        assert not draft.dir.exists()
        trace = host.trace.copy()
        if web:
            page = await lab.page(draft.path)
            await page.get_by_role("button", name="删除草稿").click()
            await page.get_by_role("button", name="确认删除").click()
            await page.wait_for_url("**/#/workloads")
        else:
            await lab.call(draft.path, method="DELETE")
        await lab.call(draft.path, method="GET", want=404)
        assert host.trace == trace and not draft.dir.exists()
        assert (await lab.call(path))["delete_token"] and templates.inventory(lab.folder.parent) == before

    await lab.draft(host)
    token = (await lab.preview(draft))["deploy_token"]
    delete, deploy = await asyncio.gather(lab.api.delete(draft.path), lab.api.post(
        draft.path + "/actions/deploy", data=dict(deploy_token=token)))
    if delete.status == 200:
        assert deploy.status in (404, 409)
    else:
        assert delete.status == 409 and deploy.status == 202
        await lab.poll("tasks/" + (await deploy.json())["data"]["task_id"], "succeeded")
        await lab.action(draft, "remove", dict(remove_mode="full"))
    print("452,453: read-only drafts removed via UI and API, concurrent delete/deploy exclusive")

    await lab.draft(host)
    partial = await lab.draft(host, 2, "only")
    running = await lab.draft(host, 3)
    stopped = await lab.draft(host, 4)
    kept = await lab.draft(host, 5)
    partial.fault = "sync"
    await lab.action(partial, status="failed")
    for app in (running, stopped, kept):
        await lab.action(app)
    await lab.action(stopped, "stop")
    upload = kept.dir / "project/uploads/a.jpg"
    upload.parent.mkdir()
    upload.write_bytes(b"kept")
    await lab.action(kept, "remove", dict(remove_mode="keep_data"))
    saved = await lab.get(kept.path)
    await lab.session.aclose()
    await lab.start()
    detail = await lab.get(kept.path)
    summary = next(w for w in await lab.get("workloads") if w["id"] == detail["id"])
    for w in (detail, summary):
        assert w["uninstalled"] and all(w[k] == saved[k] for k in ("slug", "template_name", "config_revision"))
    assert detail["spec_json"] == saved["spec_json"] and upload.read_bytes() == b"kept"
    assert not kept.unit.exists() and not (kept.dir / "project/app").exists()
    await lab.draft(host, 5, want=409)
    await lab.call(kept.path, dict(template_name="only", spec_json=dict(executable="app")), "PATCH", 409)
    assert not (await lab.call(path)).get("delete_token")
    for app in (partial, running, stopped, kept):
        page = await lab.page(app.path)
        await expect(page.get_by_role("button", name="卸载", exact=True)).to_be_visible()
        await expect(page.get_by_role("button", name="删除草稿")).to_have_count(0)
        await page.close()
        assert (await lab.call(app.path, method="DELETE", want=409))["code"] == "WORKLOAD_REMOTE_ACTIVE"
        assert (await lab.get(app.path))["slug"] == app.dir.name
    print("454,456: partial, running, stopped, retained after restart and reference checks passed")

    page = await lab.page(host.path)
    await open_deletion(page, host.server)
    dialog = page.get_by_role("dialog")
    for label in ("5 个工作负载", "首次写入待核实", "草稿", "已卸载", "任务历史", "所有 Docker 卷", "外部挂载来源"):
        await expect(dialog).to_contain_text(label)
    await page.close()
    preview = await lab.call(host.path + "/delete-preview")
    assert len(preview["workloads"]) == 5 and set(preview["template_names"]) == {"only", "demo"}
    assert host.password not in json.dumps(preview)
    peer = await lab.host("beta", 2)
    other = await lab.draft(peer)
    await lab.action(other)
    host.trace.clear()
    await purge_history(lab, host)
    assert ("app1", "remove") not in host.trace
    for app in (partial, running, stopped, kept):
        assert not app.dir.exists() and not app.running and not app.unit.exists()
    assert templates.inventory(lab.folder.parent) == before
    assert other.running and len((await lab.call(path))["workloads"]) == 1
    assert (await lab.call("project-templates/only/delete-preview"))["delete_token"]
    await lab.operation("cleanup", "deferred", "only")
    assert templates.inventory(lab.folder.parent) == before
    await purge_history(lab, peer, True)
    assert other.running and other.dir.exists()
    print("512,519,527,530,531: mixed server deleted, shared template, both receipts and history after restart")


async def permissions(lab):
    await lab.scan("1")
    await lab.scan("2", "other")
    host, peer = await lab.host("alpha"), await lab.host("beta")
    path = host.path + "/delete-preview"
    preview = await lab.call(path)
    token = preview["delete_token"]
    another = (await lab.call(peer.path + "/delete-preview"))["delete_token"]
    foreign = (await lab.call("project-templates/demo/delete-preview"))["delete_token"]
    good = confirmation(host, token)
    for body in (dict(good, confirm_server_name="wrong"), dict(delete_token=token),
                 dict(good, workload_ids=[]), dict(force_local=True)):
        await lab.call(host.path, body, "DELETE", 400)
    for other in (another, foreign):
        for destroyed in (False, True):
            await lab.call(host.path, confirmation(host, other, destroyed), "DELETE", 400)
    page = await lab.page(host.path)
    await open_deletion(page, host.server)
    name = page.get_by_label("输入完整服务器名称以确认")
    submit = page.get_by_role("button", name="确认彻底删除")
    destroyed = page.get_by_label("原服务器已销毁，无法执行卸载")
    await expect(submit).to_be_disabled()
    await name.fill("wrong")
    await destroyed.check()
    await expect(submit).to_be_disabled()
    await page.get_by_role("button", name="取消").click()

    async def stale(token, active=False):
        for flag in (False, True):
            err = await lab.call(host.path, confirmation(host, token, flag), "DELETE", 409)
            if not active:
                assert err["details"]["reason"] == "preview_stale" and err["details"]["action"] == "preview_again"

    app = await lab.draft(host)
    await stale(token)
    token = (await lab.call(path))["delete_token"]
    await lab.call(app.path, dict(template_name="other", spec_json=dict(executable="app")), "PATCH")
    await stale(token)
    token = (await lab.call(path))["delete_token"]
    plan = await lab.preview(app)
    app.fault = "hold"
    job = await lab.call(app.path + "/actions/deploy", dict(deploy_token=plan["deploy_token"]), want=202)
    try:
        await asyncio.wait_for(app.sync_started.wait(), 5)
        assert (await lab.call(app.path, method="DELETE", want=409))["code"] == "WORKLOAD_BUSY"
        await stale(token, True)
        for resource, label, action, field in ((host.path, "彻底删除", "确认彻底删除", "delete_token"),
                ("project-templates/other", "删除模板 other", "确认删除", "delete_token")):
            if resource.startswith("project"):
                await page.goto(lab.url + "/#/project-templates")
            async with page.expect_response(lambda r: r.url.endswith(resource + "/delete-preview")) as response:
                await page.get_by_role("button", name=label, exact=True).click()
            check = await response.value
            data = (await check.json())["data"]
            assert check.status == 200 and data["blockers"] and field not in data
            assert all(b["reason"] and b["message"] for b in data["blockers"])
            if resource == host.path:
                assert job["task_id"] in data["active_tasks"]
                await name.fill(host.server["name"])
                await destroyed.check()
            await expect(page.get_by_role("button", name=action)).to_be_disabled()
            await page.get_by_role("dialog").get_by_role("button", name="取消").click()
    finally:
        app.allow_sync.set()
    await lab.poll("tasks/" + job["task_id"], "succeeded")
    print("245,453,514,515: wrong and missing confirmations, stale draft, active task and blocked UI passed")

    async def fail():
        op = await submit_deletion(lab.api, host.server)
        info = await lab.poll("server-deletions/" + op, "failed")
        assert info["reason"] and not info["completed"] and app.running
        assert (await lab.get(app.path))["template_name"] == "other"
        assert not (await lab.call("project-templates/other/delete-preview")).get("delete_token")

    await lab.session.aclose()
    await lab.start()
    password = host.password
    host.password = secrets.token_hex(24)
    await fail()
    await host.take_offline()
    lab.stack.callback(host.reserved.close)
    assert (await lab.call(app.path, method="DELETE", want=409))["code"] == "WORKLOAD_REMOTE_ACTIVE"
    data = await lab.call(path)
    assert password not in json.dumps(data) and data["workloads"][0]["requires_uninstall"]
    await fail()
    # A different listener occupies the original address. Count all SSH handshakes.
    import asyncssh
    connections = []

    class Witness(asyncssh.SSHServer):
        def connection_made(self, conn):
            connections.append(conn)
            conn.abort()

    host.reserved.close()
    listener = await asyncssh.listen(LOOPBACK, host.port, server_factory=Witness,
                                    server_host_keys=[asyncssh.generate_private_key("ssh-ed25519")])
    try:
        page = await lab.page(host.path)
        await open_deletion(page, host.server)
        destroyed = page.get_by_label("原服务器已销毁，无法执行卸载")
        await expect(destroyed).not_to_be_checked()
        await destroyed.check()
        await page.get_by_role("button", name="取消").click()
        await open_deletion(page, host.server)
        await expect(destroyed).not_to_be_checked()
        await destroyed.check()
        await page.get_by_label("输入完整服务器名称以确认").fill(host.server["name"])
        await page.get_by_role("button", name="确认彻底删除").click()
        await expect(page.get_by_text("仅清除了管理机记录，未执行远端卸载。")).to_be_visible()
        assert not connections and app.running
    finally:
        listener.close()
        await listener.wait_closed()
    print("454,513,520,529: credentials and offline fail closed, new endpoint received zero connections")


async def deletion(lab):
    await lab.scan("1")
    a = await lab.host("alpha", 5)
    for i in range(1, 6):
        await lab.action(await lab.draft(a, i))
    # All five passed preflight. Insert a new, unmanaged entry just before remove.
    a.third.clear()
    op = await submit_deletion(lab.api, a.server)
    try:
        await asyncio.wait_for(a.third.wait(), 10)
        occupant = a.apps["app3"].dir / "another-owner"
        occupant.write_text("keep")
    finally:
        a.release.set()
    progress = await lab.poll("server-deletions/" + op, "failed")
    items = progress["items"]
    assert progress["completed"] == 2 and [i["result"] for i in items] == [
        "uninstalled", "uninstalled", "failed", "not_started", "not_started"], items
    assert items[2]["reason"] and occupant.read_text() == "keep"
    work = await lab.get("workloads")
    assert {w["slug"] for w in work} == {"app3", "app4", "app5"}
    assert len((await lab.call("project-templates/demo/delete-preview"))["workloads"]) == 3
    assert all(app.running == (i > 2) for i, app in enumerate(a.apps.values(), 1))
    page = await lab.page(a.path)
    await page.reload()
    await expect(page.locator(".servers-feedback details")).to_contain_text("删除失败")
    await expect(page.locator(".servers-feedback details")).to_contain_text("2/5")
    for item in items:
        await expect(page.locator(".servers-feedback details")).to_contain_text(item["workload_id"])
    await page.close()
    occupant.unlink()
    op = await submit_deletion(lab.api, a.server)
    await lab.poll("server-deletions/" + op, "succeeded")
    print("522: new occupant after precheck, failure at third removal, 2/5 after reload and safe retry")

    host = await lab.host("beta")
    retired = await lab.draft(host)
    await lab.action(retired)
    await lab.action(retired, "remove", dict(remove_mode="full"))
    page = await lab.page(host.path)
    await open_deletion(page, host.server)
    await expect(page.get_by_role("dialog")).to_contain_text("0 个工作负载")
    await expect(page.get_by_role("dialog")).to_contain_text("任务历史")
    await page.get_by_role("button", name="取消").click()
    original = host.server
    key = "stackpier.delete." + original["id"]
    invalid = "d70311a3-a4b0-48ca-ac87-5ccc5838a8b9"
    deletes = []
    page.on("request", lambda r: deletes.append(r.url) if r.method == "DELETE" else None)

    async def check(message, fail=False):
        await page.evaluate("([key, id]) => sessionStorage.setItem(key, id)", [key, invalid])
        hits = []

        async def read(route):
            hits.append(route.request.url)
            if fail:
                await route.abort()
            else:
                await route.continue_()

        await page.route("**/api/v1/servers", read)
        async with page.expect_response(lambda r: r.url.endswith("server-deletions/" + invalid)) as response:
            await page.reload()
        reply = await response.value
        assert reply.status == 404 and (await reply.json())["error"]["code"] == "NOT_FOUND"
        await expect(page.get_by_text(message)).to_be_visible()
        assert hits and not deletes
        await page.unroute("**/api/v1/servers", read)

    await check("未取得本次回执，原服务器记录仍在。")
    await check("删除结果待核实，请重新查询。", True)
    op = await submit_deletion(lab.api, host.server)
    await lab.poll("server-deletions/" + op, "succeeded")
    await lab.register(host)
    assert host.server["id"] != original["id"] and host.server["host"] == original["host"]
    await check("原服务器记录已不存在，无法取得本次回执。")
    assert (await lab.get(host.path))["id"] == host.server["id"]
    print("512,527,528: history only, 404 with original present, failed list, and new same-address ID")


async def namespace(lab):
    import asyncssh

    await lab.scan("1")
    host = await lab.host("alpha", 3)
    for i, reason in enumerate(("atomic", "rename_new"), 1):
        app = await lab.draft(host, i)
        original = getattr(app.runtime, reason)
        seen = []

        def fault(path, *args, **kwargs):
            if reason == "atomic" and path.name == "identity.json":
                seen.append(path)
                raise OSError("identity failure")
            if reason == "rename_new":
                seen.append(path)
                assert args[0] == app.dir
                app.dir.mkdir()
                (app.dir / "foreign").write_bytes(b"owner")
            return original(path, *args, **kwargs)

        setattr(app.runtime, reason, fault)
        try:
            await lab.action(app, status="failed")
        finally:
            setattr(app.runtime, reason, original)
        assert len(seen) == 1 and not seen[0].exists() and not app.running
        if reason == "atomic":
            assert not app.dir.exists()
        else:
            assert templates.inventory(app.dir) == {"foreign": b"owner"}
    print("471: identity preparation error and last-moment namespace collision preserved destination")
    live = await lab.draft(host, 3)
    await lab.action(live)
    record = live.dir / "state/identity.json"
    identity = record.read_bytes()
    await lab.action(live, "remove", dict(remove_mode="keep_data"))
    retained = {"state": None, "project": None, "state/identity.json": identity}
    assert templates.inventory(live.dir) == retained
    record.write_text(json.dumps({**json.loads(identity), "workload_id": host.apps["app1"].path.split("/")[1]}))
    foreign = templates.inventory(live.dir)
    assert not (await lab.preview(live)).get("deploy_token")
    await lab.action(live, "remove", dict(remove_mode="full"), "failed")
    assert templates.inventory(live.dir) == foreign
    record.write_bytes(identity)
    await lab.action(live)
    print("488: empty kept project retained its identity and refused another workload's identity")
    before = templates.inventory(live.dir)
    await host.disconnect()
    host.listener.update(server_host_keys=[asyncssh.generate_private_key("ssh-ed25519")])
    host.trace.clear()
    for endpoint, body in (("/deploy-preview", None), ("/actions/stop", None), ("/actions/restart", None),
                           ("/actions/remove", dict(remove_mode="full"))):
        r = await lab.api.post(live.path + endpoint, data=body)
        result = await r.json()
        if r.status == 202:
            await lab.poll("tasks/" + result["data"]["task_id"], "failed")
        else:
            assert r.status in (409, 422, 502) or r.status == 200 and result["data"]["conflicts"], r.status
        assert live.running and not host.trace and templates.inventory(live.dir) == before
    print("475: changed SSH fingerprint vetoed deploy, control and removal before remote writes")



async def rename(lab):
    # Optionally create the installation with a pre-UUID M6 executable.
    current = lab.manager
    old = os.getenv("STACKPIER_LEGACY_BINARY")
    if old:
        await lab.session.aclose()
        lab.db.parent.rename(lab.root / "unused-empty-db")
        lab.manager = lab.root / ("legacy.exe" if os.name == "nt" else "legacy")
        shutil.copy2(old, lab.manager)
        await lab.start()
    v1 = await lab.scan("1")
    host = await lab.host("alpha", 2)
    app = await lab.draft(host)
    kept = await lab.draft(host, 2)
    prior = await lab.action(app)
    await lab.action(kept)
    await lab.action(kept, "remove", dict(remove_mode="keep_data"))
    identity = app.dir / "state/identity.json"
    if old:
        assert json.loads(identity.read_bytes())["template_name"] == "demo"
        await lab.session.aclose()
        lab.manager = current
        await lab.start()
    template, = await lab.get("project-templates")
    change = dict(template_id=template["template_id"], template_name="orders")
    path = "project-templates/demo"
    original = identity.read_bytes()
    identity.write_text(json.dumps({**json.loads(original), "workload_id": "foreign"}))
    await lab.call(path, change, "PATCH", 409)
    assert lab.folder.is_dir() and json.loads(identity.read_bytes())["workload_id"] == "foreign"
    identity.write_bytes(original)
    with closing(sqlite3.connect(lab.db)) as db, db:
        db.execute("UPDATE servers SET status='offline'")
    await lab.call(path, change, "PATCH", 409)
    assert identity.read_bytes() == original
    with closing(sqlite3.connect(lab.db)) as db, db:
        db.execute("UPDATE servers SET status='online'")
    # Exercise recovery without a previous executable too. A retained
    # instance has only its identity file, no publication to reconstruct.
    retained = kept.dir / "state/identity.json"
    if not old:
        owner = json.loads(retained.read_bytes())
        assert owner.pop("template_id") == template["template_id"]
        retained.write_text(json.dumps(dict(owner, template_name="demo")))
        with closing(sqlite3.connect(lab.db)) as db, db:
            db.execute("UPDATE workloads SET template_identity='legacy' WHERE id=?", (kept.path.split("/")[1],))
    write = kept.runtime.atomic

    def lost_reply(file, *args, **kwargs):
        write(file, *args, **kwargs)
        if file == retained:
            raise OSError("lost migration receipt")

    kept.runtime.atomic = lost_reply
    host.hold_check = True
    pending = asyncio.create_task(lab.call(path, change, "PATCH", 409))
    try:
        await asyncio.wait_for(host.checking.wait(), timeout=5)
        await lab.call(path + "/scan", want=409)
        await lab.call(app.path + "/actions/restart", want=409)
    finally:
        host.resume.set()
    failure = await pending
    assert failure["details"]["reason"] == "migration_incomplete"
    assert lab.folder.is_dir() and json.loads(retained.read_bytes())["template_id"] == template["template_id"]
    kept.runtime.atomic = write
    await lab.session.aclose()
    await lab.start()
    token = (await lab.preview(app))["deploy_token"]
    changed = await lab.call(path, change, "PATCH")
    assert changed["template_id"] == template["template_id"] and changed["latest_version"] == v1
    assert not lab.folder.exists() and app.running
    for instance in (app, kept):
        owner = json.loads((instance.dir / "state/identity.json").read_bytes())
        assert owner["template_id"] == changed["template_id"] and "template_name" not in owner
        assert (await lab.get(instance.path))["template_name"] == "orders"
    assert (await lab.get("tasks/" + prior["id"]))["template_name"] == "demo"
    await lab.call(app.path + "/actions/deploy", dict(deploy_token=token), want=409)
    changed = await lab.call("project-templates/orders", dict(change, template_name="renamed"), "PATCH")
    assert changed["template_id"] == template["template_id"]
    await lab.session.aclose()
    await lab.start()
    await lab.scan("foreign")
    assert (await lab.get(app.path))["template_id"] == changed["template_id"]
    await lab.action(app, "restart")
    await lab.scan("2", "renamed")
    await lab.action(app)
    await lab.action(kept)
    for instance in (app, kept):
        assert (instance.dir / "project/app").read_text() == "2"
        await lab.action(instance, "remove", dict(remove_mode="full"))
    print("UUID rename, online ownership checks, name reuse, deployment and removal passed")


if __name__ == "__main__":
    asyncio.run(run_cases(relations, lifecycle, permissions, deletion, namespace, rename))
