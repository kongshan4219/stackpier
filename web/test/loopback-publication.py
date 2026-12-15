"""M6 deployment and publication checks using the packaged manager."""
import asyncio
from contextlib import closing
import json
import os
from pathlib import Path
import sqlite3

from playwright.async_api import expect
from boundary_fixture import fixture, run_cases, templates
from browser_trust_fixture import template_dir


def count_tasks(lab):
    with closing(sqlite3.connect(lab.db)) as db:
        return db.execute("SELECT COUNT(*) FROM tasks").fetchone()[0]


async def restricted(lab, app, reason, timer=False):
    w = await lab.get(app.path)
    summary = next(row for row in await lab.get("workloads") if row["id"] == w["id"])
    assert w["start_block_reason"] == summary["start_block_reason"] == reason
    page = await lab.page(app.path)
    count = count_tasks(lab)
    controls = (("start", "启用计划"), ("trigger", "立即触发")) if timer else (("start", "启动"), ("restart", "重启"))
    for action, label in controls:
        await expect(page.get_by_role("button", name=label, exact=True)).to_be_disabled()
        err = await lab.call(app.path + "/actions/" + action, want=409)
        assert err["code"] == "CONFLICT" and err["details"]["reason"] == reason, err
    for label in ("预览部署", "停用计划" if timer else "停止", "查看日志", "编辑配置", "卸载"):
        await expect(page.get_by_role("button", name=label, exact=True)).to_be_enabled()
    await page.close()
    assert count_tasks(lab) == count


async def publication(lab):
    await lab.scan("1")
    host = await lab.host("alpha", 3)
    for i, kind in enumerate(("binary", "systemd_service", "systemd_timer"), 1):
        timer = kind == "systemd_timer"
        spec = dict(executable="app") if i == 1 else dict(exec_start="/bin/date")
        if timer:
            spec.update(schedule_type="on_calendar", schedule="daily")
        app = await lab.draft(host, i, type=kind, desired_state="enabled" if timer else "running",
                              spec_json=spec, env_json={"PRIVATE": "hidden-value"})
        release = app.dir / "state/release.json"
        # Fail the final local transaction after a real remote publication.
        with closing(sqlite3.connect(lab.db)) as db, db:
            db.execute("""CREATE TRIGGER reject_terminal BEFORE UPDATE OF status ON tasks
                        WHEN NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'completion failure'); END""")
        job = await lab.action(app, status="failed")
        with closing(sqlite3.connect(lab.db)) as db, db:
            db.execute("DROP TRIGGER reject_terminal")
        proof = json.loads(release.read_bytes())
        assert proof["task_id"] == job["id"] and proof["workload_id"] == app.path.split("/")[1]
        assert proof["version"] == job["target_version"] and proof["config_revision"] == job["config_revision"]
        # A concurrent refresh may acquire a newer sync_generation before
        # our receipt commits. Observe its result without replaying deploy.
        detail = await lab.call(app.path + "/sync")
        for _ in range(50):
            if detail["deployed_version"] == proof["version"] and detail["deployed_revision"] == proof["config_revision"]:
                break
            await asyncio.sleep(.1)
            detail = await lab.get(app.path)
        assert detail["deployed_version"] == proof["version"] and detail["deployed_revision"] == proof["config_revision"]
        assert app.calls.count("publish") == 1 and not detail["start_block_reason"]
        assert (await lab.get("tasks/" + job["id"]))["status"] == "failed"
        print(kind, "315: rejected successful terminal commit, reconciled once without replay")

        if timer:
            app.fault = "sync"
            await lab.action(app, status="failed")
            await restricted(lab, app, "sync_incomplete", True)
            assert not app.scheduled and not app.autostart and not app.triggers
            await lab.action(app)
            continue

        baseline = release.read_bytes()
        original = (app.dir / "project/app").read_bytes()
        await lab.scan(kind + "-2")
        final = await lab.scan(kind + "-3")
        actual = app.system
        calls = []

        def system(action, unit):
            calls.append(action)
            if app.fault == "stop" and action == "stop":
                app.fault = None
                raise app.runtime.Refused("stop_failed")
            result = actual(action, unit)
            if app.fault == "status" and action == "start":
                app.running = False
                app.fault = None
            return result

        app.runtime.system = system
        for fault in ("verify", "stop"):
            app.fault = fault
            normal = app.project_request

            async def damaged(process, q):
                if app.fault == "verify" and q["Op"] == "verify":
                    app.fault = None
                    (Path(q["Stage"]) / q["Hashes"][0]).write_bytes(b"broken")
                await normal(process, q)

            app.project_request = damaged
            try:
                failure = await lab.action(app, status="failed")
            finally:
                app.project_request = normal
            assert failure["error_details"]["stage"] and app.fault is None
            assert app.running and (app.dir / "project/app").read_bytes() == original
            assert not (await lab.get(app.path))["start_block_reason"]
        calls.clear()
        for fault, reason in (("env", "env_write_failed"), ("unit", "unit_write_failed"), ("reload", "reload_failed"),
                              ("publish", "start_failed"), ("status", "release_unverified")):
            app.fault = fault
            task = await lab.action(app, status="failed")
            error = task["error_details"]
            assert error["stage"] == "publish" and error["reason"] == reason, error
            if fault == "env":
                assert calls.count("stop") == 1
            assert release.read_bytes() == baseline and (await lab.get(app.path))["synced_version"] == final
            assert (app.dir / "project/app").read_text() == kind + "-3"
            assert "fixture" in task["output"] and "hidden-value" not in json.dumps(task)
        await restricted(lab, app, "release_unverified")
        await lab.call(app.path, dict(name="edited"), "PATCH")
        await lab.session.aclose()
        await lab.start()
        await restricted(lab, app, "release_unverified")
        await lab.action(app, "stop")
        await lab.action(app)
        assert app.running and not (await lab.get(app.path))["start_block_reason"]
        await lab.action(app, "restart")
        await lab.call(app.path, dict(desired_state="stopped"), "PATCH")
        calls.clear()
        await lab.action(app)
        assert "start" not in calls and not app.running and not app.enabled
        print(kind, "307,324,329,330: transfer, stop, publish faults, restart, repair and stopped deploy")


