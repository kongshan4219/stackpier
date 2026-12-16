"""Black-box certificate tests. Run under Debian as root with an isolated scratch directory."""
import argparse
import hashlib
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import secrets
import select
import shutil
import socket
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import uuid

from certificate_fixture import Providers, ZONE, prepare, run

ADDRESS = ("127.0.0.1", 18408)
APP = Path("app")


def isolate():
    # Call unshare ourselves. Never install a root, change host DNS or reach an external service.
    for ns in ("net", "mnt"):
        path = "/proc/self/ns/" + ns
        if os.readlink(path) in (os.environ["M8_" + ns], os.readlink("/proc/1/ns/" + ns)):
            raise RuntimeError("missing private namespace")
    if [link["ifname"] for link in json.loads(run("ip", "-j", "link"))] != ["lo"]:
        raise RuntimeError("network namespace must contain only loopback")
    run("ip", "link", "set", "lo", "up")
    prepare()
    Path("resolver").write_text("nameserver 127.0.0.1\noptions attempts:1 timeout:1\n")
    Path("hosts").write_text("127.0.0.1 localhost api.cloudflare.com acme-v02.api.letsencrypt.org ns1.example.org\n")
    Path("mozilla").mkdir(mode=0o755)
    shutil.copyfile("public.crt", "mozilla/fixture.crt")
    Path("roots").write_text("mozilla/fixture.crt\n")
    APP.mkdir(mode=0o700)
    shutil.copyfile("local.crt", APP / "local.crt")
    for src, dst in (("resolver", "/etc/resolv.conf"), ("hosts", "/etc/hosts"),
                     ("mozilla", "/usr/share/ca-certificates/mozilla"), ("roots", "/etc/ca-certificates.conf"),
                     ("app", "/tmp")):
        if src != "app":
            os.chmod(src, 0o755 if src == "mozilla" else 0o644)
        run("mount", "--bind", str(Path(src).absolute()), dst)
    os.chmod("mozilla/fixture.crt", 0o644)
    os.chmod(APP / "local.crt", 0o644)


def bridge(left):
    with left, socket.create_connection(ADDRESS) as right:
        while True:
            readable, _, _ = select.select([left, right], [], [], 60)
            if not readable:
                return
            for conn in readable:
                buf = conn.recv(65536)
                if not buf:
                    return
                (right if conn is left else left).sendall(buf)


