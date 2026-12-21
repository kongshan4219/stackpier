"""Explicit opt-in M6 Linux acceptance. Run only on the two authorized test VMs."""

import asyncio
from contextlib import AsyncExitStack, asynccontextmanager, closing
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sqlite3
import sys
import tempfile

import asyncssh
from playwright.async_api import async_playwright, expect

from browser_trust_fixture import backend, build, BACKEND, WEB, template_dir
from deletion_fixture import open_deletion, submit_deletion


def password():
    for line in (WEB / ".agents/test-backend.local.md").read_text(encoding="utf-8-sig").splitlines():
        match = re.fullmatch(r"\|\s*SSH 密码\s*\|\s*`([^`]+)`\s*\|\s*", line)
        if match:
            return match[1]
    raise ValueError("Missing VM SSH credentials")


class Relay:
    """Only close this test manager's connections to B."""

    def __init__(self, host):
        self.host = host
        self.online = True
        self.clients = set()
        self.interrupt = None

    async def connect(self, reader, writer):
        if not self.online:
            writer.close()
            return
        upstream, remote = await asyncio.open_connection(self.host, 22)
        self.clients.add(writer)

        async def copy(src, dst):
            try:
                while data := await src.read(65536):
                    if self.interrupt and self.interrupt(src is reader, len(data)):
                        self.disconnect()
                        return
                    dst.write(data)
                    await dst.drain()
            except ConnectionError:
                pass
            finally:
                dst.close()
        try:
            await asyncio.gather(copy(reader, remote), copy(upstream, writer))
        finally:
            self.clients.discard(writer)

    def disconnect(self):
        self.online = False
        for client in self.clients:
            client.close()


@asynccontextmanager
async def sudo_login(c, run):
    """Short-lived SSH account on the authorized test guest only."""
    assert re.fullmatch("spm[67][0-9a-f]{10}", run)
    home, rule = "/run/" + run, "/etc/sudoers.d/" + run
    addr = ipaddress.ip_address(c.get_extra_info("sockname")[0])
    key = asyncssh.generate_private_key("ssh-ed25519")
    await c.run(f"set -e; if getent passwd {run} || getent group {run}; then exit 1; fi; "
                f"test ! -e {rule}; test ! -L {rule}; mkdir {home}", check=True)
    created = installed = False
    try:
        await c.run(f"useradd --system --user-group --no-create-home --no-log-init --home-dir {home} "
                    f"--shell /bin/sh {run}", check=True)
        created = True
        # Root owns the login files. Restrict the one key to this development host.
        await c.run(f"mkdir {home}/.ssh && cat > {home}/.ssh/authorized_keys",
                    input=f'restrict,from="{addr}" ' + key.export_public_key().decode(), check=True)
        suffixes = ("sudo", "vault", "note", "sync", "resume") if run.startswith("spm7") else ("sudo",)
        paths = ", ".join(f"/usr/bin/sh -c * /opt/{run}/workloads/{run}{suffix}" for suffix in suffixes)
        await c.run(f"""set -e
expiry=$(date -u -d '+10 minutes' +%Y%m%d%H%M%SZ)
echo "{run} ALL=(root) NOTAFTER=$expiry NOPASSWD: /usr/bin/true, {paths}, /usr/bin/python3 -I -c *" > {home}/policy
chmod 440 {home}/policy
visudo -cf {home}/policy
set -C
umask 337
cat {home}/policy > {rule}""", check=True)
        installed = True
        yield dict(username=run, auth_type="private_key", use_sudo=True, ssh_secret=key.export_private_key().decode())
    finally:
        if installed:
            await c.run(f"cmp {home}/policy {rule} && unlink {rule}", check=True)
        if created:
            await c.run(f"""set -e
for i in $(seq 1 40); do pgrep -u {run} >/dev/null || break; sleep .25; done
test "$(getent passwd {run} | cut -d: -f6)" = {home}
userdel {run}""", check=True)
        await c.run(f"""set -e
for f in {home}/.ssh/authorized_keys {home}/policy; do if test -f "$f"; then unlink "$f"; fi; done
if test -d {home}/.ssh; then rmdir {home}/.ssh; fi
rmdir {home}
test ! -e {rule}
if getent passwd {run} || getent group {run}; then exit 1; fi""", check=True)
        print("Verified temporary account, key and sudo rule removed", run)