async def editor(lab):
    host = await lab.host("alpha")
    await lab.scan("entry", "missing")
    template_dir(lab.root, "missing").rename(lab.root / "moved")
    await lab.scan("entry", "locked")
    locked = template_dir(lab.root, "locked")
    (locked / ".stackpier-lock").touch()
    (locked / "outside").write_text("pending")
    fresh = lab.folder.parent / "fresh"
    fresh.mkdir()
    (fresh / "app").write_text("new")
    lab.folder.mkdir()
    (lab.folder / "sub").mkdir()
    await lab.scan("1")
    (lab.folder / "pending").write_text("unregistered")
    for name in ("missing", "fresh"):
        await lab.draft(host, name=name, want=409)
    page = await lab.page("workloads")
    button = lambda name: page.get_by_role("button", name=name, exact=True)
    combo = lambda name: page.get_by_role("combobox", name=name, exact=True)
    await button("新建工作负载").click()
    selector = combo("项目模板")
    for name in ("missing", "fresh"):
        await expect(selector.locator("option").filter(has_text=name)).to_be_disabled()
    await expect(button("立即扫描 · locked")).to_have_count(0)
    for name in ("locked", "demo"):
        await selector.select_option(value=template_dir(lab.root, name).name)
        if name == "demo":
            await button("确认更换").click()
        await expect(combo("程序文件").locator("option")).to_have_text(["选择文件", "app"])
    await button("立即扫描 · fresh").click()
    await expect(selector.locator("option").filter(has_text="fresh")).to_be_enabled()
    fresh = template_dir(lab.root, "fresh")
    await button("确认更换").click()
    await expect(selector).to_have_value(fresh.name)
    await expect(combo("程序文件").locator("option")).to_have_text(["选择文件", "app"])
    await button("取消").click()
    print("260,262: disabled unregistered and missing options, registered paths only and in-form scan")
    app = await lab.draft(host, spec_json=dict(executable="app", working_dir="sub"))
    await lab.call(app.path, dict(template_name="missing", spec_json=dict(executable="app")), "PATCH", 409)
    await page.goto(lab.url + "/#/" + app.path)
    for bad in ("app", "sub"):
        await button("编辑配置").click()
        await expect(combo("程序文件")).to_have_value("app")
        await page.get_by_label("显示名称").fill("retain my draft")
        if bad == "app":
            (lab.folder / "app").unlink()
        else:
            (lab.folder / "sub").rmdir()
            (lab.folder / "sub").write_text("not a directory")
        await lab.operation()
        async with page.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith(app.path)) as response:
            await button("保存配置").click()
        reply = await response.value
        assert reply.status in (400, 409)
        assert bad in json.dumps((await reply.json())["error"]["details"])
        await expect(page.get_by_label("显示名称")).to_have_value("retain my draft")
        await expect(page.get_by_role("dialog").get_by_role("alert").first).to_contain_text(bad)
        await button("取消").click()
        if bad == "sub":
            (lab.folder / "sub").unlink()
            (lab.folder / "sub").mkdir()
        await lab.scan("repaired")
        await page.reload()
    print("267: missing entry and changed working directory blocked save without losing input")
    submitted = []
    page.on("request", lambda r: submitted.append(r.url) if r.url.endswith("/actions/deploy") else None)
    for i, change in enumerate(("version", "config", "template"), 1):
        await button("预览部署").click()
        await expect(button("确认部署")).to_be_visible()
        if change == "version":
            await lab.scan("latest")
        elif change == "config":
            await lab.call(app.path, dict(name="changed"), "PATCH")
        else:
            await lab.call(app.path, dict(template_name="fresh", spec_json=dict(executable="app")), "PATCH")
        async with page.expect_response(lambda r: r.url.endswith("/actions/deploy")) as response:
            await button("确认部署").click()
        reply = await response.value
        err = (await reply.json())["error"]
        assert reply.status == 409 and err["code"] == "CONFLICT"
        assert err["details"]["reason"] == "preview_stale" and err["details"]["action"] == "preview_again"
        await expect(button("确认部署")).to_have_count(0)
        await expect(button("预览部署")).to_be_enabled()
        assert len(submitted) == i and not count_tasks(lab) and not app.dir.exists()
    plan = await lab.preview(app)
    (fresh / "app").rename(fresh / "new-path")
    await lab.operation(name="fresh")
    await lab.call(app.path + "/actions/deploy", dict(deploy_token=plan["deploy_token"]), want=409)
    assert not (await lab.preview(app)).get("deploy_token") and not count_tasks(lab)
    print("248,267,304: stale version, config, template and removed entry denied before acceptance")


