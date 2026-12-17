"""Isolated M9 test. Only run on the two authorized test guests."""

import argparse
import asyncio
from contextlib import AsyncExitStack, asynccontextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import secrets
import uuid

import asyncssh
from playwright.async_api import async_playwright, expect

HERE = Path(__file__).resolve().parent
PASSWORD = runpy.run_path(str(HERE / "live-lifecycle.py"))["password"]
LO = "127.0.0.1"
SCRIPT = (HERE.parents[1] / "internal/certificate/sync/remote_sync.py").read_bytes().decode()
FILES = ("cert.pem", "chain.pem", "fullchain.pem", "privkey.pem")


def safe_command(user):
    cmd = "python3 -I -c '" + SCRIPT.replace("'", "'\"'\"'") + "'"
    if user != "root":
        cmd = (
            'sudo -n true >/dev/null 2>&1 || { printf \'{"error":"permission_denied"}\\n\'; exit 0; }; exec sudo -n -- '
            + cmd
        )
    return hashlib.sha256(cmd.encode()).hexdigest()


async def write(ftp, path, data, mode=0o600):
    async with ftp.open(path, "wb", attrs=asyncssh.SFTPAttrs(permissions=mode)) as out:
        await out.write(data)
    await ftp.chmod(path, mode)


async def read(ftp, path):
    async with ftp.open(path, "rb") as src:
        return await src.read()


@asynccontextmanager
async def guest(letter):
    ip, user = ("192.168.5.211", "root") if letter == "A" else ("192.168.5.213", "kongshan")
    async with asyncssh.connect(
        ip,
        username="root",
        password=PASSWORD(),
        client_keys=[],
        connect_timeout=10,
        keepalive_interval=15,
        keepalive_count_max=3,
    ) as conn:
        async with conn.start_sftp_client() as ftp:
            root = "/opt/spm9-" + secrets.token_hex(8)
            before = await conn.run(
                "systemctl show stackpier ssh -p MainPID -p ActiveEnterTimestampMonotonic; sha256sum /etc/ssh/sshd_config; if test -e /etc/sudoers; then sha256sum /etc/sudoers; fi",
                check=True,
            )
            await conn.run(f"mkdir -m 700 {root}", check=True)
            try:
                await ftp.put(HERE / "m9_guest.py", root + "/m9_guest.py")
                await ftp.chmod(root + "/m9_guest.py", 0o644)
                hostkey = asyncssh.generate_private_key("ssh-ed25519")
                auth = asyncssh.generate_private_key("ssh-ed25519")
                await write(ftp, root + "/host", hostkey.export_private_key())
                await write(ftp, root + "/login.pub", b"restrict " + auth.export_public_key(), 0o644)
                await write(ftp, root + "/command.sha256", safe_command(user).encode(), 0o644)
                await ftp.chmod(root, 0o755)
                cmd = f"cd {root} && exec unshare --mount --propagation private python3 -B m9_guest.py target {user}"
                async with conn.create_process(cmd) as proc:
                    port = int(await asyncio.wait_for(proc.stdout.readline(), 10))
                    print(letter, root, "private SSH ready", user, hostkey.get_fingerprint()[:17], flush=True)
                    async with conn.forward_local_port(LO, 0, LO, port) as link:
                        try:
                            server = dict(
                                name="M9-" + letter,
                                host=LO,
                                port=2221 if letter == "A" else 2222,
                                username=user,
                                use_sudo=user != "root",
                                monitor_enabled=False,
                                auth_type="private_key",
                                ssh_secret=auth.export_private_key().decode(),
                                managed_root=root + ("/managed" if letter == "A" else "/custom"),
                            )
                            yield conn, ftp, root, link.get_port(), server, hostkey.get_fingerprint()
                        finally:
                            proc.stdin.write("stop\n")
                            await proc.wait(timeout=15)
            finally:
                assert re.fullmatch("/opt/spm9-[0-9a-f]{16}", root) and await ftp.realpath(root) == root
                await ftp.rmtree(root)
                assert not await ftp.exists(root)
                after = await conn.run(before.command, check=True)
                assert before.stdout == after.stdout
                print(letter, "clean; service PIDs/start and SSH/sudo configuration unchanged", flush=True)