class Manager:
    def __init__(self, binary):
        self.state = Providers()
        self.state.start()
        self.password = secrets.token_hex(32)
        self.sensitive = [self.password.encode(), b"PRIVATE KEY", *(t.encode() for t in self.state.tokens)]
        self.proc = None
        shutil.copyfile(binary, APP / "stackpier")
        os.chmod(APP / "stackpier", 0o755)
        config = dict(listen_addr="%s:%s" % ADDRESS, master_key=self.password, data_dir="./data",
                      db_path="./data/stackpier.db", workload_backup_dir="/tmp/business")
        (APP / "config.json").write_text(json.dumps(config))
        os.chmod(APP / "config.json", 0o600)
        for path in (APP, APP / "config.json"):
            os.chown(path, 65534, 65534)

    def start(self):
        with open("output", "ab") as out:
            self.proc = subprocess.Popen(["/tmp/stackpier"], cwd="/tmp", user=65534, group=65534,
                                         extra_groups=[], stdout=out, stderr=out, umask=0o077,
                                         env=dict(PATH="/usr/bin:/bin", SSL_CERT_FILE="/tmp/local.crt",
                                                  SSL_CERT_DIR="/tmp/empty", HOME="/tmp"))
        for _ in range(150):
            if self.proc.poll() is not None:
                raise RuntimeError("manager exited at startup")
            try:
                self.api("health", auth=False)
                return
            except OSError:
                time.sleep(0.1)
        raise RuntimeError("manager health timeout")

    def stop(self, kill=False):
        if self.proc and self.proc.poll() is None:
            (self.proc.kill if kill else self.proc.terminate)()
            code = self.proc.wait(timeout=15)
            assert code == (-9 if kill else 0), code
        self.clean(Path("output").read_bytes())

    def clean(self, data):
        if any(s in data for s in self.sensitive):
            raise AssertionError("sensitive material exposed")

    def api(self, path, body=None, code=200, *, method=None, auth=True, key=None, raw=False):
        verb = method or ("GET" if body is None else "POST")
        headers = {"Content-Type": "application/json"}
        if auth:
            headers["Authorization"] = "Bearer " + self.password
        if verb != "GET" and not path.endswith("/preview"):
            headers["Idempotency-Key"] = key or str(uuid.uuid4())
        conn = HTTPConnection(*ADDRESS, timeout=30)
        try:
            conn.request(verb, "/api/v1/" + path, json.dumps(body) if body is not None else None, headers)
            reply = conn.getresponse()
            data = reply.read()
            self.clean(data)
            if reply.status != code:
                err = json.loads(data).get("error", {}) if data.startswith(b"{") else {}
                raise AssertionError((verb, path, code, reply.status, err.get("code"), err.get("details")))
            if code != 200 and code != 201 and code != 202:
                return
            if path != "health":
                assert "no-store" in reply.getheader("Cache-Control", ""), path
            if raw:
                assert reply.getheader("Content-Type").startswith("application/x-pem-file")
                return data
            return json.loads(data)["data"]
        finally:
            conn.close()

    def preview(self, path, body):
        before = self.state.stats()
        obj = self.api(path + "/preview", body)
        assert self.state.stats() == before and not obj["blockers"], obj["blockers"]
        return dict(body, confirm_token=obj["confirm_token"])

    def wait(self, run_id, allowed=("succeeded",)):
        for _ in range(450):
            item = self.api("certificate-runs/" + run_id)
            if item["status"] not in ("pending", "running"):
                print(item["action"], run_id[:8], item["status"], item["stage"], item["reason"], flush=True)
                assert item["status"] in allowed
                return item
            time.sleep(0.1)
        raise AssertionError(("timed out", run_id, item["stage"]))

    def submit(self, path, body, **kwargs):
        key = str(uuid.uuid4())
        receipt = self.api(path, body, 202, key=key)
        trace = self.api("certificate-requests/" + key)
        assert trace["run_id"] == receipt["run_id"] and trace["status"] == 202
        assert self.api(path, body, 202, key=key) == receipt
        return receipt["resource_id"], self.wait(receipt["run_id"], **kwargs)

    def verify_files(self, path):
        cert = self.api(path)
        directory = APP / "data/cert" / cert["directory_name"]
        assert cert["paths"]["directory"] == "/tmp/data/cert/" + directory.name
        assert set(os.listdir(directory)) == {"cert.pem", "chain.pem", "fullchain.pem", "privkey.pem"}
        for f in [directory, *directory.iterdir()]:
            mode = 0o700 if f.is_dir() else (0o600 if f.name == "privkey.pem" else 0o644)
            assert f.stat().st_mode & 0o777 == mode
            assert f.stat().st_uid == f.stat().st_gid == 65534 and not f.is_symlink()
        leaf = directory / "cert.pem"
        key = directory / "privkey.pem"
        assert run("openssl", "x509", "-in", leaf, "-noout", "-pubkey") == run("openssl", "pkey", "-in", key, "-pubout")
        chain = (directory / "fullchain.pem").read_bytes()
        assert chain == leaf.read_bytes() + (directory / "chain.pem").read_bytes()
        fingerprint = hashlib.sha256(ssl.PEM_cert_to_DER_cert(leaf.read_text())).hexdigest()
        version = cert["current_version"]
        assert version["fingerprint_sha256"].replace(":", "").lower() == fingerprint
        assert self.api(path + "/versions/" + version["id"] + "/fullchain", raw=True) == chain
        print("published", directory.name, version["number"], fingerprint[:16],
              "inode", directory.stat().st_ino, "until", version["not_after"], flush=True)
        return cert, directory

    def boundaries(self, path, cert, directory, candidate):
        key = directory / "privkey.pem"
        test = ["test", "-r", cert["paths"]["private_key"]]
        for user, expected in ((65534, 0), (65533, 1)):
            assert subprocess.run(test, user=user, group=user, extra_groups=[]).returncode == expected
        current = cert["current_version_id"]
        self.api(path + "/versions/" + current + "/fullchain", code=401, auth=False)
        self.api(path + "/versions/" + current + "/private-key", code=404)
        content = {p.name: hashlib.sha256(p.read_bytes()).digest() for p in directory.iterdir()}
        body = dict(candidate, revision=cert["revision"])
        original = self.preview(path + "/import", body)

        def blocked():
            result = self.api(path + "/import/preview", body)
            assert result["blockers"] and not result.get("confirm_token")
            self.api(path + "/import", original, 409)

        os.link(key, APP / "other-key")
        try:
            blocked()
        finally:
            (APP / "other-key").unlink()
        # A bind mount of the *same* contents and device must still be rejected.
        target = Path(cert["paths"]["directory"])
        assert target.parent == Path("/tmp/data/cert") and target.samefile(directory)
        run("mount", "--bind", target, target)
        try:
            blocked()
        finally:
            run("umount", target)
        assert self.api(path)["current_version_id"] == current
        assert content == {p.name: hashlib.sha256(p.read_bytes()).digest() for p in directory.iterdir()}
        assert not self.state.orders
        print("access checks and hard-link / bind-mount rejection passed", flush=True)

    def crash(self, path, method, endpoint):
        state = self.state
        before = self.api(path)
        count = len(state.orders)
        payload = self.preview(path + "/renew", dict(revision=before["revision"]))
        state.written.clear()
        state.release.clear()
        # Wait for all three writes before losing one receipt. An interruption
        # with a missing record in another zone must instead require review.
        remaining = 3 if endpoint == "/dns_records" else 0
        state.pause = (method, endpoint, state.created + remaining)
        try:
            item = self.api(path + "/renew", payload, 202)
            assert state.written.wait(30), endpoint
            self.stop(kill=True)
        finally:
            state.release.set()
        self.start()
        run_id = item["run_id"]
        if endpoint == "/new-order":
            run_item = self.wait(run_id, allowed=("needs_review",))
            assert not run_item["retryable_stages"]
            assert self.api(path)["current_version_id"] == before["current_version_id"]
            self.stop(kill=True)
            self.start()
            assert self.api("certificate-runs/" + run_id)["status"] == "needs_review"
        else:
            self.wait(run_id)
            assert self.verify_files(path)[0]["current_version_id"] != before["current_version_id"]
            assert list(state.records) == ["external"] and state.finalized == count + 1
        assert len(state.orders) == count + 1
        print("SIGKILL after", method, endpoint, "no duplicate order", flush=True)


    def browser(self, fd):
        with socket.socket(fileno=fd) as listener:
            listener.settimeout(1)
            config = dict(port=listener.getsockname()[1], master=self.password, tokens=list(self.state.tokens),
                          pem=Path("legacy.pem").read_text(), key=Path("legacy.key").read_text())
            Path("site.json").write_text(json.dumps(config))
            print("M8 browser site ready", Path.cwd(), flush=True)
            end = time.monotonic() + 1800
            while time.monotonic() < end and not Path("close").exists():
                try:
                    client, _ = listener.accept()
                    threading.Thread(target=bridge, args=(client,), daemon=True).start()
                except TimeoutError:
                    pass
            assert not self.state.errors

    def exercise(self):
        for endpoint in ("certificates", "certificate-settings", "certificate-runs", "certificate-accounts",
                         "cloudflare/credentials", "certificate-requests/" + str(uuid.uuid4())):
            self.api(endpoint, code=401, auth=False)
        assert not self.api("certificates") and self.api("certificate-settings")["publish_supported"]
        self.api("certificate-accounts/terms?environment=staging", code=400)
        def pair(label):
            return dict(fullchain_pem=Path(label + ".pem").read_text(), private_key_pem=Path(label + ".key").read_text())

        for invalid in (pair("private"), dict(pair("legacy"), private_key_pem=pair("new")["private_key_pem"])):
            self.api("certificates/import/preview", dict(invalid, name="invalid"), 422)
        body = self.preview("certificates/import", dict(pair("legacy"), name="legacy"))
        assert not self.api("certificates") and not self.state.seen
        identity, _ = self.submit("certificates/import", body)
        legacy = "certificates/" + identity
        before, path = self.verify_files(legacy)
        old = before["current_version_id"]
        assert (path / "fullchain.pem").read_text() == pair("legacy")["fullchain_pem"]
        self.boundaries(legacy, before, path, pair("new"))
        # Deliberately have a reader straddle a publication. Preserve the original
        # service copy until a second read and a key check both agree.
        copied = (path / "fullchain.pem").read_bytes()
        old_handle = os.open(path, os.O_DIRECTORY)
        try:
            body = self.preview(legacy + "/import", dict(pair("new"), revision=before["revision"]))
            self.submit(legacy + "/import", body)
            after, path = self.verify_files(legacy)
            new_key = run("openssl", "pkey", "-in", path / "privkey.pem", "-pubout")
            assert run("openssl", "x509", "-noout", "-pubkey", data=copied) != new_key
            assert copied != (path / "fullchain.pem").read_bytes()
            assert os.fstat(old_handle).st_ino != path.stat().st_ino
        finally:
            os.close(old_handle)
        self.stop(kill=True)
        self.start()
        assert self.verify_files(legacy)[0]["current_version_id"] == after["current_version_id"]
        self.submit(legacy + "/restore", self.preview(legacy + "/restore", dict(revision=after["revision"], version_id=old)))
        restored, _ = self.verify_files(legacy)
        assert not restored["auto_renew"] and copied == (path / "fullchain.pem").read_bytes()
        assert not self.state.seen
        credentials = []
        for token, zone in self.state.tokens.items():
            credential = self.api("cloudflare/credentials", dict(name=ZONE[zone], api_token=token), 201)
            cp = "cloudflare/credentials/" + credential["id"]
            self.api(cp + "/verify", dict(revision=credential["revision"]))
            assert self.api(cp + "/zones")[0]["id"] == zone
            credentials.append(credential["id"])
        terms = self.api("certificate-accounts/terms?environment=production")
        account, _ = self.submit("certificate-accounts", dict(terms, name="test", email="m8@example.org"))
        config = dict(account_id=account, default_credential_id=credentials[0], key_algorithm="ec_p256",
                      auto_renew=True, renew_before_days=20)
        # The simulated old issuer stops before enabling management. Copy and
        # upload timers are independent of both certificate renewal mechanisms.
        old_issuer = [True]
        timers = {"upload": 0, "other": 0}
        def tick(enabled):
            assert not (old_issuer[0] and enabled)
            for name in timers:
                timers[name] += 1
        tick(restored["auto_renew"])
        old_issuer[0] = False
        def change(fields):
            body = dict(fields, revision=self.api(legacy)["revision"])
            self.api(legacy + "/configure", self.preview(legacy + "/configure", body))
            tick(self.api(legacy)["auto_renew"])
        change(config)
        assert self.api(legacy)["auto_renew"] and not self.state.orders
        change(dict(auto_renew=False))
        old_issuer[0] = True
        tick(self.api(legacy)["auto_renew"])
        assert timers == {"upload": 4, "other": 4} and copied == (path / "fullchain.pem").read_bytes()
        print("transition: original fingerprint and independent timers preserved")
        bind = dict(zone_id=list(ZONE)[1], credential_id=credentials[1])
        request = dict(config, name="multi", primary_domain="example.com", additional_domains=["*.example.com", "api.example.net"],
                       dns_bindings=[bind], key_algorithm="rsa_2048")
        body = self.preview("certificates", request)
        assert not self.state.orders
        identity, _ = self.submit("certificates", body)
        multi = "certificates/" + identity
        first, directory = self.verify_files(multi)
        assert first["current_version"]["key_algorithm"] == "rsa_2048"
        assert self.state.shared and self.state.created == self.state.deleted == 3
        assert list(self.state.records) == ["external"]
        cp = "cloudflare/credentials/" + credentials[0]
        for protected in (cp, "certificate-accounts/" + account):
            revision = self.api(protected)["revision"]
            self.api(protected + "?revision=" + str(revision), code=409, method="DELETE")
        stale = self.preview(multi + "/renew", dict(revision=first["revision"]))
        rotation = dict(api_token=list(self.state.tokens)[1], revision=self.api(cp)["revision"])
        self.api(cp, rotation, 502, method="PATCH")
        assert self.api(cp)["revision"] == rotation["revision"]
        token = secrets.token_hex(20)
        self.state.tokens[token] = next(iter(ZONE))
        self.sensitive.append(token.encode())
        self.api(cp, dict(rotation, api_token=token), method="PATCH")
        del self.state.tokens[next(iter(self.state.tokens))]
        self.api(multi + "/renew", stale, 409)
        assert len(self.state.orders) == 1 and self.api(multi)["current_version_id"] == first["current_version_id"]
        print("credential scope, rotation and stale confirmation checks passed", flush=True)
        self.api(multi + "/versions/" + old, code=404)
        self.api(multi + "/versions/" + old + "/fullchain", code=404)
        old_key = run("openssl", "pkey", "-in", directory / "privkey.pem", "-pubout")
        Path("deny-cleanup").touch()
        _, failed = self.submit(multi + "/renew", self.preview(multi + "/renew", dict(revision=first["revision"])),
                                allowed=("succeeded", "failed"))
        current, directory = self.verify_files(multi)
        assert current["current_version_id"] != first["current_version_id"]
        assert run("openssl", "pkey", "-in", directory / "privkey.pem", "-pubout") != old_key
        assert self.api(multi + "/delete/preview", dict(revision=current["revision"]))["blockers"]
        Path("deny-cleanup").unlink()
        stage, = failed["retryable_stages"]
        self.submit("certificate-runs/" + failed["id"] + "/retry", dict(revision=failed["revision"], stage=stage))
        assert len(self.state.orders) == self.state.finalized == 2 and list(self.state.records) == ["external"]
        for method, endpoint in (("POST", "/dns_records"), ("POST", "/challenge/"), ("POST", "/finalize/"),
                                 ("POST", "/cert/"), ("DELETE", "/dns_records/")):
            self.crash(multi, method, endpoint)
        versions = self.api(multi + "/versions")
        assert all("recent" in v["protected_reasons"] for v in versions[:3])
        revision = dict(revision=self.api(multi)["revision"])
        delete_version = multi + "/versions/" + versions[-1]["id"] + "/delete"
        self.submit(delete_version, self.preview(delete_version, revision))
        self.api(multi + "/versions/" + versions[-1]["id"], code=404)
        body = self.preview(multi + "/delete", dict(revision=self.api(multi)["revision"]))
        self.api(multi + "/delete", dict(body, confirm_directory_name="wrong"), 409)
        self.submit(multi + "/delete", dict(body, confirm_directory_name=current["directory_name"]))
        assert not directory.exists() and path.is_dir() and self.api("certificate-accounts/" + account)
        self.api(multi, code=404)
        old_issuer[0] = False
        self.crash(legacy, "POST", "/new-order")
        assert self.api(legacy)["auto_renew"] is False
        # system_settings already mirrors the login key. Include that key in
        # the scan of M8 rows, and check all DB/WAL bytes for provider secrets.
        db = APP / "data/stackpier.db"
        with sqlite3.connect(db.absolute().as_uri() + "?mode=ro", uri=True) as con:
            tables = con.execute("SELECT name FROM sqlite_schema WHERE type='table' "
                                 "AND (name LIKE 'certificate%' OR name='cloudflare_credentials')").fetchall()
            assert len(tables) >= 10
            for (table,) in tables:
                for row in con.execute('SELECT * FROM "' + table.replace('"', '""') + '"'):
                    self.clean(repr(row).encode())
        con.close()
        for f in db.parent.glob("stackpier.db*"):
            raw = f.read_bytes()
            assert not any(secret in raw for secret in self.sensitive[1:])
        assert not self.state.errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--browser", action="store_true")
    opts = parser.parse_args()
    if not __debug__ or os.geteuid() != 0:
        raise SystemExit("requires root and assertions in a disposable Linux test environment")
    os.umask(0o077)
    if os.environ.get("M8_child") != "1":
        with tempfile.TemporaryDirectory(dir=Path.cwd(), prefix="cert-") as work, socket.socket() as listener:
            env = dict(os.environ, M8_child="1", M8_net=os.readlink("/proc/self/ns/net"),
                       M8_mnt=os.readlink("/proc/self/ns/mnt"))
            cmd = ["unshare", "--net", "--mount", "--propagation", "private", sys.executable, "-B",
                   str(Path(__file__).resolve()), str(opts.binary.resolve())]
            if opts.browser:
                listener.bind(("127.0.0.1", 0))
                listener.listen()
                env["M8_fd"] = str(listener.fileno())
                cmd.append("--browser")
            return subprocess.call(cmd, cwd=work, env=env, pass_fds=(listener.fileno(),) if opts.browser else ())
    isolate()
    manager = Manager(opts.binary)
    try:
        manager.start()
        if opts.browser:
            manager.browser(int(os.environ["M8_fd"]))
        else:
            manager.exercise()
    except Exception:
        print("recent fixture paths", manager.state.seen[-10:])
        raise
    finally:
        manager.stop()
        print("providers", manager.state.stats())
    if not opts.browser:
        print("M8 certificate acceptance passed")


if __name__ == "__main__":
    sys.exit(main())