async def observations(lab):
    v1 = await lab.scan("1")
    host = await lab.host("alpha", 3)
    app = await lab.draft(host)

    async def read_only(versions):
        before = templates.inventory(host.root)
        n = count_tasks(lab)
        host.trace.clear()
        flags = app.running, app.enabled, app.scheduled, app.autostart
        plan = await lab.preview(app)
        assert plan["sync_versions"] == versions and plan["deploy_token"], plan["sync_versions"]
        assert n == count_tasks(lab) and before == templates.inventory(host.root)
        assert flags == (app.running, app.enabled, app.scheduled, app.autostart)
        assert all(op == "inspect" for slug, op in host.trace), host.trace

    await read_only([v1])
    app.fault = "publish"
    await lab.action(app, status="failed")
    await restricted(lab, app, "release_unverified")
    await lab.call(app.path + "/logs", method="GET")
    await lab.action(app, "stop")
    await lab.action(app)
    await read_only([v1])
    v2 = await lab.scan("2")
    v3 = await lab.scan("3")
    await read_only([v2, v3])
    app.fault = "sync"
    await lab.action(app, status="failed")
    await read_only([v2, v3])
    await lab.action(app)
    await lab.action(app, "remove", dict(remove_mode="keep_data"))
    await read_only([v3])
    await lab.action(app)
    print("300,330: all preview paths read-only, first failed activation supported stop and repair")

    for i, field in enumerate(("task_id", "config_revision"), 2):
        app = await lab.draft(host, i)
        old = await lab.action(app)
        await lab.call(app.path, dict(env_json={"VALUE": "new"}), "PATCH")
        release = app.dir / "state/release.json"
        atomic = app.runtime.atomic
        original = []

        def replace(path, data, *args, **kwargs):
            if path == release:
                original.append(data.copy())
                data = dict(data)
                data[field] = old["id"] if field == "task_id" else old["config_revision"]
            return atomic(path, data, *args, **kwargs)

        app.runtime.atomic = replace
        failed = await lab.action(app, status="failed")
        app.runtime.atomic = atomic
        assert original[0]["task_id"] == failed["id"] and app.running
        await restricted(lab, app, "release_unverified")
        assert (await lab.get(app.path))["deployed_revision"] == old["config_revision"]
        with closing(sqlite3.connect(lab.db)) as db:
            assert db.execute("SELECT version FROM recovery_version_refs WHERE workload_id=?",
                              (app.path.split("/")[1],)).fetchone() == (v3,)
        calls = app.calls.count("publish")
        # Restore the exact captured record, then reconcile without replay.
        atomic(release, original[0])
        synced = await lab.call(app.path + "/sync")
        assert synced["deployed_revision"] == failed["config_revision"] and not synced["start_block_reason"]
        assert app.calls.count("publish") == calls
    print("316: old task or wrong revision alone cannot acknowledge a running service")

    page = await lab.page(app.path)
    requests = []
    for reason in ("preview_stale", "future_unknown_reason"):
        async def intercept(route):
            requests.append(route.request.url)
            await route.fulfill(status=409, json={"error": dict(code="CONFLICT", message="现场变化，请核实最新范围",
                details=dict(reason=reason, action="preview_again"))})

        await page.route("**/deploy-preview", intercept)
        await page.get_by_role("button", name="预览部署").click()
        await expect(page.get_by_role("alert")).to_contain_text("现场变化，请核实最新范围")
        await page.unroute("**/deploy-preview", intercept)
        await expect(page.get_by_role("button", name="确认部署")).to_have_count(0)
    assert len(requests) == 2
    print("250: changed warning and unknown reason visible without retries")


