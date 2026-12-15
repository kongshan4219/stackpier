"""M6 record boundaries on the packaged backend, real SSH/SFTP and isolated files."""
import asyncio
from contextlib import closing
import hashlib
import importlib.util
import json
from pathlib import Path
import secrets
import sqlite3
import tempfile

import asyncssh
from playwright.async_api import async_playwright
from browser_trust_fixture import LOOPBACK, backend, build, template_dir
from deletion_fixture import submit_deletion

spec = importlib.util.spec_from_file_location("binary", Path(__file__).with_name("browser-binary.py"))
binary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(binary)


def contents(root):
    return {p.relative_to(root).as_posix(): p.read_bytes() if p.is_file() else None
            for p in root.rglob("*")}


class Target(binary.Target):
    def __init__(self, root):
        super().__init__(root)
        self.point = None
        self.writes = []
        self.state = self.dir / "state"
        self.project = self.dir / "project"
        write = self.runtime.atomic

        def atomic(path, data, *args):
            name = path.name
            if self.point == ("before", name):
                self.point = None
                raise OSError("before replacement")
            write(path, data, *args)
            self.writes.append(name)
            if self.point == ("after", name):
                self.point = None
                raise OSError("after replacement")

        self.runtime.atomic = atomic
        self.change_at = self.change = None

    def inject(self, point):
        if point == self.change_at:
            self.change_at = None
            self.change()

    async def project_request(self, process, q):
        self.inject(q["Op"])
        if q["Op"] == "establish" and self.fault in ("before_move", "after_move"):
            self.calls.append("establish")
            if self.fault == "after_move":
                result = self.runtime.reply(q, self.dir, self.unit)
                assert result["exists"] and not result["entries"]
            self.fault = None
            self.sync_started.set()
            await asyncio.wait_for(self.allow_sync.wait(), 15)
            return
        await super().project_request(process, q)

    def system(self, action, unit):
        result = super().system(action, unit)
        if action == "stop":
            self.inject("stop")
        return result

    def record(self, name):
        path = self.state / (name + ".json")
        return json.loads(path.read_bytes()) if path.exists() else None

    def verify_files(self, version):
        manifest = self.record("version")
        assert manifest["version"] == version
        for entry in manifest["entries"]:
            path = self.project / entry["path"]
            if entry["type"] == "directory":
                assert path.is_dir()
            else:
                assert hashlib.sha256(path.read_bytes()).hexdigest() == entry["sha256"]


