"""M7 isolated Linux rehearsal. Only the explicitly authorized pair is supported."""
import asyncio
from contextlib import AsyncExitStack
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import secrets
import subprocess
import sys
import tempfile
import uuid

import asyncssh
from playwright.async_api import async_playwright, expect
from browser_trust_fixture import backend, build, template_dir


lifecycle = runpy.run_path(str(Path(__file__).with_name("live-lifecycle.py")))
SQL = "all_databases.sql"
COMPOSE = """services:
  db:
    image: mysql:8.4.4
    environment:
      MYSQL_ROOT_PASSWORD: ${MYSQL_ROOT_PASSWORD}
    healthcheck:
      test: ["CMD-SHELL", "MYSQL_PWD=$$MYSQL_ROOT_PASSWORD mysql -h127.0.0.1 -uroot -e 'select 1' >/dev/null"]
      interval: 2s
      timeout: 4s
      retries: 60
    volumes:
      - ./my.cnf:/etc/mysql/conf.d/fixture.cnf:ro
      - ./data:/var/lib/mysql
      - ./sql:/docker-entrypoint-initdb.d:ro
"""
DUMP = """#!/bin/sh
set -eu
docker compose -p "$STACKPIER_COMPOSE_PROJECT" -f compose.yaml exec -T db sh -c '
export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
exec mysqldump --all-databases --single-transaction --routines --triggers --events --no-tablespaces --flush-privileges --set-gtid-purged=OFF
' > "$STACKPIER_BACKUP_DIR/all_databases.sql"
"""


def definition(fmt="mysql-full-sql", target="sql", outputs=None):
    method = dict(id="full", name="Full", kind="script", entry="dump.sh", interpreter="/bin/sh",
                  dependencies=["compose.yaml"], run_as="root", env_names=[], requires_running=True,
                  container_access=True, timeout_sec=180, max_bytes=134217728, max_entries=1000,
                  format_id=fmt, format_version=1, outputs=outputs or [
                      dict(path=SQL, type="file", required=True, allow_empty=False)])
    profile = dict(id="init", format_id=fmt, format_version=1, workload_types=["docker_compose"],
                   compatibility=fmt+"-v1", mode="copy_before_start", target=target, owner="root",
                   permissions=0o755 if target == "sql" else 0o700)
    return dict(schema_version=1, methods=[method], restore_profiles=[profile])