async def compose(lab):
    cli = fixture("browser-compose")
    target = cli.Target(lab.root / "compose")
    await target.launch()
    lab.stack.push_async_callback(target.stop_listening)
    await lab.register(target)
    target.apps = {"app1": target}
    folder = lab.folder
    (folder / "ops").mkdir(parents=True)
    (folder / "backend").mkdir()
    (folder / "backend/Custom").write_bytes(b"FROM scratch")
    (folder / "ops/.env").write_bytes(b"TAG=default")
    source = dict(context="../backend", dockerfile="Custom")
    bind = dict(type="bind", source="../data/cache", target="/cache", bind=dict(create_host_path=True))
    model = dict(services=dict(api=dict(image="local:$TAG", build=source, restart="always", volumes=[bind]),
                                migrate=dict(build=source), db=dict(image="db")))

    async def scan():
        (lab.folder / "ops/stack").write_text(json.dumps(model))
        assert (await lab.operation())["counts"]["registered"] == 1
        return (await lab.get("project-templates/demo/versions"))[0]["version"]

    await scan()
    await lab.draft(target, type="docker_compose", desired_state="stopped", spec_json=dict(compose_file="ops/stack"),
                    env_json=dict(TAG="platform", PRIVATE="hidden-value"))
    # Missing sources for long optional, short and externally rooted binds use
    # the same candidate checks. Never pass an unapproved source to Docker.
    for value, permit in (("../data/cache:/cache", True), ("../backend/missing:/cache", False),
                          ("../../outside:/cache", False), ("/does-not-exist-m6-fixture:/cache", False)):
        model["services"]["api"]["volumes"] = [value]
        await scan()
        plan = await lab.preview(target)
        assert bool(plan.get("deploy_token")) == permit and not target.events, plan.get("conflicts")
        if permit:
            assert plan["create_directories"] == ["data", "data/cache"]
    model["services"]["api"]["volumes"] = [bind]
    for bad in ("/absolute", "../../outside", "https://example.invalid/repo.git"):
        source["context"] = bad
        await scan()
        issue = await lab.preview(target)
        assert issue["conflicts"] and not issue.get("deploy_token") and not target.events
    source["context"] = "../backend"
    for bad in ("../../outside", "../backend/missing"):
        bind["source"] = bad
        await scan()
        assert not (await lab.preview(target)).get("deploy_token") and not target.events
    bind["source"] = "../data/cache"
    for policy in ("never", "missing", "always", None):
        db = model["services"]["db"]
        if policy:
            db["pull_policy"] = policy
        else:
            db.pop("pull_policy")
        await scan()
        target.events.clear()
        before = templates.inventory(target.root)
        plan = await lab.preview(target)
        assert plan.get("deploy_token") and not target.events and before == templates.inventory(target.root)
        await lab.action(target)
        assert [rest[-1] for op, rest in target.events if op == "build"] == ["api", "migrate"]
        expected = [] if policy == "never" else [["db"]] if policy else [["--policy", "missing", "db"]]
        assert [rest for op, rest in target.events if op == "pull"] == expected, target.events
        assert "--no-start" in target.events[-1][1] and "--wait" not in target.events[-1][1]
        assert all(c["State"]["Status"] == "created" for c in target.containers.values())
    print("278,279,282,293: rejected build and bind sources, pull policies and stopped-first mode")

    receipt = target.dir / "state/release.json"
    for fault, reason in (("up", "compose_up"), ("bad_policy", "restart_policy_mismatch"),
                          ("bad_image", "image_mismatch"), ("bad_bind", "volume_mismatch")):
        before = receipt.read_bytes()
        target.fault = fault
        failed = await lab.action(target, status="failed")
        assert failed["error_details"]["reason"] == reason, failed["error_details"]
        assert not target.fault and receipt.read_bytes() == before and target.containers
        assert all(c["State"]["Status"] == "created" for c in target.containers.values())
        assert (target.dir / "project/ops/stack").read_bytes() == (lab.folder / "ops/stack").read_bytes()
        assert "down" not in [event for event, args in target.events]
        await lab.action(target)
    print("326: stopped mode up failure, restart policy, image and volume post-checks preserved prior receipt")

    await lab.action(target, "start")
    before = receipt.read_bytes()
    previous = json.loads(before)
    model["services"].pop("db")
    v2 = await scan()
    v3 = await lab.scan("extra")
    plan = await lab.preview(target)
    assert plan["removed_services"] == [dict(service="db", container="db-1")]
    assert plan["sync_versions"] == [v2, v3]
    original = target.project_request
    foreign = "f" * 64
    async def occupy(process, q):
        if q["Op"] == "publish":
            db = next(c for c in target.containers.values() if c["Name"] == "/db-1")
            target.containers[foreign] = dict(db, Id=foreign, Name="/db-2")
        await original(process, q)

    target.project_request = occupy
    generation = target.generation
    try:
        await lab.action(target, status="failed")
        assert foreign in target.containers and target.generation == generation and receipt.read_bytes() == before
    finally:
        target.project_request = original
        target.containers.pop(foreign, None)
    target.fault = "up"
    await lab.action(target, status="failed")
    assert receipt.read_bytes() == before and all(c["State"]["Status"] == "created" for c in target.containers.values())
    w = await lab.get(target.path)
    assert w["deployed_version"] == previous["version"] and w["synced_version"] == v3
    await lab.action(target)
    assert not any(c["Name"] == "/db-1" for c in target.containers.values())
    print("294,314: stopped orphan removal and v1 to v3 failure retained v1 while files reached v3")

    with closing(sqlite3.connect(lab.db)) as db, db:
        db.execute("""CREATE TRIGGER reject_terminal BEFORE UPDATE OF status ON tasks
                    WHEN NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'completion failure'); END""")
    await lab.call(target.path, dict(desired_state="running"), "PATCH")
    job = await lab.action(target, status="failed")
    with closing(sqlite3.connect(lab.db)) as db, db:
        db.execute("DROP TRIGGER reject_terminal")
    gen = target.generation
    actual = json.loads(receipt.read_bytes())
    assert actual["task_id"] == job["id"]
    assert (await lab.call(target.path + "/sync"))["deployed_revision"] == job["config_revision"]
    assert target.generation == gen and (await lab.get("tasks/" + job["id"]))["status"] == "failed"

    normal = target.project_request

    async def stale(process, q):
        if q["Op"] != "publish":
            return await normal(process, q)
        result = target.runtime.reply(q, target.dir, target.unit)
        assert not result.get("error")
        data = json.loads(receipt.read_bytes())
        assert data["task_id"] != actual["task_id"] and data["version"] == actual["version"]
        data["task_id"] = actual["task_id"]
        receipt.write_text(json.dumps(data))
        process.exit(1)

    target.project_request = stale
    await lab.action(target, status="failed")
    assert target.generation == gen + 1 and (await lab.get(target.path))["start_block_reason"]
    print("315,343: restored Compose terminal evidence once, rejected newer timestamp for wrong task")