async def exercise(root, start, page, key, ssh, relay, port, run, login=None):
    api, url = await start()
    folder = "/opt/" + run
    servers = {}
    # Only resources reserved by this run, outside platform-managed removal.
    releases = []

    async def reserve_volume(suffix):
        project = "stackpier-" + run + suffix
        volume = project + "_data"
        existing = await ssh[1].run("docker volume ls -q", check=True)
        assert volume not in existing.stdout.splitlines()
        releases.append(f"""if docker volume inspect {volume} >/dev/null 2>&1; then
            test "$(docker volume inspect -f '{{{{index .Labels "com.docker.compose.project"}}}}' {volume})" = {project} &&
            docker volume rm {volume}
        fi""")
        return volume

    plans = {
        "binary": ("binary", dict(executable="heartbeat.sh")),
        "systemd-service": ("systemd_service", dict(exec_start="/bin/sh ./start.sh")),
        "systemd-timer": ("systemd_timer", dict(exec_start="/bin/sh ./run.sh", schedule_type="on_calendar", schedule="*-*-* *:*:0/10")),
        "docker-compose": ("docker_compose", dict(compose_file="compose.yaml")),
        "dockerfile": ("docker_compose", dict(compose_file="compose.yaml")),
    }

    async def call(path, data=None, method="POST", want=200):
        r = await api.fetch(path, method=method, data=data, timeout=120000)
        body = await r.json()
        err = body.get("error", {})
        assert r.status == want, (path, r.status, err.get("code"), err.get("details", {}).get("reason"))
        return body.get("data", err)

    async def poll(path):
        for _ in range(1200):
            out = await call(path, method="GET")
            if out["status"] not in ("pending", "running"):
                return out
            await asyncio.sleep(.25)
        raise TimeoutError(path)

    async def operation(template, action="scan"):
        op = await call("project-templates/" + template + "/" + action, want=202)
        return await poll("template-operations/" + op["operation_id"])

    async def register(name, version):
        dest = template_dir(root, name)
        if not dest.exists():
            shutil.copytree(BACKEND / "test-artifacts" / name, dest)
            for script in dest.glob("*.sh"):
                script.write_bytes(script.read_bytes().replace(b"\r\n", b"\n"))
            if name == "dockerfile":
                (dest / "compose.yaml").write_text("services:\n  built:\n    build: .\n")
        (dest / "smoke-data/message.txt").write_bytes(f"smoke-v{version}\n".encode())
        scan = await operation(name)
        assert scan["counts"]["registered"] == 1, scan
        return (await call("project-templates/" + name + "/versions", method="GET"))[0]["version"]

    async def draft(which, name, suffix, sample=None):
        kind, spec = plans[sample or name]
        payload = dict(name=name, slug=run + suffix, server_id=servers[which]["id"], type=kind,
                       template_name=name, spec_json=spec, desired_state="enabled" if kind == "systemd_timer" else "running")
        return "workloads/" + (await call("workloads", payload, want=201))["id"]

    async def action(path, name, body=None, *, expected="succeeded"):
        if name == "deploy":
            plan = await call(path + "/deploy-preview")
            assert not plan["conflicts"], plan["conflicts"]
            body = dict(deploy_token=plan["deploy_token"])
        op = await call(path + "/actions/" + name, body, want=202)
        task = await poll("tasks/" + op["task_id"])
        assert task["status"] == expected, (name, task.get("error_code"), task.get("error_message"), task.get("sync_failure_stage"))
        return task

    async def logs(path, marker, service=""):
        for _ in range(95):
            out = await call(path + "/logs" + ("?service=" + service if service else ""), method="GET")
            if marker in out["content"]:
                return out["content"]
            await asyncio.sleep(1)
        raise AssertionError((path, marker))

    async def remove_server(which, expected="uninstalled"):
        operation = await submit_deletion(api, servers[which], teardown=expected is None)
        if operation is not None:
            result = await poll("server-deletions/" + operation)
            if expected is None:
                assert result["status"] == "succeeded" and result["result"] in ("uninstalled", "no_remote_work"), result
            else:
                assert result == dict(status="succeeded", result=expected), result
        del servers[which]

    async def add(which):
        host = "192.168.5.211" if which == "A" else "127.0.0.1"
        auth = login or dict(username="root", auth_type="password", ssh_secret=password())
        servers[which] = await call("servers", dict(name=run + which, host=host, port=22 if which == "A" else port,
                                    **auth,
                                    monitor_enabled=False, managed_root=folder), want=201)
        await call("servers/" + servers[which]["id"] + "/probe")

    async def retained_pair():
        # Both servers have the same slug, but distinct data at the same path.
        name = "retained"
        source = template_dir(root, name)
        shutil.copytree(BACKEND / "test-artifacts/binary", source)
        script = source / "heartbeat.sh"
        script.write_bytes(script.read_bytes().replace(b"\r\n", b"\n"))
        instance = f"{folder}/workloads/{run}pair"
        data = instance + "/project/uploads/a.jpg"
        versions, paths = [], []

        async def protected(expected):
            check = await call("project-templates/retained/delete-preview")
            assert check["blockers"] and "delete_token" not in check
            assert {w["id"] for w in check["workloads"]} == {p.split("/")[1] for p in expected}
            # The templates page may still show the list from before the API scan.
            await page.locator('a[href="#/workloads"]:visible').first.click()
            await page.locator('a[href="#/project-templates"]:visible').first.click()
            await page.get_by_role("button", name="删除模板 retained").click()
            dialog = page.get_by_role("dialog")
            await expect(dialog.get_by_role("button", name="确认删除")).to_be_disabled()
            for item in check["workloads"]:
                await expect(dialog).to_contain_text(item["server_id"])
            await dialog.get_by_role("button", name="取消").click()

        for i in range(1, 6):
            if i == 3:
                (source / "uploads").mkdir()
            if i == 4:
                (source / "uploads").rmdir()
            versions.append(await register(name, i))
            source = template_dir(root, name)
            history = source / ".history"
            if i in (2, 4):
                which = "A" if i == 2 else "B"
                conn = ssh[len(paths)]
                path = await draft(which, name, "pair", "binary")
                paths.append(path)
                await action(path, "deploy")
                await logs(path, f"smoke-v{i}")
                await conn.run(f"mkdir {instance}/project/uploads && echo {which} > {data}", check=True)
        a, b = paths
        await action(b, "stop")
        await protected(paths)
        await action(a, "remove", {"remove_mode": "keep_data"})
        original = [(history / str(v) / "version.json").read_bytes() for v in versions]
        cleanup = await operation(name, "cleanup")
        assert cleanup["cleanup_before_version"] == versions[3] and cleanup["processed"] == 3, cleanup
        assert [v for v in versions if (history / str(v) / ".pruned").exists()] == versions[:3]
        assert (await call(a + "/deploy-preview"))["sync_versions"] == [versions[4]]
        await action(a, "deploy")
        await logs(a, "smoke-v5")
        await ssh[0].run(f"grep -qx A {data}", check=True)
        state = await call(b + "/sync")
        assert state["deployed_version"] == versions[3] and state["observed_state"] == "stopped"
        await ssh[1].run(f"grep -qx B {data}", check=True)
        await action(a, "remove", {"remove_mode": "full"})
        await protected([b])
        await action(b, "remove", {"remove_mode": "keep_data"})
        await protected([b])
        await action(b, "deploy")
        a = await draft("A", name, "pair", "binary")
        await action(a, "deploy")
        await ssh[0].run(f"mkdir {instance}/project/uploads && echo new-A > {data}", check=True)
        for path in (a, b):
            await action(path, "remove", {"remove_mode": "keep_data"})
        cleanup = await operation(name, "cleanup")
        assert cleanup["status"] == "deferred" and cleanup["reason"] == "no_deployment", cleanup
        assert original == [(history / str(v) / "version.json").read_bytes() for v in versions]
        assert [v for v in versions if (history / str(v) / ".pruned").exists()] == versions[:3]
        (source / "uploads").mkdir()
        await register(name, 6)
        for path, conn, value in zip((a, b), ssh, ("new-A", "B")):
            plan = await call(path + "/deploy-preview")
            assert "deploy_token" not in plan
            assert any(c["reason"] == "runtime_data_conflict" and c["path"] == "uploads" for c in plan["conflicts"])
            await conn.run(f"grep -qx {value} {data} && test ! -e {instance}/state/version.json", check=True)
            await action(path, "remove", {"remove_mode": "full"})
        assert (await call("project-templates/retained/delete-preview"))["delete_token"]
        print("Two retained instances: cleanup boundary, isolated data, conflict and Web deletion protection passed", flush=True)

    async def cross():
        nonlocal api, url
        versions = []
        for version in range(1, 6):
            versions.append(await register("binary", version))
            if version in (2, 4):
                path = await draft("A" if version == 2 else "B", "binary", "cross")
                await action(path, "deploy")
                await logs(path, "smoke-v" + str(version))
                if version == 2:
                    a = path
                else:
                    b = path
        history = template_dir(root, "binary") / ".history"
        manifests = [(history / str(v) / "version.json").read_bytes() for v in versions]
        relay.disconnect()
        api, url = await start(restore=True)
        assert not (await call("project-templates", method="GET"))[0]["deployment_relations_verified"]
        deferred = await operation("binary", "cleanup")
        assert deferred["reason"] == "relations_unverified" and deferred["cleanup_before_version"] is None
        relay.online = True
        api, url = await start(restore=True)
        assert (await call("project-templates", method="GET"))[0]["deployment_relations_verified"]
        assert not list(history.glob("*/.pruned"))
        assert not (await call("project-templates/binary/delete-preview")).get("delete_token")
        print("Restored complete database: offline rejection, both identities verified, no automatic cleanup", flush=True)
        lock = history.parent / ".stackpier-lock"
        lock.touch(exist_ok=False)
        relay.disconnect()
        deferred = await operation("binary", "cleanup")
        assert deferred["status"] == "deferred" and deferred["cleanup_before_version"] is None, deferred
        assert not list(history.glob("*/.pruned"))
        relay.online = True
        await call("servers/" + servers["B"]["id"] + "/probe")
        await page.goto(url)
        await page.get_by_placeholder("输入 master_key").fill(key)

        def button(label):
            return page.get_by_role("button", name=label, exact=True)

        await button("验证密钥").click()
        await page.locator('a[href="#/project-templates"]:visible').first.click()
        await expect(button("立即扫描")).to_be_disabled()
        await expect(button("清理历史版本")).to_be_enabled()
        await button("清理历史版本").click()
        await expect(page.locator(".project-progress")).to_contain_text("清理完成", timeout=30000)
        assert [v for v in versions if (history / str(v) / ".pruned").exists()] == versions[:1]
        await action(b, "stop")
        await action(a, "deploy")
        await logs(a, "smoke-v5")
        result = await operation("binary", "cleanup")
        assert result["cleanup_before_version"] == versions[3] and result["processed"] == 2, result
        assert [v for v in versions if (history / str(v) / ".pruned").exists()] == versions[:3]
        assert manifests == [(history / str(v) / "version.json").read_bytes() for v in versions]
        assert (await call(b + "/sync"))["deployed_version"] == versions[3]
        assert lock.is_file()
        lock.unlink()
        print("Two targets: locked cleanup, offline deferral, v2/v4 boundary, stopped protection, retained manifests", flush=True)
        await action(a, "remove", {"remove_mode": "full"})
        assert not (await call("project-templates/binary/delete-preview")).get("delete_token")
        await action(b, "start")
        await retained_pair()
        a = await draft("A", "binary", "again")
        await action(a, "deploy")
        await logs(a, "smoke-v5")
        old = servers["A"]["id"]
        await page.goto(url + "/#/servers/" + old)
        await open_deletion(page, servers["A"])
        check = page.get_by_label("原服务器已销毁，无法执行卸载")
        await check.check()
        await button("取消").click()
        await open_deletion(page, servers["A"])
        await expect(check).not_to_be_checked()
        await expect(button("确认彻底删除")).to_be_disabled()
        await page.get_by_label("输入完整服务器名称以确认").fill(run + "A")
        await button("确认彻底删除").click()
        await expect(page.get_by_text("已核实全部卸载，服务器记录已清除。")).to_be_visible(timeout=60000)
        del servers["A"]
        await call("servers/" + old, method="GET", want=404)
        assert (await call(b + "/sync"))["observed_state"] == "running"
        assert not (await call("project-templates/binary/delete-preview")).get("delete_token")
        await add("A")
        assert servers["A"]["id"] != old
        await register("binary", 0)
        replacement = await draft("A", "binary", "again")
        assert replacement != a
        await action(replacement, "deploy")
        assert "smoke-v5" not in await logs(replacement, "smoke-v0")
        await action(replacement, "remove", {"remove_mode": "full"})
        await remove_server("A", "no_remote_work")
        await action(b, "remove", {"remove_mode": "full"})
        print("Chrome deletion, confirmation reset, cross-server isolation and re-registration passed", flush=True)

    async def samples():
        for index, name in enumerate(plans):
            if os.getenv("M6_ONLY") and name not in os.environ["M6_ONLY"].split(","):
                continue
            print("Sample", name, flush=True)
            if name == "dockerfile":
                image = f"stackpier-{run}sample{index}-built:latest"
                existing = await ssh[1].run("docker image ls --format '{{.Repository}}:{{.Tag}}'", check=True)
                assert image not in existing.stdout.splitlines()
                releases.append(f"if docker image inspect {image} >/dev/null 2>&1; then docker image rm {image}; fi")
            await register(name, 1)
            path = await draft("B", name, "sample" + str(index))
            await action(path, "deploy")
            await logs(path, "smoke-v1")
            instance = folder + "/workloads/" + run + "sample" + str(index)
            if name == "systemd-timer":
                await action(path, "stop")
                before = await logs(path, "smoke-v1")
                await action(path, "trigger")
                after = await logs(path, "smoke-v1")
                assert after.count("smoke-v1") > before.count("smoke-v1")
                await action(path, "start")
                # Running jobs must reject deployment. Keep this happy path clear
                # of the ten-second tick. browser-binary covers idle and busy timers.
                # Deployment must restore the enabled desired state and emit v2.
                await action(path, "stop")
            await register(name, 2)
            await action(path, "deploy")
            await logs(path, "smoke-v2")
            if name == "systemd-timer":
                await action(path, "stop")
            await action(path, "deploy")
            check = instance + "/project/runtime-proof"
            await ssh[1].run(f"echo retained > {check}", check=True)
            await action(path, "remove", {"remove_mode": "keep_data"})
            assert (await call(path, method="GET"))["uninstalled"]
            await ssh[1].run(f"grep -qx retained {check} && test ! -e {instance}/state/version.json", check=True)
            await action(path, "deploy")
            await ssh[1].run(f"grep -qx retained {check} && test -f {instance}/state/version.json", check=True)
            if name == "dockerfile":
                dest = template_dir(root, "dockerfile") / "compose.yaml"
                direct = (BACKEND / "test-artifacts/docker-compose/compose.yaml").read_text().splitlines()[1:]
                with dest.open("a") as f:
                    f.write("\n".join(direct) + "\n")
                await register(name, 3)
                await action(path, "deploy")
                for svc in ("built", "heartbeat"):
                    await logs(path, "smoke-v3", svc)
                release = json.loads((await ssh[1].run(f"cat {instance}/state/release.json", check=True)).stdout)
                assert set(release["service_image_ids"]) == {"built", "heartbeat"}
                for svc, image in release["service_image_ids"].items():
                    ids = await ssh[1].run(f"docker ps -q --filter label=com.docker.compose.project=stackpier-{run}sample{index} "
                                           f"--filter label=com.docker.compose.service={svc}", check=True)
                    cid, = ids.stdout.split()
                    assert re.fullmatch("[a-f0-9]+", cid)
                    observed = await ssh[1].run(f"docker inspect -f '{{{{.Image}}}} {{{{.State.Status}}}}' {cid}", check=True)
                    assert observed.stdout.split() == [image, "running"]
            await action(path, "remove", {"remove_mode": "full"})
            await call(path, method="GET", want=404)
            await ssh[1].run(f"test ! -e {instance}", check=True)
            print("Passed", name, flush=True)

    async def compose_bounds():
        nonlocal api, url
        # Only the temporary manager gets a short Compose wait. Both projects
        # use the VM's cached image and the same service name on the same Engine.
        api, url = await start(timeouts={"compose_wait_timeout_sec": 3})
        c = ssh[1]
        paths = []
        for name in ("neighbor", "waiting"):
            template = template_dir(root, name)
            template.mkdir()
            service = dict(image="busybox:1.37.0", pull_policy="never",
                           command=["/bin/sh", "-ec", f"echo {name}; exec sleep 900"])
            if name == "waiting":
                service.update(deploy=dict(replicas=2), environment={"MARKER": "secret-fixture-value"},
                               healthcheck=dict(test=["CMD", "test", "-f", "/tmp/ready"], interval="1s", retries=120))
                service["command"][-1] = ("for i in $$(seq 1 2100); do "
                    "printf 'waiting-%04d %0140d %s\\n' $$i 0 $$MARKER; done; exec sleep 900")
            (template / "compose.yaml").write_text(json.dumps(dict(services=dict(api=service))))
            assert (await operation(name))["counts"]["registered"] == 1
            path = await draft("B", name, name, "docker-compose")
            paths.append(path)
        neighbor, path = paths
        await action(neighbor, "deploy")
        await logs(neighbor, "neighbor")
        failure = await action(path, "deploy", expected="failed")
        assert failure["error_details"]["stage"] == "readiness", failure.get("error_details")
        state = await call(path + "/sync")
        replicas = state["compose_services"][0]["containers"]
        assert len(replicas) == 2 and not state["deployed_version"]
        assert all(r["state"] == "running" and r["health"] == "starting" for r in replicas)
        for query, count in (("", 200), ("?service=api", 200), ("?lines=1", 1), ("?lines=2000", None)):
            text = (await call(path + "/logs" + query, method="GET"))["content"]
            assert "neighbor" not in text and "secret-fixture-value" not in text and "***" in text
            if count:
                assert text.count("waiting-2100") == 2
                for replica in ("api-1", "api-2"):
                    assert sum(replica in line for line in text.splitlines()) == count
            else:
                assert 400000 < len(text.encode()) <= 512 * 1024
        assert "waiting-" not in await logs(neighbor, "neighbor")
        for replica in replicas:
            name = replica["name"]
            assert name in (f"stackpier-{run}waiting-api-1", f"stackpier-{run}waiting-api-2")
            await c.run(f"docker exec {name} touch /tmp/ready", check=True)
        for _ in range(20):
            state = await call(path + "/sync")
            if all(r["health"] == "healthy" for r in state["compose_services"][0]["containers"]):
                break
            await asyncio.sleep(.5)
        else:
            raise TimeoutError("replica health")
        assert not state["deployed_version"] and state["start_block_reason"]
        assert (await call("tasks/" + failure["id"], method="GET"))["status"] == "failed"
        for path in paths:
            await action(path, "remove", {"remove_mode": "full"})
        api, url = await start()
        print("Compose readiness timeout, later healthy replicas, isolated logs and tail limits passed", flush=True)

    async def receipts():
        # Fail local completion only in this temporary manager. The actual
        # Compose deployment, directory removal and volume probes run on B.
        c = ssh[1]
        volume = await reserve_volume("receipt")
        path = await draft("B", "docker-compose", "receipt")
        inventory = "servers/" + servers["B"]["id"] + "/docker-volumes"

        async def fail_commit(operation, event, body=None):
            with closing(sqlite3.connect(root / "data/trust.db")) as db:
                db.execute(f"""CREATE TRIGGER fail_commit BEFORE {event}
                                BEGIN SELECT RAISE(ABORT, 'fixture rollback'); END""")
                try:
                    failed = await action(path, operation, body, expected="failed")
                finally:
                    db.execute("DROP TRIGGER fail_commit")
            return "tasks/" + failed["id"]

        lost = await fail_commit("deploy", "INSERT ON compose_deployed_mounts")
        await logs(path, "smoke-v7")
        assert (await call(path + "/sync"))["deployed_revision"] > 0
        assert (await call(lost, method="GET"))["status"] == "failed"
        row, = [v for v in await call(inventory + "/refresh") if v["name"] == volume]
        assert row["managed"] and row["state"] == "in_use" and row["mounts"][0]["current"]
        full = {"remove_mode": "full"}
        lost = await fail_commit("remove", "DELETE ON workloads", full)
        await c.run(f"test ! -e {folder}/workloads/{run}receipt && docker volume inspect {volume} >/dev/null", check=True)
        await call(path, method="GET")
        await action(path, "remove", full)
        await call(path, method="GET", want=404)
        assert (await call(lost, method="GET"))["status"] == "failed"
        row, = [v for v in await call(inventory, method="GET") if v["name"] == volume]
        assert row["state"] == "unused" and row["last_checked_state"] == "unused"
        assert row["mounts"] and not any(m["current"] for m in row["mounts"])
        deleted = await call(inventory + "/" + row["id"], method="DELETE")
        assert deleted["last_delete_result"] == "deleted"
        print("Compose publication and removal rollback recovery, unused volume and separate deletion passed", flush=True)

    async def working_dirs():
        source = root / "data/artifacts/locations"
        (source / "backend").mkdir(parents=True)
        (source / "state").mkdir()
        (source / "state/cache.json").write_bytes(b'{"cache":true}')
        (source / "config.yaml").write_bytes(b"smoke-cwd-main\n")
        (source / "backend/config.yaml").write_bytes(b"smoke-cwd-sub\n")
        (source / "backend/server").write_bytes(
            b'#!/bin/sh\ncat ./config.yaml\nexec sleep 900\n')
        assert (await operation("locations"))["counts"]["registered"] == 1
        for suffix, sample in (("bin", "binary"), ("service", "systemd-service"), ("timer", "systemd-timer")):
            slug = run + suffix
            instance = folder + "/workloads/" + slug
            unit = "stackpier-" + slug + ".service"
            kind = plans[sample][0]
            for subdir, marker in ((False, "smoke-cwd-main"), (True, "smoke-cwd-sub")):
                print("Working directory", sample, marker, flush=True)
                wd = "backend" if subdir else "."
                if suffix == "bin":
                    spec = dict(executable="backend/server", args=["missing-path"])
                else:
                    program = "/bin/cat ./config.yaml"
                    if suffix == "service":
                        program = "/usr/bin/tail -n +1 -f ./config.yaml"
                    spec = dict(exec_start=("/bin/sh -c '" + program + "'") if subdir else program)
                    if suffix == "timer":
                        spec.update(schedule_type="on_calendar", schedule="daily", persistent=False)
                if subdir:
                    spec["working_dir"] = wd
                entry = await call("workloads", dict(name=sample, slug=slug, server_id=servers["B"]["id"],
                    type=kind, template_name="locations", spec_json=spec, env_json={"UNUSED": "./absent"},
                    desired_state="disabled" if suffix == "timer" else "running"), want=201)
                path = "workloads/" + entry["id"]
                await action(path, "deploy")
                if suffix == "timer":
                    await action(path, "trigger")
                result = await ssh[1].run(f"journalctl -u {unit} -o cat --no-pager -n 30", check=True)
                assert marker in result.stdout
                assert marker in (await call(path + "/logs", method="GET"))["content"]
                directory = instance + "/project" + ("/backend" if subdir else "")
                await ssh[1].run(f"""set -e
test "$(systemctl show {unit} -p WorkingDirectory --value)" = {directory}
test ! -e {instance}/project/.history
grep -q cache {instance}/project/state/cache.json
grep -q '{entry["id"]}' {instance}/state/identity.json
test ! -e {instance}/state/cache.json""", check=True)
                text = (await ssh[1].run(f"systemctl cat {unit}", check=True)).stdout
                if suffix == "bin":
                    assert f"ExecStart={instance}/project/backend/server" in text
                else:
                    assert "ExecStart=" + spec["exec_start"] in text
                await action(path, "remove", dict(remove_mode="full"))
        print("269,270,484: three systemd types at root and backend/, direct and explicit shell, business state")


    async def compose_context():
        c = ssh[1]
        source = root / "data/artifacts/context"
        (source / "ops").mkdir(parents=True)
        (source / "backend").mkdir()
        (source / "state").mkdir()
        (source / "state/cache.json").write_bytes(b'{"cache":true}')
        (source / "backend/secret.tmp").write_bytes(b"ignored")
        (source / "backend/.dockerignore").write_bytes(b"*.tmp\n")
        (source / "backend/proof").write_bytes(b"source")
        (source / "backend/Custom").write_bytes(b"FROM busybox:1.37.0\nWORKDIR /work\nCOPY . /work/\n")
        attrs = dict(command=["/bin/sh", "-ec", "pwd; exec sleep 900"])
        env = b"VALUE=project\nFALLBACK=project-only\n"
        for subdir, suffix in ((False, "left"), (True, "right")):
            project = "stackpier-" + run + suffix
            image = run + suffix + ":proof"
            for tag in (image, project + "-worker:latest"):
                assert tag not in (await c.run("docker image ls --format '{{.Repository}}:{{.Tag}}'", check=True)).stdout.splitlines()
                releases.append(f"if docker image inspect {tag} >/dev/null 2>&1; then docker image rm {tag}; fi")
            await reserve_volume(suffix)
            builds = dict(context="../backend" if subdir else "./backend", dockerfile="Custom")
            service = dict(image="busybox:1.37.0", pull_policy="never", working_dir="/config",
                           volumes=["data:/data"], environment={"FROM_PLATFORM": "${VALUE}", "OTHER": "${FALLBACK}"}, **attrs)
            model = dict(services=dict(direct=service, worker=dict(build=builds, **attrs),
                         labeled=dict(build=builds, image=image, **attrs)), volumes=dict(data={}))
            config = source / ("ops/compose.yaml" if subdir else "compose.yaml")
            config.write_text(json.dumps(model))
            config.with_name(".env").write_bytes(env)
        assert (await operation("context"))["counts"]["registered"] == 1
        paths = {}
        for suffix, config in (("left", "compose.yaml"), ("right", "ops/compose.yaml")):
            slug = run + suffix
            instance = folder + "/workloads/" + slug
            project = "stackpier-" + slug
            payload = dict(name=slug, slug=slug, server_id=servers["B"]["id"], type="docker_compose",
                           desired_state="running", env_json={"VALUE": "platform", "NOT_IN_CONTAINER": "private"},
                           spec_json=dict(compose_file=config))
            await call("workloads", dict(payload, project_name="context"), want=400)
            entry = await call("workloads", dict(payload, template_name="context"), want=201)
            assert entry["template_name"] == "context"
            path = "workloads/" + entry["id"]
            paths[path] = project
            for repeat in (False, True):
                if repeat:
                    await c.run(f"echo runtime > {instance}/project/runtime-file", check=True)
                task = await action(path, "deploy")
                assert task["workload_id"] == entry["id"] and task["template_name"] == "context"
                release = json.loads((await c.run(f"cat {instance}/state/release.json", check=True)).stdout)
                assert set(release["service_image_ids"]) == {"direct", "worker", "labeled"}
                assert (await c.run(f"cat {instance}/project/{Path(config).with_name('.env').as_posix()}", check=True)).stdout.encode() == env
                await c.run(f"""set -e
test "$(stat -c %a {instance}/.env)" = 600
test ! -e {instance}/project/.history
grep -q cache {instance}/project/state/cache.json
grep -q '{entry["id"]}' {instance}/state/identity.json
docker exec {project}-direct-1 sh -ec 'test "$PWD" = /config && test "$FROM_PLATFORM" = platform && test "$OTHER" = project-only && test -z "$VALUE$NOT_IN_CONTAINER"'""", check=True)
                for name in ("worker", "labeled"):
                    container = project + "-" + name + "-1"
                    tag = slug + ":proof" if name == "labeled" else project + "-worker"
                    await c.run(f"""set -e
test "$(docker inspect -f '{{{{.Image}}}}' {container})" = "$(docker image inspect -f '{{{{.Id}}}}' {tag})"
test "$(docker inspect -f '{{{{.Image}}}}' {container})" = {release['service_image_ids'][name]}
docker exec {container} sh -ec 'test "$PWD" = /work && grep -qx source proof && test ! -e secret.tmp && test ! -e .env && test ! -e state && test ! -e runtime-file'""", check=True)
            print("Compose runtime and isolated builds passed", suffix, config, flush=True)
        assert len(paths) == 2
        volumes = await call("servers/" + servers["B"]["id"] + "/docker-volumes/refresh")
        current = {"workloads/" + m["workload_id"]: m["project_name"] for v in volumes for m in v["mounts"] if m["current"]}
        assert paths.items() <= current.items()
        for path in paths:
            await action(path, "remove", dict(remove_mode="full"))
        print("261,269,278,279,281,484,485: same template, independent projects, mount history and image IDs")


    async def permissions():
        c = ssh[1]
        unit = "stackpier-" + run + "sudo.service"
        instance = f"{folder}/workloads/{run}sudo"
        env = instance + "/.env"
        external = folder + "-external"
        await c.run(f"mkdir {external} && echo original > {external}/marker", check=True)
        releases.append(f"grep -qx original {external}/marker && unlink {external}/marker && rmdir {external}")
        v1 = await register("binary", 1)
        await c.run(f"mkdir -p {folder}/workloads", check=True)
        # Exercise the shell stat check and the Python preflight on the actual filesystem.
        for setup, undo in (("mkdir", "rmdir"), ("touch", "unlink"), ("ln -s nonexistent", "unlink")):
            await c.run(f"{setup} {instance}", check=True)
            try:
                await call("workloads", dict(name="binary", slug=run+"sudo", server_id=servers["B"]["id"],
                    type="binary", template_name="binary", desired_state="running",
                    spec_json=dict(executable="heartbeat.sh")), want=409)
            finally:
                await c.run(f"{undo} {instance}", check=True)
        path = await draft("B", "binary", "sudo")
        assert (await call(path + "/deploy-preview"))["deploy_token"]
        await c.run(f"test ! -e {instance} && test ! -L {instance}", check=True)
        identity = dict(server_id=servers["B"]["id"], workload_id=path.split("/")[1], slug=run+"sudo",
                        type="binary", template_id=(await call(path, method="GET"))["template_id"])
        identical = f"mkdir -p {instance}/state {instance}/project && echo '{json.dumps(identity)}' > {instance}/state/identity.json"
        undo_identical = f"unlink {instance}/state/identity.json && rmdir {instance}/state {instance}/project {instance}"
        for setup, undo in ((f"mkdir {instance}", f"rmdir {instance}"), (f"touch {instance}", f"unlink {instance}"),
                            (f"ln -s nonexistent {instance}", f"unlink {instance}"), (identical, undo_identical)):
            await c.run(setup, check=True)
            try:
                preview = await call(path + "/deploy-preview")
                assert "deploy_token" not in preview and preview["conflicts"], preview.get("conflicts")
            finally:
                await c.run(undo, check=True)
        print("470: draft and first preview with missing, occupied and same-identity destinations passed")
        token = secrets.token_hex(20)
        await call(path, dict(spec_json=dict(executable="heartbeat.sh", run_user="nobody"),
                              env_json={"PRIVATE": token}), "PATCH")

        async def deploy(expected):
            task = await action(path, "deploy", expected=expected)
            assert token not in json.dumps(task) and re.fullmatch("[a-f0-9-]+", task["id"])
            await c.run(f"test -z \"$(find /tmp -maxdepth 1 -name 'stackpier-stage-{task['id']}-*' -print -quit)\"",
                        check=True)
            return task

        await deploy("succeeded")
        await logs(path, "smoke-v1")
        await c.run(f"""set -e
test "$(stat -c %a:%U {env})" = 600:root
test "$(stat -c %a:%U {instance}/state)" = 700:root
test "$(ps -o user= -p $(systemctl show {unit} -p MainPID --value))" = nobody
test -x {instance}/project/heartbeat.sh""", check=True)
        assert token not in (await c.run(f"systemctl cat {unit}", check=True)).stdout
        record = instance + "/state/identity.json"
        await c.run(f"mv {record} {external}/identity && ln -s {external}/identity {record}", check=True)
        try:
            preview = await call(path + "/deploy-preview")
            assert preview["conflicts"] and "deploy_token" not in preview
            for name, body in (("restart", None), ("stop", None), ("remove", dict(remove_mode="full"))):
                await action(path, name, body, expected="failed")
                await c.run(f"test -L {record} && systemctl is-active --quiet {unit}", check=True)
            assert json.loads((await c.run(f"cat {external}/identity", check=True)).stdout) == identity
        finally:
            await c.run(f"unlink {record} && mv {external}/identity {record}", check=True)
        print("474: linked identity refused on deploy, control and removal; unit and record preserved")
        v2 = await register("binary", 2)
        await c.run(f"chattr +i {env}", check=True)
        try:
            failure = await deploy("failed")
            assert failure["error_details"]["reason"] == "env_write_failed", failure["error_code"]
            assert (await call(path, method="GET"))["deployed_version"] == v1
        finally:
            await c.run(f"chattr -i {env}", check=True)
        await deploy("succeeded")
        await logs(path, "smoke-v2")
        assert (await call(path, method="GET"))["deployed_version"] == v2
        trap = instance + "/project/trap"
        for setup, cleanup, reason in (
                (f"ln -s {external} {trap}", f"unlink {trap}", "unsafe_entry"),
                (f"mkdir {trap} && mount --bind {external} {trap}", f"umount {trap} && rmdir {trap}", "mount_boundary")):
            await c.run(setup, check=True)
            try:
                preview = await call(path + "/deploy-preview")
                assert "deploy_token" not in preview and preview["conflicts"][0]["reason"] == reason, preview["conflicts"]
                op = await submit_deletion(api, servers["B"])
                failed = await poll("server-deletions/" + op)
                assert (failed["status"], failed["phase"], failed["completed"]) == ("failed", "precheck", 0), failed
                assert failed["items"][0]["reason"] == reason, failed
                await c.run(f"grep -qx original {external}/marker && systemctl is-active --quiet {unit}", check=True)
            finally:
                await c.run(cleanup, check=True)
        await remove_server("B")
        assert token.encode() not in (root / "backend.log").read_bytes()
        print("Non-root SSH, sudo, service user, stage cleanup, link and mount checks passed")

    async def deletion():
        # One live service, a retained instance, a Compose project with a
        # named volume and external bind, plus a draft on the same server.
        c = ssh[1]
        ext = folder + "-external"
        await c.run(f"mkdir {ext}", check=True)
        releases.append(f"if test -f {ext}/marker; then unlink {ext}/marker; fi && rmdir {ext}")
        await c.run(f"echo original > {ext}/marker", check=True)
        volume = await reserve_volume("zcompose")
        await register("binary", 6)
        live = await draft("B", "binary", "alive")
        await action(live, "deploy")
        keep = await draft("B", "binary", "keep")
        await action(keep, "deploy")
        await action(keep, "remove", {"remove_mode": "keep_data"})
        await draft("B", "binary", "draft")
        await register("docker-compose", 6)
        compose = template_dir(root, "docker-compose") / "compose.yaml"
        content = compose.read_text().replace("    volumes:\n", f"    volumes:\n      - data:/data\n      - {ext}:/outside:ro\n")
        compose.write_text(content + "\nvolumes:\n  data: {}\n")
        await register("docker-compose", 7)
        await receipts()
        path = await draft("B", "docker-compose", "zcompose")
        await action(path, "deploy")
        for control in ("stop", "start", "restart"):
            await action(path, control)
        await logs(path, "smoke-v7")
        await c.run(f"docker volume inspect {volume} >/dev/null", check=True)
        obstruction = f"{folder}/workloads/{run}zcompose/unexpected"
        await c.run(f"touch {obstruction}", check=True)
        try:
            srv = servers["B"]
            operation_id = await submit_deletion(api, srv)
            failed = await poll("server-deletions/" + operation_id)
            assert failed["status"] == "failed" and failed["phase"] == "precheck" and failed["completed"] == 0, failed
            assert (await call(live + "/sync"))["observed_state"] == "running"
            assert (await call(path + "/sync"))["observed_state"] == "running"
        finally:
            await c.run(f"unlink {obstruction}", check=True)
        if not os.getenv("M6_ONLY") and not page.url.startswith(url):
            await page.goto(url)
            await page.get_by_placeholder("输入 master_key").fill(key)
            await page.get_by_role("button", name="验证密钥", exact=True).click()
            await expect(page.locator('a[href="#/workloads"]:visible').first).to_be_visible()
        if page.url.startswith(url):
            await page.goto(url + "/#/servers/" + srv["id"])
            await expect(page.get_by_text("删除失败", exact=False)).to_be_visible()
            await open_deletion(page, srv)
            await page.get_by_label("输入完整服务器名称以确认").fill(srv["name"])
            await page.get_by_role("button", name="确认彻底删除").click()
            await expect(page.get_by_text("已核实全部卸载，服务器记录已清除。")).to_be_visible(timeout=90000)
            del servers["B"]
        else:
            await remove_server("B")
        await c.run(f"docker volume inspect {volume} >/dev/null && grep -qx original {ext}/marker", check=True)
        print("Precheck failure without stops, retry, retained data removal, preserved volume and external bind passed", flush=True)

    try:
        await add("B")
        if login:
            await permissions()
            return
        if not os.getenv("M6_ONLY"):
            await add("A")
            await cross()
        await samples()
        if os.getenv("M6_ONLY", "locations") == "locations":
            await working_dirs()
        if os.getenv("M6_ONLY", "context") == "context":
            await compose_context()
        if os.getenv("M6_ONLY", "bounds") == "bounds":
            await compose_bounds()
        if os.getenv("M6_ONLY", "deletion") == "deletion":
            await deletion()
        else:
            await remove_server("B", "no_remote_work")
    finally:
        relay.online = True
        errors = []
        for which in list(servers):
            try:
                await remove_server(which, expected=None)
            except Exception as exc:
                errors.append((which, "uninstall", type(exc).__name__))

        # Do not dismantle an external bind until the owning server is gone.
        if "B" not in servers:
            for command in reversed(releases):
                try:
                    await ssh[1].run(command, check=True)
                except Exception as exc:
                    errors.append(("B", "fixture removal", type(exc).__name__))

        for which, c in zip(("A", "B"), ssh):
            try:
                await c.run(f"rmdir {folder}/workloads {folder} 2>/dev/null; "
                            f"test ! -e {folder} && test ! -e {folder}-external", check=True)
                for query in ("systemctl list-unit-files --no-legend --no-pager",
                              "docker ps -a --format '{{.Names}}'", "docker volume ls -q",
                              "docker network ls --format '{{.Name}}'", "docker image ls --format '{{.Repository}}'"):
                    inventory = await c.run(query, check=True)
                    if run in inventory.stdout:
                        errors.append((which, "residue", query))
            except Exception as exc:
                errors.append((which, "inventory", type(exc).__name__))
        if errors:
            print("Check fixture cleanup", run, errors, flush=True)
            if sys.exc_info()[0] is None:
                raise AssertionError("Fixture cleanup failed for " + run)
        else:
            print("Verified both targets clean", run, flush=True)