@asynccontextmanager
async def site(hosts, binary):
    conn, ftp, root = hosts["A"][:3]
    async with AsyncExitStack() as stack:
        for key, data in hosts.items():
            await stack.enter_async_context(
                await conn.forward_remote_path_to_port(root + "/" + key + ".sock", LO, data[3])
            )
        for name in ("loopback-certificates.py", "certificate_fixture.py"):
            await ftp.put(HERE / name, root + "/" + name)
        await ftp.put(binary, root + "/stackpier")
        digest = hashlib.sha256(binary.read_bytes()).hexdigest()
        await conn.run(f"cd {root} && echo '{digest}  stackpier' | sha256sum -c", check=True)
        async with conn.create_process(f"cd {root} && exec python3 -B m9_guest.py site") as proc:
            line = await asyncio.wait_for(proc.stdout.readline(), 30)
            ready = re.fullmatch("M8 browser site ready (" + root + "/cert-[a-z0-9_]+)\n", line)
            if not ready:
                raise RuntimeError("site startup failed " + (await proc.stderr.read())[-450:])
            work = ready[1]
            try:
                data = json.loads(await read(ftp, work + "/site.json"))
                async with conn.forward_local_port(LO, 0, LO, data["port"]) as listener:
                    yield f"http://127.0.0.1:{listener.get_port()}", work, data
            finally:
                await write(ftp, work + "/close", b"")
                res = await proc.wait(timeout=30)
                assert res.exit_status == 0, res.stderr[-300:]
                print("manager stopped", res.stdout[:240], flush=True)