class Exercise:
    def __init__(self, root, run, api, ssh):
        self.root, self.run, self.api, self.ssh = root, run, api, ssh
        self.servers, self.slugs = {}, []
        self.password = secrets.token_hex(20)
        self.login = secrets.token_hex(20)
        self.folder = "/opt/" + run

    async def call(self, path, data=None, method="POST", status=200, key=None):
        headers = {"Idempotency-Key": key or str(uuid.uuid4())}
        if isinstance(data, bytes):
            headers["Content-Type"] = "application/octet-stream"
        response = await self.api.fetch(path, data=data, method=method, headers=headers, timeout=240000)
        result = await response.json()
        if response.status != status:
            error = result.get("error", {})
            details = error.get("details") or {}
            raise AssertionError((path, response.status, error.get("code"), details.get("reason"), details.get("field")))
        return result.get("data", result.get("error"))

    async def get(self, path):
        return await self.call(path, method="GET")

    async def poll(self, path, expected="succeeded"):
        for _ in range(600):
            state = await self.get(path)
            if state["status"] not in ("queued", "pending", "running"):
                if state["status"] != expected:
                    raise AssertionError((path, state["status"], state.get("error_code"), state.get("reason"),
                                          state.get("sync_failure_stage"), state.get("error_message"),
                                          [(i.get("reason"), i.get("message"), [(a["stage"], a.get("reason")) for a in i.get("attempts",[])])
                                           for i in state.get("items", [])]))
                return state
            await asyncio.sleep(.5)
        raise TimeoutError(path)

    async def register(self, name, compose, script, spec):
        base = template_dir(self.root, name)
        base.mkdir(parents=True, exist_ok=True)
        for path, text in {"compose.yaml": compose, "dump.sh": script, "stackpier-backup.json": json.dumps(spec)}.items():
            (base / path).write_bytes(text.encode())
        version = await self.scan(name)
        template = template_dir(self.root, name).name
        await self.enable(template, version)
        print("Enabled", name, template, version, flush=True)
        return template, version

    async def scan(self, name):
        project = "project-templates/" + name
        op = await self.call(project + "/scan", status=202)
        scan = await self.poll("template-operations/" + op["operation_id"], "completed")
        assert scan["counts"]["registered"] == 1
        return (await self.get(project + "/versions"))[0]["version"]

    async def enable(self, template, version):
        base = "project-templates/" + template
        d = await self.get(f"{base}/versions/{version}/backup-definition")
        assert d["valid"], d.get("reason")
        data = dict(version=version, digest=d["digest"], revision=d["revision"])
        p = await self.call(base + "/backup-definition/preview", data)
        assert not p["blockers"], p["blockers"]
        await self.call(base + "/backup-definition/enable", dict(data, confirm_token=p["confirm_token"]))

    async def add(self, which, login, port=22):
        host = "192.168.5." + str(which) if port == 22 else "127.0.0.1"
        server = await self.call("servers", dict(name=self.run+str(which), host=host, port=port, **login,
                                 monitor_enabled=False, managed_root=self.folder), status=201)
        self.servers[which] = server
        await self.call("servers/" + server["id"] + "/probe")

    async def import_sql(self, template, version):
        sql = f"""CREATE DATABASE sample;
USE sample;
CREATE TABLE items (k varchar(20) PRIMARY KEY);
INSERT INTO items VALUES ('A');
CREATE PROCEDURE show_items() SELECT k FROM items ORDER BY k;
CREATE USER 'reader'@'%' IDENTIFIED BY '{self.login}';
GRANT SELECT, EXECUTE ON sample.* TO 'reader'@'%';
""".encode()
        data = dict(template_id=template, version=version, format_id="mysql-full-sql", format_version=1,
                    source="synthetic fixture", entries=[dict(path=SQL, type="file", size=len(sql),
                    sha256=hashlib.sha256(sql).hexdigest())])
        p = await self.call("backup-imports/preview", data)
        assert not p["blockers"], p["blockers"]
        session = await self.call("backup-imports", dict(data, confirm_token=p["confirm_token"]), status=201)
        path = "backup-imports/" + session["import_id"]
        await self.call(path + "/files/0", sql, method="PUT")
        assert (await self.get(path))["entries"][0]["received"]
        ref = await self.call(path + "/commit", {}, status=202)
        saved = (await self.poll("backup-operations/" + ref["operation_id"]))["result_id"]
        print("Imported synthetic SQL", saved, flush=True)
        return saved

    async def deploy(self, which, suffix, template, version, backup=None, env=None, profile="init", rebuild=False):
        slug = self.run + suffix
        self.slugs.append((which, slug))
        data = dict(name=slug, slug=slug, server_id=self.servers[which]["id"], type="docker_compose",
                    template_id=template, spec_json=dict(compose_file="compose.yaml"), desired_state="running",
                    env_json=env if env is not None else {"MYSQL_ROOT_PASSWORD": self.password})
        if backup:
            data["initial_backup"] = dict(backup_id=backup, target_version=version, restore_profile_id=profile)
        if rebuild:
            data.pop("spec_json")
            data.pop("env_json")
            data.update(config_source="disaster", desired_state="stopped")
        wid = (await self.call("workloads", data, status=201))["id"]
        try:
            await self.publish(wid, backup)
        except Exception:
            folder = f"{self.folder}/workloads/{slug}"
            evidence = await self.ssh[which].run(f"""cd {folder}
ls -1 state
if test -e state/restore.json; then python3 -c "import json; print(json.load(open('state/restore.json'))['phase'])"; fi
if test -d project/data/mysql; then echo initialized; fi
docker ps -a --filter label=com.docker.compose.project=stackpier-{slug} --format '{{{{.Names}}}} {{{{.Status}}}}'""")
            print("Remote evidence", evidence.stdout, flush=True)
            raise
        print("Published", which, slug, wid, flush=True)
        return wid

    async def publish(self, wid, backup=None):
        path = "workloads/" + wid
        view = await self.call(path + "/deploy-preview")
        assert not view["conflicts"], [(c.get("reason"), c.get("path")) for c in view["conflicts"]]
        if backup:
            assert view.get("restore")
        ref = await self.call(path + "/actions/deploy", dict(deploy_token=view["deploy_token"]), status=202)
        await self.poll("tasks/" + ref["task_id"])

    async def sql(self, which, suffix, query, reader=False):
        cli = "docker exec -i stackpier-" + self.run + suffix + "-db-1 sh -c "
        # Only synthetic credentials are supplied. Send SQL and the password via stdin.
        user = "reader" if reader else "root"
        secret = self.login if reader else self.password
        cmd = cli + "'read -r MYSQL_PWD; export MYSQL_PWD; exec mysql -h127.0.0.1 -BN -u" + user + "'"
        for _ in range(60):
            result = await self.ssh[which].run(cmd, input=secret + "\n" + query + "\n")
            if result.exit_status == 0:
                return result.stdout.splitlines()
            await asyncio.sleep(1)
        raise AssertionError(("MySQL query failed", which, result.exit_status, result.stderr[:64]))

    async def export(self, wid, mode="data", expected="succeeded", method="full"):
        body = dict(method_id=method, content_mode=mode)
        base = "workloads/" + wid
        view = await self.call(base+"/backup-preview", body)
        assert not view["blockers"], view["blockers"]
        key = str(uuid.uuid4())
        request = dict(body, confirm_token=view["confirm_token"])
        result = await self.call(base+"/backups", request, status=202, key=key)
        assert result == await self.call(base+"/backups", request, status=202, key=key)
        assert (await self.get("backup-requests/"+key))["result_id"] == result["batch_id"]
        batch = await self.poll("backup-batches/"+result["batch_id"], expected)
        return batch["items"][0]

    async def mysql(self):
        name = "mysql-fixture"
        base = template_dir(self.root, name)
        base.mkdir(parents=True)
        config = "[mysqld]\nmax_connections={}\n"
        (base/"my.cnf").write_text(config.format(151), newline="\n")
        single = DUMP.replace("--all-databases", "--databases sample").replace(SQL, "sample.sql")
        (base/"single.sh").write_bytes(single.encode())
        source = Path(__file__).with_name("testdata") / "backup-export.go"
        subprocess.run(["go", "build", "-trimpath", "-o", str(base/"exporter"), str(source)],
                       env=dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH="amd64"), check=True)
        spec = definition()
        def output(path):
            return [dict(path=path, type="file", required=True, allow_empty=False)]
        full = spec["methods"][0]
        native = dict(full, id="program", name="Native", kind="program", format_id="marker",
                      entry="exporter", dependencies=[], container_access=False, env_names=["CHECK_RELEASE"],
                      outputs=output("marker.txt"))
        native.pop("interpreter")
        paths = dict(native, id="config", name="Stable paths", kind="paths", format_id="config",
                     sources=["my.cnf"], env_names=[], outputs=output("my.cnf"))
        paths.pop("entry")
        spec["methods"].extend([native, paths, dict(full, id="single", name="Sample only", entry="single.sh",
                                                   format_id="mysql-single", outputs=output("sample.sql"))])
        tid, version = await self.register(name, COMPOSE, DUMP, spec)
        seed = await self.import_sql(tid, version)
        a = await self.deploy(211, "a", tid, version, seed)
        assert await self.sql(211, "a", "CALL sample.show_items();", True) == ["A"]
        await self.sql(211, "a", "INSERT INTO sample.items VALUES ('B');")
        base = template_dir(self.root, name)
        (base/"my.cnf").write_text(config.format(152), newline="\n")
        v2 = await self.scan(name)
        await self.call("workloads/"+a, dict(env_json=dict(MYSQL_ROOT_PASSWORD=self.password, CHECK_RELEASE="second")), method="PATCH")
        await self.publish(a)
        assert await self.sql(211, "a", "SELECT @@max_connections;") == ["152"]
        item = await self.export(a)
        saved = item["backup_id"]
        print("Saved after B", saved, item["attempts"][0]["stage"], flush=True)
        assert len(await self.get("project-templates/mysql-fixture/versions")) == 2
        (base/"my.cnf").write_text(config.format(153), newline="\n")
        v3 = await self.scan(name)
        b = await self.deploy(213, "sudo", tid, v3, saved)
        assert await self.sql(213, "sudo", "SELECT @@max_connections;") == ["153"]
        assert await self.sql(213, "sudo", "CALL sample.show_items();", True) == ["A", "B"]
        await self.sql(213, "sudo", "INSERT INTO sample.items VALUES ('C');")
        assert await self.sql(211, "a", "CALL sample.show_items();", True) == ["A", "B"]
        await self.publish(b)
        assert await self.sql(213, "sudo", "CALL sample.show_items();", True) == ["A", "B", "C"]
        (base/"my.cnf").write_text(config.format(154), newline="\n")
        v4 = await self.scan(name)
        assert version < v2 < v3 < v4
        await self.call("workloads/"+a, dict(env_json=dict(MYSQL_ROOT_PASSWORD=self.password,
                                                            CHECK_RELEASE="unpublished")), method="PATCH")
        for wid, ver, method, expected in [(a, v2, "program", b"second"), (b, v3, "config", config.format(153).encode())]:
            entry = await self.export(wid, method=method)
            assert entry["source"]["version"] == ver
            assert await self.download(entry["backup_id"]) == expected
        print("Native and stable path exports use deployed inputs", v2, v3, "latest", v4, flush=True)
        print("MySQL A+B, routine, login, independent C, redeploy and unchanged template verified", flush=True)
        for which, suffix, wid in [(211, "a", a), (213, "sudo", b)]:
            path = "workloads/"+wid+"/restore"
            status = await self.get(path)
            assert status["phase"] == "consumed" and status["verification"] == "unverified"
            pre = await self.call(path+"/cleanup-preview", {})
            assert pre["blockers"] and "confirm_token" not in pre
            if which == 211:
                await self.verify_in_browser(wid)
            else:
                await self.call(path+"/verification", dict(passed=True, checks=["tables", "records", "routines", "accounts", "login"],
                                                           revision=status["revision"]))
                preview = await self.call(path+"/cleanup-preview", {})
                assert not preview["blockers"], preview["blockers"]
                await self.call(path+"/cleanup", dict(confirm_token=preview["confirm_token"]))
            checked = await self.get(path)
            assert checked["verification"] == "passed" and checked["cleaned_at"]
            await self.ssh[which].run(f"test ! -e {self.folder}/workloads/{self.run}{suffix}/project/sql/{SQL}", check=True)
        assert (await self.get("workload-backups/"+saved))["status"] == "available"
        print("Both SQL copies removed after verification, managed backup retained", flush=True)
        await self.plan(a, b, v2, v3)
        assert len(await self.get("project-templates/mysql-fixture/versions")) == 4

    async def verify_in_browser(self, wid):
        browser = await self.pw.chromium.launch(channel=os.getenv("STACKPIER_BROWSER") or None)
        try:
            page = await browser.new_page()
            page.set_default_timeout(15000)
            errors, urls = [], []
            page.on("pageerror", lambda e: errors.append(e.name))
            page.on("request", lambda request: urls.append(request.url))
            button = lambda text: page.get_by_role("button", name=text, exact=True)
            await page.goto(self.url)
            await page.get_by_placeholder("输入 master_key").fill(self.key)
            await button("验证密钥").click()
            await expect(page.locator('a[href="#/workloads"]:visible').first).to_be_visible()
            await page.goto(self.url + "/#/workloads/" + wid)
            await expect(page.get_by_text("文件已就位", exact=True)).to_be_visible()
            await expect(page.get_by_text("发布完成", exact=True)).to_be_visible()
            await expect(button("验证通过")).to_be_disabled()
            await expect(button("清理初始化文件")).to_have_count(0)
            for check in ["表结构", "关键记录", "存储过程和函数", "账号和授权", "应用登录"]:
                await page.get_by_role("checkbox", name=check, exact=True).check()
            await button("验证通过").click()
            await button("记录结果").click()
            await button("清理初始化文件").click()
            await expect(page.get_by_text("只删除本次恢复写入", exact=False)).to_be_visible()
            await button("确认清理").click()
            await expect(page.get_by_text("已清理", exact=True)).to_be_visible()
            await page.reload()
            await expect(page.get_by_text("已清理", exact=True)).to_be_visible()
            assert not errors and all(self.key not in url and self.password not in url for url in urls)
            print("Chrome confirmed five business checks and SQL cleanup, persisted across refresh", flush=True)
        finally:
            await browser.close()

    async def plan(self, a, b, v2, v3):
        policy = dict(name="Two servers", schedule=dict(cron="5 3 * * *", timezone="Asia/Shanghai"),
                      groups=[dict(mode="parallel", members=[
                          dict(member_id="a", workload_id=a, method_id="full", content_mode="data"),
                          dict(member_id="b", workload_id=b, method_id="full", content_mode="disaster")])],
                      rules=[dict(member_ids=["a","b"], compression="gzip", destination_ids=["second"]),
                             dict(member_ids=["a"], compression="none", destination_ids=[])])
        batch = await self.enable_and_run(policy)
        assert [item["source"]["version"] for item in batch["items"]] == [v2, v3]
        assert batch["counts"] == {"succeeded":2} and batch["cleanup"] == "succeeded"
        assert len(batch["archives"]) == 2 and self.password not in json.dumps(batch)
        copy = batch["archives"][0]["copies"][0]
        assert copy["status"] == "succeeded"
        sql = await self.download(batch["items"][0]["backup_id"], copy["object_id"])
        assert b"sample" in sql and b"show_items" in sql and self.password.encode() not in sql
        saved = batch["items"][1]["backup_id"]
        assert (await self.get("workload-backups/"+saved))["content_mode"] == "disaster"
        print("Parallel backup via sudo, full and reduced archives, independent copy and member download verified",
              batch["id"], flush=True)
        single = dict(name="Single schema", schedule=dict(cron="25 2 * * *", timezone="Asia/Shanghai"), rules=[],
                      groups=[dict(mode="serial", members=[dict(member_id="a", workload_id=a,
                                                                 method_id="single", content_mode="data")])])
        subset = await self.enable_and_run(single)
        assert subset["archives"] == [] and subset["plan_id"] != batch["plan_id"]
        sql = await self.download(subset["items"][0]["backup_id"])
        assert b"show_items" in sql and b"Current Database: `mysql`" not in sql
        await self.rebuild(saved)

    async def enable_and_run(self, policy):
        plan = await self.call("backup-plans", policy, status=201)
        path = "backup-plans/"+plan["id"]
        for action in ("enable", "run"):
            preview = await self.call(path+"/preview", dict(action=action))
            assert not preview["blockers"], preview["blockers"]
            assert self.password not in json.dumps(preview)
            result = await self.call(path+"/"+action, dict(revision=plan["revision"], confirm_token=preview["confirm_token"]),
                                     status=200 if action == "enable" else 202)
            if action == "enable":
                plan = result
        return await self.poll("backup-batches/"+result["batch_id"])

    async def download(self, saved, obj=""):
        base = "workload-backups/"+saved
        data = dict(object_id=obj, scope="member")
        view = await self.call(base+"/download-preview", data)
        assert not view["blockers"], view["blockers"]
        response = await self.api.post(base+"/download", data=dict(data, confirm_token=view["confirm_token"]),
                                       headers={"Idempotency-Key":str(uuid.uuid4())})
        assert response.status == 200 and response.headers["cache-control"] == "no-store"
        return await response.body()

    async def rebuild(self, saved):
        path = "workload-backups/"+saved
        body = dict(template_name="recovered")
        preview = await self.call(path+"/template-preview", body)
        assert not preview["blockers"] and self.password not in json.dumps(preview)
        op = await self.call(path+"/recover-template", dict(body, confirm_token=preview["confirm_token"]), status=202)
        tid = (await self.poll("backup-operations/"+op["operation_id"]))["result_id"]
        version = (await self.get("project-templates/"+tid+"/versions"))[0]["version"]
        await self.enable(tid, version)
        wid = await self.deploy(211, "rebuilt", tid, version, saved, rebuild=True)
        base = "workloads/"+wid
        assert (await self.get(base+"/restore"))["awaiting_start"]
        ref = await self.call(base+"/actions/start", {}, status=202)
        await self.poll("tasks/"+ref["task_id"])
        assert not (await self.get(base+"/restore")).get("awaiting_start")
        assert await self.sql(211, "rebuilt", "CALL sample.show_items();", True) == ["A","B","C"]
        print("Disaster template, stopped deployment, first start and all three rows verified", tid, flush=True)

    async def vaultwarden(self):
        compose = """services:
  vault:
    image: vaultwarden/server:1.34.3
    environment:
      SIGNUPS_ALLOWED: "false"
    volumes:
      - ./data:/data
    healthcheck:
      test: ["CMD", "/healthcheck.sh"]
      interval: 2s
      timeout: 5s
      retries: 40
"""
        script = """#!/bin/sh
set -eu
python3 - <<'PY'
import os, sqlite3, shutil
from pathlib import Path
out=Path(os.environ["STACKPIER_BACKUP_DIR"])
with sqlite3.connect("file:data/db.sqlite3?mode=ro",uri=True) as src, sqlite3.connect(out/"db.sqlite3") as target:
    src.backup(target)
    assert target.execute("PRAGMA integrity_check").fetchone()[0]=="ok"
for name in ["rsa_key.pem","config.json"]:
    p=Path("data")/name
    if p.exists():
        shutil.copyfile(p,out/name)
shutil.copytree("data/attachments",out/"attachments")
PY
"""
        paths = [dict(path=name, type="file", required=name!="config.json", allow_empty=False)
                 for name in ("db.sqlite3", "rsa_key.pem", "config.json")]
        paths.append(dict(path="attachments", type="directory", required=True, allow_empty=False))
        spec = definition("vaultwarden", "data", paths)
        tid, version = await self.register("vault-fixture", compose, script, spec)
        wid = await self.deploy(211, "vault", tid, version, env={})
        folder = f"{self.folder}/workloads/{self.run}vault/project/data"
        await self.ssh[211].run(f"""set -e; cd {folder}
mkdir -p attachments/synthetic
echo marker > attachments/synthetic/item
python3 - <<'PY'
import sqlite3
with sqlite3.connect('db.sqlite3') as c:
    c.execute("CREATE TABLE sp_test(id integer primary key)")
    c.execute("INSERT INTO sp_test VALUES(4219)")
PY""", check=True)
        backup = await self.export(wid, "disaster")
        await self.deploy(213, "vault", tid, version, backup["backup_id"], env={})
        evidence = []
        for which in (211, 213):
            result = await self.ssh[which].run(f"""set -e; cd {folder}
python3 - <<'PY'
import sqlite3
with sqlite3.connect("file:db.sqlite3?mode=ro",uri=True) as c:
    assert c.execute("PRAGMA integrity_check").fetchone()[0] == 'ok'
    assert c.execute("SELECT id FROM sp_test").fetchone()[0] == 4219
    assert c.execute("SELECT count(*) FROM users").fetchone()[0] == 0
PY
openssl pkey -in rsa_key.pem -check -noout >/dev/null
sha256sum rsa_key.pem attachments/synthetic/item""", check=True)
            evidence.append(result.stdout)
        assert evidence[0] == evidence[1]
        print("Vaultwarden SQLite, attachment and RSA restored with healthy service", backup["backup_id"], flush=True)

    async def siyuan(self):
        compose = """services:
  notes:
    image: b3log/siyuan:v3.1.28
    command: ["--workspace=/siyuan/workspace"]
    environment:
      SIYUAN_ACCESS_AUTH_CODE: ${SIYUAN_ACCESS_AUTH_CODE}
    volumes:
      - ./workspace:/siyuan/workspace
"""
        script = """#!/bin/sh
set -eu
cp -a workspace/. "$STACKPIER_BACKUP_DIR/"
"""
        outputs = [dict(path=name, type="directory", required=name in ("data","conf"), allow_empty=True)
                   for name in ("conf","data","temp","history","repo","corrupted","backup","snapshots")]
        spec = definition("siyuan-workspace", "workspace", outputs)
        spec["methods"][0].update(requires_running=False, container_access=False, max_entries=5000)
        spec["restore_profiles"].append(dict(spec["restore_profiles"][0], id="sync", mode="application_managed"))
        tid, version = await self.register("siyuan-fixture", compose, script, spec)
        access = dict(SIYUAN_ACCESS_AUTH_CODE=secrets.token_hex(16))
        wid = await self.deploy(211, "note", tid, version, env=access)
        folder = f"{self.folder}/workloads/{self.run}note/project/workspace"
        async def ready(which, directory):
            await self.ssh[which].run(f"""cd {directory}
for i in $(seq 60); do if test -s conf/conf.json && test -d data; then exit 0; fi; sleep 1; done; exit 1""", check=True)
        await ready(211,folder)
        ref = await self.call("workloads/"+wid+"/actions/stop", {}, status=202)
        await self.poll("tasks/"+ref["task_id"])
        sample = "data/assets/fixture.txt"
        await self.ssh[211].run(f"cd {folder} && mkdir -p data/assets && echo synthetic >{sample}", check=True)
        top = await self.ssh[211].run(f"ls -A {folder}",check=True)
        print("SiYuan workspace includes", top.stdout.splitlines(), flush=True)
        backup = (await self.export(wid))["backup_id"]
        await self.deploy(213, "note", tid, version, backup, env=access)
        await ready(213,folder)
        await self.ssh[213].run(f"grep -qx synthetic {folder}/{sample}",check=True)
        sync = await self.deploy(213, "sync", tid, version, backup, env=access, profile="sync")
        dest = folder.replace(self.run+"note", self.run+"sync")
        await ready(213,dest)
        await self.ssh[213].run(f"test ! -e {dest}/{sample}",check=True)
        assert (await self.get("workloads/"+sync+"/restore"))["verification"] == "unverified"
        print("SiYuan workspace restored, application-managed mode copied no local data and stayed unverified", flush=True)

    async def resume(self):
        # Only the isolated manager's outbound connection is disrupted.
        import sqlite3
        from contextlib import closing
        compose = """services:
  sample:
    image: busybox:1.37.0
    command: ["sh", "-c", "sleep 3600"]
    volumes:
      - ./data:/data
"""
        script = """#!/bin/sh
set -eu
echo once >> data/count
dd if=/dev/zero of="$STACKPIER_BACKUP_DIR/result.bin" bs=1048576 count=8
sleep 2
"""
        outputs = [dict(path="result.bin", type="file", required=True, allow_empty=False)]
        spec = definition("stable-file", "data", outputs)
        spec["methods"][0]["container_access"] = False
        tid, version = await self.register("resume-fixture", compose, script, spec)
        wid = await self.deploy(213, "resume", tid, version, env={})
        root = f"{self.folder}/workloads/{self.run}resume"
        for n, fault in enumerate(("export", "fetch", "ack", "restart"), 1):
            path = "workloads/"+wid
            data = dict(method_id="full", content_mode="data")
            p = await self.call(path+"/backup-preview", data)
            assert not p["blockers"]
            result = await self.call(path+"/backups", dict(data, confirm_token=p["confirm_token"]), status=202)
            batch = "backup-batches/"+result["batch_id"]
            with closing(sqlite3.connect((self.root/"data/trust.db").as_uri()+"?mode=ro",uri=True)) as db:
                received = 0
                def cut(outgoing, length):
                    nonlocal received
                    if not outgoing:
                        received += length
                    if fault == "fetch":
                        return received > 1024*1024
                    if fault == "ack" and outgoing and received > 8*1024*1024:
                        return bool(db.execute("SELECT 1 FROM workload_backups WHERE batch_id=? AND status='available'",
                                               (result["batch_id"],)).fetchone())
                    return False
                self.relay.interrupt = cut
                if fault in ("export", "restart"):
                    await self.ssh[213].run(f"""set -e; cd {root}
for i in $(seq 1 300); do
  if test -e project/data/count && test "$(wc -l < project/data/count)" = {n}; then exit 0; fi
  sleep .1
done
exit 1""", check=True)
                    if fault == "restart":
                        await self.restart()
                    else:
                        self.relay.disconnect()
                before = await self.poll(batch, "succeeded" if fault=="ack" else "needs_review")
                assert fault == "restart" or not self.relay.online, fault
                self.relay.interrupt = None
                attempt = before["items"][0]["attempts"][0]
                attempt_id = attempt["attempt_id"]
                assert attempt["stage"] == dict(export="dispatched", restart="dispatched", fetch="receiving", ack="indexed")[fault], attempt
                if fault == "restart":
                    original = await self.get("tasks/"+attempt["task_id"])
                    assert original["status"] == "failed" and original["error_code"] == "TASK_INTERRUPTED"
                await self.ssh[213].run(f"""set -e; cd {root}
for i in $(seq 1 100); do test ! -f backup/{attempt_id}/result.json || exit 0; sleep .1; done
exit 1""", check=True)
                self.relay.online = True
                job = await self.call("backup-attempts/"+attempt_id+"/reconcile", {}, status=202)
                assert job["task_id"] != attempt["task_id"]
                await self.poll("tasks/"+job["task_id"])
                for _ in range(50):
                    after = await self.get(batch)
                    if after["status"] == "succeeded":
                        break
                    await asyncio.sleep(.5)
                assert after["status"] == "succeeded", after["status"]
                final = after["items"][0]["attempts"]
                assert len(final) == 1 and final[0]["attempt_id"] == attempt_id and final[0]["stage"]=="acknowledged"
                assert (await self.get("tasks/"+attempt["task_id"]))["status"] == "failed"
                assert db.execute("SELECT count(*) FROM workload_backups WHERE attempt_id=?",(attempt_id,)).fetchone()[0] == 1
                await self.ssh[213].run(f'cd {root} && test ! -e backup && test "$(wc -l <project/data/count)" = {n}',check=True)
                print("Recovered", fault, attempt_id, "one export, one record, acknowledged", flush=True)

    async def restart(self):
        # The stack owns only this disposable process. Keep its SQLite file,
        # backup store and SSH endpoint across the crash.
        await self.manager.aclose()
        self.url = await self.manager.enter_async_context(backend(self.root, self.key, binary=self.binary,
                                                                  backup_destination=True, crash=True))
        self.api = await self.pw.request.new_context(base_url=self.url+"/api/v1/",
                                                   extra_http_headers={"Authorization": "Bearer " + self.key})
        self.manager.push_async_callback(self.api.dispose)

    async def teardown(self):
        self.relay.online = True
        self.relay.interrupt = None
        for which, slug in reversed(self.slugs):
            assert slug.startswith(self.run) and re.fullmatch("[a-z0-9]+", slug)
            # Limit even failure cleanup to this run's compose project and directory.
            dest = f"{self.folder}/workloads/{slug}"
            await self.ssh[which].run(f"""set -e
if test -f {dest}/project/compose.yaml; then
  cd {dest}/project
  docker compose -p stackpier-{slug} -f compose.yaml down -v --remove-orphans
  cd /
fi
test -z "$(docker ps -aq --filter label=com.docker.compose.project=stackpier-{slug})"
if test -d {dest}; then rm -rf --one-file-system -- {dest}; fi""", check=True)
        for conn in self.ssh.values():
            await conn.run(f"if test -d {self.folder}/workloads; then rmdir {self.folder}/workloads; fi; "
                           f"if test -d {self.folder}; then rmdir {self.folder}; fi", check=True)
        print("Cleaned isolated workload directories and containers", flush=True)