async def main():
    if sys.argv[1:] != ["--authorized-vms"]:
        raise SystemExit("Requires explicit authorization for .211 and .213")
    run = "spm6" + secrets.token_hex(5)
    print("Run", run, flush=True)
    with tempfile.TemporaryDirectory() as base:
        root = Path(base)
        key = secrets.token_hex(32)
        async with AsyncExitStack() as stack:
            ssh = []
            for host in ("192.168.5.211", "192.168.5.213"):
                conn = await stack.enter_async_context(asyncssh.connect(host, username="root", password=password(), client_keys=[]))
                ssh.append(conn)
                await conn.run(f"test ! -e /opt/{run}", check=True)
            relay = Relay("192.168.5.213")
            bridge = await stack.enter_async_context(await asyncio.start_server(relay.connect, "127.0.0.1", 0))
            pw = await stack.enter_async_context(async_playwright())
            binary = build(root)

            async def start(restore=False, timeouts=None):
                await manager.aclose()
                if restore:
                    db = root / "data/trust.db"
                    backup = root / "complete.db"
                    if not backup.exists():
                        with closing(sqlite3.connect(db)) as src, closing(sqlite3.connect(backup)) as dst:
                            src.backup(dst)
                    with closing(sqlite3.connect(backup)) as src, closing(sqlite3.connect(db)) as dst:
                        src.backup(dst)
                    (root / "data/.stackpier-restored").write_text("backup-acceptance\n")
                url = await manager.enter_async_context(backend(root, key, binary=binary, graceful=True, timeouts=timeouts))
                api = await pw.request.new_context(base_url=url + "/api/v1/", extra_http_headers={"Authorization": "Bearer " + key})
                manager.push_async_callback(api.dispose)
                return api, url

            browser = await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
            stack.push_async_callback(browser.close)
            page = await browser.new_page()
            login = None
            if os.getenv("M6_ONLY") == "sudo":
                login = await stack.enter_async_context(sudo_login(ssh[1], run))
            manager = await stack.enter_async_context(AsyncExitStack())
            await exercise(root, start, page, key, ssh, relay, bridge.sockets[0].getsockname()[1], run, login)


if __name__ == "__main__":
    asyncio.run(main())