async def interruption(lab):
    await lab.session.aclose()
    await lab.start(crash=True)
    v1 = await lab.scan("one")
    host = await lab.host("alpha")
    app = await lab.draft(host)
    original = app.project_request
    done = asyncio.Event()
    release = asyncio.Event()

    async def lost(process, q):
        if q["Op"] == "publish":
            result = app.runtime.reply(q, app.dir, app.unit)
            assert not result.get("error")
            app.calls.append("publish")
            done.set()
            await asyncio.wait_for(release.wait(), 20)
            return
        await original(process, q)

    app.project_request = lost
    plan = await lab.preview(app)
    job = await lab.call(app.path + "/actions/deploy", dict(deploy_token=plan["deploy_token"]), want=202)
    try:
        await asyncio.wait_for(done.wait(), 10)
        assert json.loads((app.dir / "state/release.json").read_bytes())["task_id"] == job["task_id"]
        await lab.session.aclose()
    finally:
        release.set()
        app.project_request = original
    await lab.start()
    task = "tasks/" + job["task_id"]
    interrupted = await lab.get(task)
    assert interrupted["status"] == "failed" and interrupted["error_code"] == "TASK_INTERRUPTED"
    assert (await lab.call(app.path + "/sync"))["deployed_version"] == v1
    assert app.calls.count("publish") == 1 and (await lab.get(task)) == interrupted
    print("315: manager killed after remote release, TASK_INTERRUPTED unchanged after reconciliation")

    v2, v3 = await lab.scan("two"), await lab.scan("three")
    async def fail_third(process, q):
        if q["Op"] == "sync" and q["Manifest"]["version"] == v3:
            app.fault = "sync"
        await original(process, q)

    app.project_request = fail_third
    await lab.action(app, status="failed")
    app.project_request = original
    w = await lab.get(app.path)
    assert w["synced_version"] == v2 and w["deployed_version"] == v1 and w["sync_target_version"] == v3
    await restricted(lab, app, "sync_incomplete")
    await lab.call(app.path + "/logs", method="GET")
    await lab.action(app, "stop")
    await lab.action(app)
    for first in (False, True):
        if first:
            await lab.action(app, "remove", dict(remove_mode="full"))
            app = await lab.draft(host)
        else:
            (app.dir / "project/app").write_bytes(b"drift")
        app.fault = "sync"
        await lab.action(app, status="failed")
        await restricted(lab, app, "sync_incomplete")
        await lab.action(app)
        assert not (await lab.get(app.path))["start_block_reason"]
    print("311: v1/v2/v3, same-version repair and initial interruption block both control paths")