async def main():
    if sys.argv[1:] != ["--authorized-vms"]:
        raise SystemExit("Requires explicit authorization for .211 and .213")
    run = "spm7" + secrets.token_hex(5)
    print("Run", run, flush=True)
    with tempfile.TemporaryDirectory() as tmp:
        root, key = Path(tmp), secrets.token_hex(32)
        binary = build(root)
        async with AsyncExitStack() as stack:
            ssh = {}
            auth = dict(username="root", ssh_secret=lifecycle["password"](), auth_type="password")
            for n in (211, 213):
                conn = await stack.enter_async_context(asyncssh.connect(f"192.168.5.{n}", username="root",
                                        password=auth["ssh_secret"], client_keys=[]))
                await conn.run(f"test ! -e /opt/{run} && test ! -L /opt/{run}", check=True)
                ssh[n] = conn
            sudo = await stack.enter_async_context(lifecycle["sudo_login"](ssh[213], run))
            relay = lifecycle["Relay"]("192.168.5.213")
            bridge = await stack.enter_async_context(await asyncio.start_server(relay.connect, "127.0.0.1", 0))
            pw = await stack.enter_async_context(async_playwright())
            manager = await stack.enter_async_context(AsyncExitStack())
            url = await manager.enter_async_context(backend(root, key, binary=binary, backup_destination=True, crash=True))
            api = await pw.request.new_context(base_url=url + "/api/v1/", extra_http_headers={"Authorization":"Bearer " + key})
            manager.push_async_callback(api.dispose)
            exercise = Exercise(root, run, api, ssh)
            exercise.pw, exercise.url, exercise.key = pw, url, key
            exercise.manager, exercise.binary = manager, binary
            exercise.relay = relay
            stack.push_async_callback(exercise.teardown)
            await exercise.add(211, auth)
            await exercise.add(213, sudo, bridge.sockets[0].getsockname()[1])
            selected = os.getenv("M7_ONLY")
            cases = ("mysql","vaultwarden","siyuan","resume")
            if selected and selected not in cases:
                raise ValueError("Unknown M7 case")
            for case in cases:
                if not selected or selected == case:
                    await getattr(exercise, case)()


if __name__ == "__main__":
    asyncio.run(main())