async def exercise(root, pw, targets, initial):
    key = secrets.token_hex(32)
    manager = build(root)
    template = root / "data/artifacts/demo"

    async def connect(url):
        return await pw.request.new_context(base_url=url + "/api/v1/",
                                            extra_http_headers={"Authorization": "Bearer " + key})

    async def call(path, data=None, method="POST", want=200):
        response = await api.fetch(path, method=method, data=data)
        body = await response.json()
        assert response.status == want, (path, response.status, body.get("error", {}).get("code"))
        return body.get("data", body.get("error"))

    async def poll(path):
        for _ in range(400):
            item = await call(path, method="GET")
            if item["status"] not in ("pending", "running"):
                return item
            await asyncio.sleep(.05)
        raise TimeoutError(path)

    async def scan(i):
        (template / "app").write_text(f"app-{i}")
        (template / "other").write_text(f"other-{i}")
        if i > 1:
            (template / f"empty-{i-1}").rmdir()
            (template / f"file-{i-1}").unlink()
        (template / f"empty-{i}").mkdir()
        (template / f"file-{i}").write_text(str(i))
        op = await call("project-templates/demo/scan", want=202)
        result = await poll("template-operations/" + op["operation_id"])
        assert result["counts"]["registered"] == 1, result
        return (await call("project-templates/demo/versions", method="GET"))[0]["version"]

    async def submit(path, action="deploy", data=None):
        if action == "deploy":
            preview = await call(path + "/deploy-preview")
            assert not preview["conflicts"], preview["conflicts"]
            data = dict(deploy_token=preview["deploy_token"])
        receipt = await call(path + "/actions/" + action, data, want=202)
        return "tasks/" + receipt["task_id"]

    async def run(path, action="deploy", data=None, *, failed=False):
        task = await poll(await submit(path, action, data))
        assert task["status"] == ("failed" if failed else "succeeded"), (
            action, task.get("error_code"), task.get("error_details"))
        return task

    def refs(table):
        with closing(sqlite3.connect(root / "data/trust.db")) as db:
            return set(db.execute("SELECT * FROM " + table))

    a, b = targets
    async with backend(root, key, binary=manager) as url:
        api = await connect(url)
        template.mkdir()
        versions = [await scan(1)]
        template = template_dir(root)
        paths = []
        for target in targets:
            server = await call("servers", dict(name=target.root.name, host=LOOPBACK, port=target.port,
                                username="root", auth_type="password", ssh_secret=target.password,
                                monitor_enabled=False), want=201)
            w = await call("workloads", dict(server_id=server["id"], name="Demo", slug="demo", type="binary",
                           template_name="demo", desired_state="running", spec_json=dict(executable="app")), want=201)
            path = "workloads/" + w["id"]
            paths.append(path)
            if target is a:
                target.point = ("before", "sync-plan.json")
                await run(path, failed=True)
                assert target.point is None and not contents(target.project)
                assert set(contents(target.state)) == {"identity.json"}
                await call(path, method="DELETE", want=409)
            await run(path)
            assert target.record("identity") == dict(server_id=server["id"], workload_id=w["id"],
                                                    slug="demo", type="binary", template_id=w["template_id"])
            target.verify_files(versions[0])
        identity = a.record("identity")
        for i in (2, 3, 4):
            versions.append(await scan(i))
        missing = template / ".history" / str(versions[2])
        moved = missing.rename(root / "missing-v3")
        preview = await call(paths[0] + "/deploy-preview")
        issue, = preview["conflicts"]
        assert not preview.get("deploy_token") and issue["reason"] == "history_missing"
        assert issue["path"] == ".history/" + str(versions[2])
        a.verify_files(versions[0])
        moved.rename(missing)
        for path in paths:
            plan = await call(path + "/deploy-preview")
            assert plan["sync_versions"] == versions[1:]
        assert not refs("task_version_refs")
        for target in targets:
            target.fault = "hold"
        tasks = await asyncio.gather(*(submit(path) for path in paths))
        await asyncio.wait_for(asyncio.gather(*(target.sync_started.wait() for target in targets)), 12)
        pins = [{(task.removeprefix("tasks/"), template.name, v) for v in versions} for task in tasks]
        recoveries = [{(path.removeprefix("workloads/"), template.name, v) for v in versions} for path in paths]
        assert refs("task_version_refs") == pins[0] | pins[1]
        a.point = ("after", "sync-plan.json")
        a.allow_sync.set()
        assert (await poll(tasks[0]))["status"] == "failed"
        assert refs("task_version_refs") == pins[1]
        assert refs("recovery_version_refs") == recoveries[0]
        # A retry has recorded its intent but hasn't replaced the original
        # plan yet. Lose the manager without allowing an immediate readback.
        pending_site = contents(a.dir)
        a.sync_started.clear()
        a.allow_sync.clear()
        a.fault = "hold"
        retry = await submit(paths[0])
        await asyncio.wait_for(a.sync_started.wait(), 12)
        await api.dispose()
    for target in targets:
        await target.disconnect()
        target.allow_sync.set()

    async with backend(root, key, binary=manager) as url:
        api = await connect(url)
        assert (await poll(tasks[1]))["error_code"] == "TASK_INTERRUPTED"
        assert (await poll(retry))["error_code"] == "TASK_INTERRUPTED"
        assert contents(a.dir) == pending_site
        recovery = await call(paths[0] + "/deploy-preview")
        assert recovery.get("deploy_token"), recovery["conflicts"]
        assert contents(a.dir) == pending_site
        stage, = (a.root / "tmp").iterdir()
        marker, = stage.glob(".owner-*")
        foreign = marker.rename(stage / (".owner-" + secrets.token_hex(16)))
        files = contents(stage)
        refused = await run(paths[0], failed=True)
        assert refused["error_details"]["reason"] == "invalid_stage", refused["error_details"]
        assert contents(stage) == files and contents(a.dir) == pending_site
        foreign.rename(marker)
        assert not refs("task_version_refs")
        assert refs("recovery_version_refs") == recoveries[0] | recoveries[1]
        await run(paths[1])
        assert refs("recovery_version_refs") == recoveries[0]
        b.verify_files(versions[-1])
        print("Restart and independent transfer/release of both instances' four references passed")
        path = paths[0]
        original = a.record("release")
        pending = a.state / "sync-plan.json"
        saved = pending.read_bytes()
        invalid = json.loads(saved)
        invalid["operations"].append({"action": "delete", "path": "../state/identity.json", "type": "file"})
        pending.write_text(json.dumps(invalid))
        before = contents(a.dir)
        rejected = await call(path + "/deploy-preview")
        assert "deploy_token" not in rejected and rejected["conflicts"][0]["reason"] == "unknown_plan"
        await run(path, "remove", {"remove_mode": "full"}, failed=True)
        assert before == contents(a.dir) and refs("recovery_version_refs") == recoveries[0]
        pending.write_bytes(saved)
        for i in (1, 2, 3):
            prior, current = versions[i-1:i+1]
            if i > 1:
                a.point = ("after", "sync-plan.json")
                await run(path, failed=True)
            plan = a.record("sync-plan")
            assert (plan["from_version"], plan["to_version"]) == (prior, current), plan
            assert a.record("version")["version"] == prior and a.record("release") == original
            a.point = ("after", "app")
            await run(path, failed=True)
            assert a.point is None and (a.project / "app").read_text() == f"app-{i+1}"
            assert (a.project / "other").read_text() == f"other-{i}"
            a.writes.clear()
            for when in ("before", "after"):
                a.point = (when, "version.json")
                await run(path, failed=True)
                assert a.point is None and a.record("release") == original
                assert "app" not in a.writes and a.writes.count("other") == 1
                manifest = a.record("version")
                plan = a.record("sync-plan")
                assert manifest["version"] == (prior if when == "before" else current)
                assert (manifest["task_id"] == plan["task_id"]) == (when == "after")
                before = contents(a.dir)
                assert (await call(path + "/deploy-preview"))["deploy_token"]
                assert before == contents(a.dir)
                await call(path + "/actions/start", want=409)
            a.verify_files(current)
            assert not (a.project / f"empty-{i}").exists() and not (a.project / f"file-{i}").exists()
        a.point = ("before", "release.json")
        await run(path, failed=True)
        assert a.point is None and a.record("release") == original and not a.record("sync-plan")
        a.point = ("after", "release.json")
        count = a.calls.count("publish")
        published = await run(path)
        assert a.point is None and a.calls.count("publish") == count + 1
        assert a.record("release")["task_id"] == published["id"]
        assert a.record("release")["version"] == versions[-1] and not refs("recovery_version_refs")
        print("Adjacent writes, atomic plan/manifest/release and read-only previews passed")

        folder = a.project / "empty-4"
        extra = folder / "extra"
        for boundary in ("sync", "pause", "stop"):
            extra.write_bytes(b"confirmed")
            a.change_at, a.change = boundary, extra.unlink
            await run(path)
            assert not a.change_at and not extra.exists() and a.running
        nested = folder / "extra-dir"
        nested.mkdir()
        file = nested / "child"
        file.write_bytes(b"extra")
        a.change_at, a.change = "sync", lambda: (file.unlink(), nested.rmdir())
        await run(path)
        assert not nested.exists() and a.running
        for drift in (extra, folder / "new", a.project / "app"):
            extra.write_bytes(b"confirmed")
            a.change_at, a.change = "sync", lambda: drift.write_bytes(b"changed")
            failure = await run(path, failed=True)
            assert failure["error_details"]["reason"] == "preview_stale"
            assert a.running and extra.exists() and drift.read_bytes() == b"changed"
            await run(path)
            a.verify_files(versions[-1])
            assert not extra.exists() and not (folder / "new").exists()
        print("Only the disappearance of confirmed extras during pause and sync is allowed")

        await call(path, dict(name="changed", env_json={"DEMO": "edited"}), "PATCH")
        (a.project / "app").write_text("drift")
        for when in ("before", "after"):
            a.point = (when, "version.json")
            await run(path, failed=True)
            plan = a.record("sync-plan")
            assert plan["from_version"] == plan["to_version"] == versions[-1]
            assert (plan["task_id"] == a.record("version")["task_id"]) == (when == "after")
        await run(path)
        assert a.record("identity") == identity
        for name in ("identity", "version", "release"):
            record = a.state / (name + ".json")
            variants = [None, b"{", (b.state / record.name).read_bytes()]
            if name == "identity":
                variants += [json.dumps({**identity, field: "changed"}).encode() for field in identity]
            for data in variants:
                if (await call(path, method="GET")).get("start_block_reason"):
                    await run(path)
                saved = record.read_bytes()
                if data is None:
                    record.unlink()
                else:
                    record.write_bytes(data)
                before = contents(a.dir)
                rejected = await call(path + "/deploy-preview")
                assert rejected["conflicts"] and "deploy_token" not in rejected
                await run(path, "restart", failed=True)
                await run(path, "remove", {"remove_mode": "full"}, failed=True)
                assert contents(a.dir) == before and a.running
                record.write_bytes(saved)
        await run(path, "remove", {"remove_mode": "keep_data"})
        a.point = ("after", "sync-plan.json")
        await run(path, failed=True)
        assert a.record("sync-plan")["from_version"] is None
        await run(path)
        assert a.record("identity") == identity and not any((a.root / "tmp").iterdir())
        print("Same-version repair, damaged and swapped records, identity fields and redeployment passed")
        retained = a.project / "data"
        retained.mkdir()
        (retained / "local").write_bytes(b"preserve")
        a.fault = "lost_remove"
        lost = await run(path, "remove", {"remove_mode": "keep_data"}, failed=True)
        assert a.record("identity") == identity and not a.record("version")
        await api.dispose()

    async with backend(root, key, binary=manager) as url:
        api = await connect(url)
        a.calls.clear()
        # The kept paths must match. Never classify leftover deployed files
        # as independent data just because the manifest has disappeared.
        (a.project / "app").write_bytes(b"unexpected")
        await run(path, "remove", {"remove_mode": "keep_data"}, failed=True)
        assert (a.project / "app").read_bytes() == b"unexpected"
        (a.project / "app").unlink()
        await run(path, "remove", {"remove_mode": "keep_data"})
        assert "remove" not in a.calls and (await call(path, method="GET"))["uninstalled"]
        assert (await poll("tasks/" + lost["id"]))["status"] == "failed"
        await run(path)
        assert (retained / "local").read_bytes() == b"preserve"
        a.fault = "lost_remove"
        await run(path, "remove", {"remove_mode": "keep_data"}, failed=True)
        before = contents(a.dir)
        preview = await call(path + "/deploy-preview")
        assert preview.get("deploy_token") and preview["synced_version"] is None, preview["conflicts"]
        assert contents(a.dir) == before and not (await call(path, method="GET"))["uninstalled"]
        await run(path)
        assert (retained / "local").read_bytes() == b"preserve"
        a.fault = "lost_remove"
        await run(path, "remove", {"remove_mode": "keep_data"}, failed=True)
        await run(path, "remove", {"remove_mode": "full"})
        assert not a.dir.exists()
        print("Lost keep-data receipt verified without replay, retained data and redeployment passed")

        async def delete_server(endpoint):
            server = await call(endpoint, method="GET")
            return await poll("server-deletions/" + await submit_deletion(api, server))

        server_id = identity["server_id"]
        new = await call("workloads", dict(server_id=server_id, name="Demo", slug="demo", type="binary",
                         template_name="demo", desired_state="running", spec_json=dict(executable="app")), want=201)
        path = "workloads/" + new["id"]
        await run(path)
        a.fault = "lost_remove"
        await run(path, "remove", {"remove_mode": "keep_data"}, failed=True)
        result = await delete_server("servers/" + server_id)
        assert result["status"] == "succeeded" and not a.dir.exists(), result
        print("Server deletion reconciled a lost keep-data receipt")

        endpoint = "servers/" + b.record("identity")["server_id"]
        original = b.project_request

        async def drop_removal(process, q):
            if q["Op"] == "remove":
                process.exit(1)
                return
            await original(process, q)

        b.project_request = drop_removal
        first = await delete_server(endpoint)
        assert first["status"] == "failed" and first["items"][0]["result"] == "unknown"
        assert b.running and b.dir.exists()
        before = contents(b.dir)
        prior = (await call(endpoint, method="GET"))["host_key_fingerprint"]
        replacement = Target(root / "replacement")
        await b.disconnect()
        b.listener.update(server_host_keys=[asyncssh.generate_private_key("ssh-ed25519")],
                          process_factory=replacement.respond)
        await call(endpoint + "/trust-host-key", dict(confirm_change=True))
        assert (await call(endpoint, method="GET"))["host_key_fingerprint"] != prior
        result = await delete_server(endpoint)
        assert result["status"] == "failed" and result["phase"] == "precheck", result
        assert result["completed"] == 0 and "remove" not in replacement.calls
        assert (await call(paths[1], method="GET"))["deployed_version"] == versions[-1]
        assert b.running and contents(b.dir) == before
        print("An empty replacement host cannot acknowledge the original host's removal")
        # Interrupt before and after the initial atomic directory move.
        pending = []
        for target, fault in zip(initial, ("before_move", "after_move")):
            server = await call("servers", dict(name=target.root.name, host=LOOPBACK, port=target.port,
                                username="root", auth_type="password", ssh_secret=target.password,
                                monitor_enabled=False), want=201)
            new = await call("workloads", dict(server_id=server["id"], name="Demo", slug="demo", type="binary",
                             template_name="demo", desired_state="running", spec_json=dict(executable="app")), want=201)
            path = "workloads/" + new["id"]
            target.fault = fault
            pending.append((target, path, await submit(path)))
        await asyncio.wait_for(asyncio.gather(*(t.sync_started.wait() for t in initial)), 12)
        await api.dispose()
    for target in initial:
        await target.disconnect()
        target.allow_sync.set()
    async with backend(root, key, binary=manager) as url:
        api = await connect(url)
        for target, path, task in pending:
            assert (await poll(task))["error_code"] == "TASK_INTERRUPTED"
            before = contents(target.dir)
            preview = await call(path + "/deploy-preview")
            assert before == contents(target.dir) and target.calls.count("establish") == 1
            assert preview["synced_version"] is None and preview["deployed_version"] is None
            await call(path, method="DELETE", want=409)
            if target is initial[0]:
                assert not target.dir.exists() and not preview.get("deploy_token")
                issue, = preview["conflicts"]
                assert issue["reason"] == "identity_mismatch" and "首次建立" in issue["message"], issue
                await run(path, "remove", {"remove_mode": "full"}, failed=True)
                assert not target.dir.exists() and "remove" not in target.calls
            else:
                assert set(before) == {"state", "project", "state/identity.json"} and preview["deploy_token"]
                await run(path)
                target.verify_files(versions[-1])
                assert target.calls.count("establish") == 1 and not any((target.root / "tmp").iterdir())
        print("First establishment preserved an unknown binding and resumed a proven atomic move exactly once")
        await api.dispose()


async def main():
    with tempfile.TemporaryDirectory() as base:
        root = Path(base)
        targets = [Target(root / name) for name in ("alpha", "beta")]
        initial = [Target(root / name) for name in ("before", "after")]
        async with async_playwright() as pw:
            try:
                for target in targets + initial:
                    await target.launch()
                await exercise(root, pw, targets, initial)
            finally:
                for target in targets + initial:
                    await target.stop_listening()


if __name__ == "__main__":
    asyncio.run(main())