async def sequence(lab):
    host = await lab.host("alpha", 2)
    v1 = await lab.scan("1")
    a = await lab.draft(host)
    b = await lab.draft(host, 2)
    path = a.path + "/actions/deploy"
    right = (await lab.preview(a))["deploy_token"]
    wrong = (await lab.preview(b))["deploy_token"]
    for payload in ({}, dict(deploy_token=wrong), dict(deploy_token=right, target_version=v1),
                    dict(deploy_token=right, delete_paths=["app"])):
        await lab.call(path, payload, want=400)
    assert count_tasks(lab) == 0 and not a.dir.exists()
    await lab.call(a.path + "?force_local=true", method="DELETE", want=400)

    pins, transfers = [], []
    original = a.project_request
    async def observe(process, q):
        if q["Op"] == "verify":
            transfers.extend((Path(q["Stage"]) / h).read_bytes() for h in q["Hashes"])
        if q["Op"] == "sync":
            with closing(sqlite3.connect(lab.db)) as db:
                pins.append([v for v, in db.execute("SELECT version FROM task_version_refs ORDER BY version")])
        await original(process, q)

    a.project_request = observe
    await lab.action(a, data=dict(deploy_token=right))
    assert pins == [[v1]] and transfers == [b"1"]
    await lab.call(a.path + "?force_local=true", method="DELETE", want=400)
    v2 = await lab.scan("2")
    await lab.call(a.path, dict(name="v2"), "PATCH")
    a.fault = "publish"
    await lab.action(a, status="failed")
    (lab.folder / "temporary").write_bytes(b"only in 3")
    (lab.folder / "gone").mkdir()
    v3 = await lab.scan("2")
    (lab.folder / "temporary").unlink()
    (lab.folder / "gone").rmdir()
    v4 = await lab.scan("2")
    project = a.dir / "project"
    plan = await lab.preview(a)
    assert [plan[k] for k in ("deployed_version", "synced_version", "target_version")] == [v1, v2, v4]
    assert plan["sync_versions"] == [v2, v3, v4] and plan["config_revision"] == 2 and plan["has_pending_changes"], (
        plan["sync_versions"], plan["config_revision"], plan["has_pending_changes"])
    assert plan["file_changes"]["added"] == plan["file_changes"]["deleted"], plan["file_changes"]
    pins.clear()
    transfers.clear()
    await lab.action(a)
    assert pins and all(refs == [v2, v3, v4] for refs in pins), pins
    assert transfers == [b"only in 3"] and not (project / "temporary").exists() and not (project / "gone").exists()
    print("301,303,306: v1 release, v2 synced, v3 transient file and directory, v4 target", plan["file_changes"])

    stamp = (project / "app").stat()
    (project / "app").write_text("X")
    os.utime(project / "app", ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
    runtime = project / "runtime"
    runtime.write_bytes(b"retained")
    assert (await lab.preview(a))["unexpected_overwrites"]
    pins.clear()
    await lab.action(a)
    assert pins == [[v4]] and (project / "app").read_text() == "2"
    (project / "app").unlink()
    (project / "app").mkdir()
    assert "deploy_token" not in await lab.preview(a)
    (project / "app").rmdir()
    assert (await lab.preview(a))["repairs"]
    await lab.action(a)
    assert (project / "app").read_bytes() == b"2" and runtime.read_bytes() == b"retained"
    await lab.action(a, "remove", dict(remove_mode="keep_data"))
    v5 = await lab.scan("5")
    pins.clear()
    await lab.action(a)
    assert pins == [[v5]] and runtime.read_bytes() == b"retained"
    print("309,355,455: same-size same-time drift and type change, first, same and kept-data refs")

    # An intermediate version without the final executable may be replayed,
    # but it may never take over an existing runtime path.
    (lab.folder / "app").unlink()
    (lab.folder / "runtime").write_bytes(b"conflict")
    await lab.operation()
    (lab.folder / "runtime").unlink()
    await lab.scan("7")
    issue = await lab.preview(a)
    assert issue["conflicts"][0]["path"] == "runtime" and not issue.get("deploy_token")
    assert (project / "app").read_bytes() == b"5" and runtime.read_bytes() == b"retained"
    runtime.rename(lab.root / "reserved")
    await lab.action(a)
    assert (project / "app").read_bytes() == b"7" and not runtime.exists()
    print("305: intermediate-only runtime conflict denied, missing intermediate executable allowed")



if __name__ == "__main__":
    asyncio.run(run_cases(publication, editor, observations, compose, interruption, sequence))