async def exercise(hosts, url, work, data, pw):
    http = await pw.request.new_context(
        base_url=url + "/api/v1/", extra_http_headers={"Authorization": "Bearer " + data["master"]}
    )

    async def api(path, body=None, method=None, status=200, key=None):
        verb = method or ("GET" if body is None else "POST")
        res = await http.fetch(
            path, method=verb, data=body, headers={"Idempotency-Key": key or str(uuid.uuid4())}
        )
        raw = await res.text()
        # Server CRUD intentionally echoes SSH fields under API §4.2. Never log those responses.
        if not re.fullmatch(r"servers(?:/[0-9a-f-]+(?:/trust-host-key)?)?", path):
            assert not any(s in raw for s in ("PRIVATE KEY", data["master"], *data["tokens"]))
        obj = json.loads(raw)
        assert res.status == status, (
            verb,
            path,
            res.status,
            obj.get("error", {}).get("code"),
            (obj.get("error", {}).get("details") or {}).get("reason"),
        )
        return obj.get("data", obj.get("error"))

    async def preview(path, fields):
        info = await api(path + "/preview", fields)
        assert info.get("confirm_token"), (path, info.get("blockers"))
        return dict(fields, confirm_token=info["confirm_token"])

    async def submit(path, fields, allow_cleanup_failure=False):
        rep = await api(path, fields, status=202)
        for _ in range(600):
            run = await api("certificate-runs/" + rep["run_id"])
            if run["status"] not in ("pending", "running"):
                print(path, run["id"][:8], run["status"], run["stage"], run.get("reason"), flush=True)
                assert run["status"] == "succeeded" or (allow_cleanup_failure and run["status"] == "failed")
                return rep["resource_id"]
            await asyncio.sleep(0.2)
        raise TimeoutError(path)

    assert (await api("health"))["status"] == "ok"
    fingerprints = {}

    async def check_files(label, cert, generations):
        conn, ftp, root, _, server, _ = hosts[label]
        name = cert["directory_name"]
        assert re.fullmatch("[a-z0-9.-]+", name)
        directory = server["managed_root"] + "/cert/" + name
        origin = work + "/app/data/cert/" + name
        current = await ftp.readlink(directory + "/.current")
        assert re.fullmatch(r"\.versions/[a-f0-9-]+", current)
        versions = set(await ftp.listdir(directory + "/.versions")) - {".", ".."}
        assert len(versions) == generations and current[10:] in versions, (versions, current, generations)
        for folder in [directory, directory + "/.versions", directory + "/" + current]:
            meta = await ftp.stat(folder)
            assert meta.permissions & 0o777 == 0o700 and meta.uid == meta.gid == 0
        sums = "sha256sum " + " ".join(FILES)
        version = cert["current_version_id"]
        if version not in fingerprints:
            fingerprints[version] = (await hosts["A"][0].run(f"cd {origin} && {sums}", check=True)).stdout
        expected = fingerprints[version]
        actual = (await conn.run(f"cd {directory} && {sums}", check=True)).stdout
        assert expected == actual, label
        for f in FILES:
            assert await ftp.readlink(directory + "/" + f) == ".current/" + f
            meta = await ftp.stat(directory + "/" + f)
            assert meta.uid == meta.gid == 0
            assert meta.permissions & 0o777 == (0o600 if f == "privkey.pem" else 0o644)
        await conn.run(
            f'cd {directory} && test "$(openssl x509 -noout -pubkey -in cert.pem)" = "$(openssl pkey -pubout -in privkey.pem)" && cat cert.pem chain.pem | cmp - fullchain.pem',
            check=True,
        )
        print(
            "files",
            label,
            name,
            cert["current_version_id"][:8],
            current[10:18],
            "4/4",
            generations,
            flush=True,
        )
        return current

    async def snapshot(endpoint):
        return {x["server_name"][-1]: x for x in await api(endpoint)}

    async def wait(endpoint, states, previous=None):
        for _ in range(220):
            rows = await snapshot(endpoint)
            if set(rows) == set(states) and all(
                rows[k]["state"] == v
                and rows[k]["last_task_id"]
                and (
                    not previous
                    or k not in previous
                    or rows[k]["last_task_id"] != previous[k]["last_task_id"]
                )
                for k, v in states.items()
            ):
                for k, r in rows.items():
                    task = await api("tasks/" + r["last_task_id"])
                    sync = task["certificate_sync"]
                    assert not task.get("workload_id") and task["action"] == "certificate_sync"
                    if states[k] == "synced":
                        assert r["current_version_id"] == r["verified_version_id"]
                    print(
                        k,
                        task["id"][:8],
                        sync["trigger"],
                        sync["result"],
                        r["state"],
                        r["reason"],
                        flush=True,
                    )
                return rows
            await asyncio.sleep(0.2)
        raise TimeoutError([(k, r["state"], r["reason"]) for k, r in rows.items()])

    async def mark(ftp, name, enable=True):
        if enable:
            await write(ftp, name, b"")
        else:
            await ftp.remove(name)

    async def pair(name):
        return dict(
            fullchain_pem=(await read(hosts["A"][1], work + "/" + name + ".pem")).decode(),
            private_key_pem=(await read(hosts["A"][1], work + "/" + name + ".key")).decode(),
        )

    legacy = await submit(
        "certificates/import", await preview("certificates/import", dict(await pair("legacy"), name="legacy"))
    )
    assert not await api("servers")
    ids = []
    for label, host in hosts.items():
        rec = await api("servers", host[4], status=201)
        ids.append(rec["id"])
        path = "servers/" + rec["id"]
        await api(path + "/trust-host-key", {"confirm_change": True})
        assert (await api(path))["host_key_fingerprint"] == host[5]
        print(label, "verified host identity", flush=True)
    path = "certificates/" + legacy
    cert = await api(path)
    targets = path + "/sync-targets"
    add = await preview(
        targets, dict(revision=cert["revision"], server_ids=ids, auto_sync=True, sync_now=True)
    )
    await api(targets, dict(add, directory="/not-allowed"), status=400)
    await api(targets, dict(add, revision=cert["revision"] + 1), status=409)
    assert not await api(targets)
    key = str(uuid.uuid4())
    rep = await api(targets, add, status=201, key=key)
    assert rep == await api(targets, add, status=201, key=key)
    both = dict(A="synced", B="synced")
    rows = await wait(targets, both)
    for k in hosts:
        await check_files(k, cert, 1)
    old = cert["current_version_id"]
    for action, payload in (("import", await pair("new")), ("restore", dict(version_id=old))):
        await submit(
            path + "/" + action, await preview(path + "/" + action, dict(payload, revision=cert["revision"]))
        )
        cert = await api(path)
        rows = await wait(targets, both, rows)
        for k in hosts:
            await check_files(k, cert, 2)
    assert cert["current_version_id"] == old
    cred = await api("cloudflare/credentials", dict(name="M9 DNS", api_token=data["tokens"][0]), status=201)
    await api("cloudflare/credentials/" + cred["id"] + "/verify", dict(revision=cred["revision"]))
    terms = await api("certificate-accounts/terms?environment=production")
    account = await submit("certificate-accounts", dict(terms, name="m9", email="m9@example.org"))
    fields = dict(
        name="Wildcard",
        primary_domain="example.com",
        additional_domains=["*.example.com"],
        account_id=account,
        default_credential_id=cred["id"],
        key_algorithm="ec_p256",
        auto_renew=False,
        renew_before_days=15,
    )
    receipt = await api("certificates", await preview("certificates", fields), status=202)
    path = "certificates/" + receipt["resource_id"]
    targets = path + "/sync-targets"
    page = await (await pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)).new_page()
    await page.context.grant_permissions(["clipboard-read", "clipboard-write"], origin=url)
    page.set_default_timeout(8000)

    def button(name, within=None):
        return (within or page).get_by_role("button", name=name, exact=True)

    def row(label):
        return page.get_by_role("row").filter(has_text="M9-" + label)

    async def refresh():
        await page.reload()
        await button("添加服务器").wait_for()

    await page.goto(url)
    await page.locator("#access-key").fill(data["master"])
    await button("验证密钥").click()
    await page.locator('a[href="#/workloads"]:visible').first.wait_for()
    await page.goto(url + "/#/certificates/list:" + receipt["resource_id"])
    async with page.expect_response(url + "/api/v1/servers") as response:
        await button("添加服务器").click()
    received = (await (await response.value).json())["data"]
    echoed = sum(bool(s.get("ssh_secret") or s.get("ssh_passphrase")) for s in received)
    print("legacy server selector responses with SSH credentials", echoed, flush=True)
    del received
    for k in hosts:
        await page.get_by_role("checkbox", name=re.compile("M9-" + k)).check()
    assert await page.get_by_role("checkbox", name=re.compile("保存后立即")).is_disabled()
    assert await page.get_by_role("checkbox", name=re.compile("自动同步（")).is_checked()

    async def check_browser():
        content = await page.evaluate("JSON.stringify([localStorage,sessionStorage,document.body.innerText])")
        assert not any(
            s in content
            for s in (
                "PRIVATE KEY",
                data["key"].splitlines()[1],
                *data["tokens"],
                *(host[4]["ssh_secret"].splitlines()[1] for host in hosts.values()),
            )
        )

    await check_browser()
    await button("预览同步范围").click()
    await button("确认添加").click()
    await page.get_by_role("dialog").wait_for(state="hidden")
    await mark(hosts["A"][1], work + "/release")
    for _ in range(250):
        rec = await api("certificate-runs/" + receipt["run_id"])
        if rec["status"] not in ("running", "pending"):
            print("first issuance", rec["status"], rec["stage"], rec["reason"], flush=True)
            assert rec["status"] == "succeeded"
            break
        await asyncio.sleep(0.15)
    else:
        raise TimeoutError("first issuance")
    rows = await wait(targets, both)
    cert = await api(path)
    for k in hosts:
        await check_files(k, cert, 1)
    first_version = cert["current_version_id"]
    print("UI first issuance", cert["current_version"]["domains"], flush=True)
    config = dict(auto_renew=True, revision=cert["revision"])
    await api(path + "/configure", await preview(path + "/configure", config))
    rows = await wait(targets, both, rows)
    cert = await api(path)
    run = await api("certificate-runs/" + cert["last_run_id"])
    print("automatic", run["trigger"], run["action"], flush=True)
    for k in hosts:
        await check_files(k, cert, 2)
    assert run["trigger"] == "scheduled" and run["status"] == "succeeded"
    assert cert["current_version_id"] != first_version
    await refresh()
    await button("复制 M9-B 目标目录").click()
    assert await page.evaluate("navigator.clipboard.readText()") == rows["B"]["directory"]
    await button("关闭", row("B")).click()
    await button("开启", row("B")).wait_for()
    assert not (await snapshot(targets))["B"]["auto_sync"]
    await button("全部同步").click()
    await button("预览全部同步").click()
    await button("确认全部同步").click()
    prev_b = rows["B"]["last_task_id"]
    rows = await wait(targets, both, {"A": rows["A"]})
    assert rows["B"]["last_task_id"] == prev_b
    await button("同步", row("B")).click()
    rows = await wait(targets, both, {"B": rows["B"]})
    assert (await api("tasks/" + rows["B"]["last_task_id"]))["certificate_sync"]["result"] == "unchanged"
    await button("开启", row("B")).click()
    await button("预览授权范围").click()
    await button("确认开启自动同步").click()
    await button("关闭", row("B")).wait_for()
    config = dict(auto_renew=False, revision=cert["revision"])
    await api(path + "/configure", await preview(path + "/configure", config))
    assert all(r["auto_sync"] for r in (await snapshot(targets)).values())

    async def renew(allow_cleanup_failure=False):
        config = dict(revision=(await api(path))["revision"])
        await submit(path + "/renew", await preview(path + "/renew", config), allow_cleanup_failure)
        return await api(path)

    offline = hosts["A"][2] + "/B.offline"
    await mark(hosts["A"][1], offline)
    await asyncio.sleep(0.5)
    before = cert
    cert = await renew()
    rows = await wait(targets, dict(A="synced", B="failed"), rows)
    await check_files("A", cert, 2)
    await check_files("B", before, 2)
    assert rows["B"]["reason"] == "server_offline"
    await mark(hosts["A"][1], offline, False)

    # Point only the isolated B relay at the other host, then deny the test
    # account elevation in the private namespace. Neither may change B's files.
    wrong = hosts["A"][2] + "/B.wrong-key"
    policy = hosts["B"][2] + "/sudoers"
    original = await read(hosts["B"][1], policy)
    for reason in ("identity_changed", "permission_denied"):
        if reason == "identity_changed":
            await mark(hosts["A"][1], wrong)
        else:
            await write(hosts["B"][1], policy, b"# no test elevation\n", 0o440)
        await refresh()
        await button("重试", row("B")).click()
        rows = await wait(targets, dict(A="synced", B="failed"), {"B": rows["B"]})
        assert rows["B"]["reason"] == reason
        await check_files("B", before, 2)
        if reason == "identity_changed":
            await mark(hosts["A"][1], wrong, False)
        else:
            await write(hosts["B"][1], policy, original, 0o440)
    await refresh()
    await button("重试", row("B")).click()
    rows = await wait(targets, both, {"B": rows["B"]})
    await check_files("B", cert, 2)
    assert cert["last_run_id"] == (await api(path))["last_run_id"]

    drop = hosts["B"][2] + "/drop-receipt"
    await mark(hosts["B"][1], drop)
    cert = await renew()
    rows = await wait(targets, dict(A="synced", B="needs_review"), rows)
    await mark(hosts["B"][1], drop, False)
    current = await check_files("B", cert, 2)
    target = rows["B"]
    await api(
        targets + "/" + target["id"] + "/sync",
        dict(revision=target["revision"], version_id=cert["current_version_id"]),
        status=409,
    )
    await refresh()
    await button("核实", row("B")).click()
    rows = await wait(targets, both, {"B": target})
    await button("同步", row("B")).wait_for()
    assert current == await check_files("B", cert, 2)
    assert (await api("tasks/" + rows["B"]["last_task_id"]))["certificate_sync"]["trigger"] == "reconcile"
    deny = work + "/deny-cleanup"
    await mark(hosts["A"][1], deny)
    previous = cert["current_version_id"]
    cert = await renew(allow_cleanup_failure=True)
    assert cert["current_version_id"] != previous
    failed = await api("certificate-runs/" + cert["last_run_id"])
    (stage,) = failed["retryable_stages"]
    assert stage == "cleanup" and failed["reason"] == "cleanup_failed", stage
    rows = await wait(targets, both, rows)
    for k in hosts:
        await check_files(k, cert, 2)
    await mark(hosts["A"][1], deny, False)
    await submit(
        "certificate-runs/" + failed["id"] + "/retry", dict(revision=failed["revision"], stage=stage)
    )
    assert (await api(path))["current_version_id"] == cert["current_version_id"]
    assert rows == await snapshot(targets)
    print("cleanup retry left the published version and both tasks unchanged", flush=True)
    await refresh()
    detail = page.url
    await row("B").get_by_role("link", name="M9-B", exact=True).click()
    server_row = page.get_by_role("row").filter(has_text="Wildcard")
    await expect(server_row).to_contain_text(rows["B"]["directory"])
    await server_row.get_by_role("link", name="查看任务").click()
    await page.reload()
    await expect(page.locator("body")).to_contain_text(cert["current_version_id"])
    await page.goto(detail)
    for k, rec in rows.items():
        reverse = await api("servers/" + rec["server_id"] + "/certificate-sync-targets")
        assert next(x for x in reverse if x["id"] == rec["id"]) == rec
        await button("移除", row(k)).click()
        await button("确认解除关系").click()
        await row(k).wait_for(state="hidden")
        await check_files(k, cert, 2)
    assert not await api(targets)
    assert not await api("workloads")
    await check_browser()
    print("UI verified add/copy/disable/all/manual/enable/retry/reconcile/remove; no workloads", flush=True)
    await page.context.browser.close()
    await http.dispose()


async def main(binary):
    async with AsyncExitStack() as stack:
        hosts = {k: await stack.enter_async_context(guest(k)) for k in ("A", "B")}
        url, work, data = await stack.enter_async_context(site(hosts, binary))
        async with async_playwright() as pw:
            await exercise(hosts, url, work, data, pw)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--authorized-vms", action="store_true", required=True)
    parser.add_argument("binary", type=Path)
    opt = parser.parse_args()
    if not __debug__:
        raise SystemExit("requires assertions")
    asyncio.run(main(opt.binary))
