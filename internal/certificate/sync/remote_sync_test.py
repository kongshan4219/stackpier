"""Standalone Linux verification tests for remote_sync.py (AT-38, AR-16, SEC-12).

Run as root on an isolated Linux filesystem (never on production hosts):
    # Set TMPDIR to an isolated root-owned directory with trusted ancestors.
    python3 -B internal/certificate/sync/remote_sync_test.py
"""

import base64
import hashlib
import json
import os
import stat
import subprocess
import sys
import tempfile

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "remote_sync.py")


def sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def make_files(tag: str) -> tuple[dict[str, bytes], dict[str, str]]:
    files = {
        "cert.pem": f"-----BEGIN CERTIFICATE-----\nCERT-{tag}\n-----END CERTIFICATE-----\n".encode(),
        "chain.pem": f"-----BEGIN CERTIFICATE-----\nCHAIN-{tag}\n-----END CERTIFICATE-----\n".encode(),
        "fullchain.pem": f"-----BEGIN CERTIFICATE-----\nCERT-{tag}\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nCHAIN-{tag}\n-----END CERTIFICATE-----\n".encode(),
        "privkey.pem": f"-----BEGIN PRIVATE KEY-----\nKEY-{tag}\n-----END PRIVATE KEY-----\n".encode(),
    }
    return files, {k: sha256(v) for k, v in files.items()}


def run_agent(step1: dict, step2: dict | None = None) -> list[dict]:
    proc = subprocess.Popen(
        [sys.executable, "-I", SCRIPT],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    assert proc.stdin and proc.stdout
    proc.stdin.write(json.dumps(step1) + "\n")
    proc.stdin.flush()
    replies = []
    line1 = proc.stdout.readline()
    if line1:
        replies.append(json.loads(line1))
    if replies and replies[0].get("status") == "need_upload":
        if step2 is not None:
            proc.stdin.write(json.dumps(step2) + "\n")
            proc.stdin.flush()
            line2 = proc.stdout.readline()
            if line2:
                reply = json.loads(line2)
                if reply.get("status") == "ready":
                    assert reply["delivery_id"] == step1["delivery_id"]
                    proc.stdin.write(json.dumps(dict(operation_id=step1["operation_id"],
                                                     delivery_id=step1["delivery_id"], commit=True)) + "\n")
                    proc.stdin.flush()
                    reply = json.loads(proc.stdout.readline())
                replies.append(reply)
    proc.stdin.close()
    rc = proc.wait(timeout=15)
    assert rc == 0, f"agent exited {rc}: stderr={proc.stderr.read() if proc.stderr else ''}"
    return replies


def encode_step2(op_id: str, delivery_id: str, files: dict[str, bytes]) -> dict:
    return {
        "operation_id": op_id,
        "delivery_id": delivery_id,
        "files": {k: base64.b64encode(v).decode("ascii") for k, v in files.items()},
    }


def cancel_candidate(req, files, expected_current):
    """Pause after durable upload, check read-only exclusion, then revoke commit."""
    with subprocess.Popen([sys.executable, "-I", SCRIPT], stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, text=True) as proc:
        assert proc.stdin and proc.stdout

        def exchange(message):
            proc.stdin.write(json.dumps(message) + "\n")
            proc.stdin.flush()
            return json.loads(proc.stdout.readline())

        try:
            assert exchange(req)["status"] == "need_upload"
            op, delivery = req["operation_id"], req["delivery_id"]
            assert exchange(encode_step2(op, delivery, files))["status"] == "ready"
            assert run_agent(dict(req, op="reconcile")) == [{"error": "busy"}]
            path = req["directory"]
            if expected_current is None:
                assert not os.path.lexists(path)
            else:
                assert os.readlink(os.path.join(path, ".current")) == ".versions/" + expected_current
            assert exchange(dict(operation_id=op, delivery_id=delivery, commit=False))["status"] == "superseded"
            assert proc.wait(timeout=10) == 0
        finally:
            if proc.poll() is None:
                proc.kill()


def fault_child(fault):
    """Run the real agent, injecting only the selected syscall or lost reply."""
    import errno
    import importlib.util
    import signal

    spec = importlib.util.spec_from_file_location("remote_sync", SCRIPT)
    agent = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(agent)
    write, verify, switch, emit = (agent.write_regular_file_excl, agent.verify_fresh_from_root,
                                  agent.replace_current, agent.emit)

    def write_file(fd, name, data, mode):
        if fault == "space" and name == "privkey.pem":
            raise OSError(errno.ENOSPC, "test")
        write(fd, name, data, mode)

    def readback(req, fd, dev, hashes, delivery):
        if req["_switched"] and delivery == "new" and fault in ("readback", "rollback"):
            raise OSError(errno.EIO, "test")
        verify(req, fd, dev, hashes, delivery)

    def replace(fd, delivery, op):
        if fault == "rollback" and delivery == "old":
            raise OSError(errno.EIO, "test")
        switch(fd, delivery, op)

    def reply(obj):
        if fault == "receipt" and obj.get("status") == "synced":
            os.kill(os.getpid(), signal.SIGKILL)
        emit(obj)

    agent.write_regular_file_excl = write_file
    agent.verify_fresh_from_root = readback
    agent.replace_current = replace
    agent.emit = reply
    agent.main()


def interruptions(base, existing):
    """Check full public file sets after each interruption in a fresh directory."""
    import signal
    from pathlib import Path

    first, old = make_files("old")
    second, new = make_files("new")
    for fault in ("upload", "ready", "digest", "space", "readback", "receipt", "rollback"):
        if fault == "rollback" and not existing:
            continue
        root = base["managed_root"] + "-" + fault + ("-update" if existing else "-first")
        path = Path(root, "cert", base["directory_name"])
        req = dict(base, managed_root=root, directory=str(path), operation_id="first",
                   delivery_id="old", expected_hashes=old)
        if existing:
            assert run_agent(req, encode_step2("first", "old", first))[-1]["status"] == "synced"
            req.update(directory_identity=base["new_directory_identity"],
                       previous_delivery_id="old", previous_hashes=old)
        req.update(operation_id="second", delivery_id="new", expected_hashes=new)
        upload = json.dumps(encode_step2("second", "new", first if fault == "digest" else second))
        body = json.dumps(req) + "\n"
        body += upload[:len(upload)//2] if fault == "upload" else upload + "\n"
        if fault not in ("upload", "ready"):
            body += json.dumps(dict(operation_id="second", delivery_id="new", commit=True)) + "\n"
        run = subprocess.run([sys.executable, "-I", "-B", __file__, "--fault", fault], input=body,
                             capture_output=True, text=True, timeout=10)
        assert run.returncode == (-signal.SIGKILL if fault == "receipt" else 0), (fault, run.stderr)
        replies = [json.loads(line) for line in run.stdout.splitlines()]
        assert replies[0]["status"] == "need_upload"
        expected = dict(upload="failed", ready="superseded", digest="failed", space="failed",
                        receipt="ready", readback="rolled_back" if existing else "needs_review",
                        rollback="needs_review")
        assert replies[-1]["status"] == expected[fault], (fault, replies)
        if fault == "digest":
            assert replies[-1]["error"] == "verification_failed"
        switched = fault in ("receipt", "rollback") or (fault == "readback" and not existing)
        status = "matched_expected" if switched else "matched_previous" if existing else "not_written"
        assert run_agent(dict(req, op="reconcile"))[0]["status"] == status, fault
        if existing or switched:
            assert os.readlink(path / ".current") == (".versions/new" if switched else ".versions/old")
            assert {f: (path / f).read_bytes() for f in first} == (second if switched else first)
        else:
            assert not os.path.lexists(path)
    print("interruptions passed", "update" if existing else "first")


def main() -> None:
    if os.name != "posix" or os.geteuid() != 0:
        print("SKIP: remote_sync_test.py requires Linux root", file=sys.stderr)
        return

    with tempfile.TemporaryDirectory(prefix="spm9-test-", dir=os.environ.get("TMPDIR", "/root")) as tmp:
        os.chmod(tmp, 0o755)
        managed_root = os.path.join(tmp, "stackpier")
        sentinel = os.path.join(tmp, "sentinel.txt")
        with open(sentinel, "w", encoding="utf-8") as f:
            f.write("untouched")

        f1, h1 = make_files("v1")
        f2, h2 = make_files("v2")
        f3, h3 = make_files("v3")
        base_req = {
            "op": "sync",
            "manager_id": "mgr-1",
            "certificate_id": "cert-1",
            "server_id": "srv-1",
            "managed_root": managed_root,
            "directory_name": "example.com",
            "directory": os.path.join(managed_root, "cert", "example.com"),
            "directory_identity": "",
            "new_directory_identity": "dir-id-1",
            "operation_id": "op-1",
            "delivery_id": "del-1",
            "expected_hashes": h1,
        }

        interruptions(base_req, False)
        interruptions(base_req, True)
        cancel_candidate(base_req, f1, None)
        assert not os.path.lexists(base_req["directory"])

        # 1. First delivery creates exact layout and permissions.
        reps = run_agent(base_req, encode_step2("op-1", "del-1", f1))
        assert len(reps) == 2 and reps[1]["status"] == "synced", reps
        cert_dir = os.path.join(managed_root, "cert", "example.com")
        assert stat.S_IMODE(os.lstat(os.path.join(managed_root, "cert")).st_mode) == 0o700
        assert stat.S_IMODE(os.lstat(cert_dir).st_mode) == 0o700
        assert os.readlink(os.path.join(cert_dir, "privkey.pem")) == ".current/privkey.pem"
        assert stat.S_IMODE(os.stat(os.path.join(cert_dir, "privkey.pem")).st_mode) == 0o600
        assert stat.S_IMODE(os.stat(os.path.join(cert_dir, "fullchain.pem")).st_mode) == 0o644

        # 2. Same version re-sync returns unchanged with zero upload (single reply!).
        req_same = dict(base_req, directory_identity="dir-id-1", operation_id="op-2", delivery_id="del-2")
        reps_same = run_agent(req_same)
        assert len(reps_same) == 1 and reps_same[0]["status"] == "unchanged", reps_same

        # 3. Update to v2 then v3 retains current (del-3) and previous (del-2), prunes del-1.
        req_v2 = dict(base_req, directory_identity="dir-id-1", operation_id="op-3", delivery_id="del-2", expected_hashes=h2)
        cancel_candidate(req_v2, f2, "del-1")
        assert os.listdir(os.path.join(cert_dir, ".versions")) == ["del-1"]
        reps_v2 = run_agent(req_v2, encode_step2("op-3", "del-2", f2))
        assert len(reps_v2) == 2 and reps_v2[1]["status"] == "synced", reps_v2

        req_v3 = dict(base_req, directory_identity="dir-id-1", operation_id="op-4", delivery_id="del-3", expected_hashes=h3)
        reps_v3 = run_agent(req_v3, encode_step2("op-4", "del-3", f3))
        assert len(reps_v3) == 2 and reps_v3[1]["status"] == "synced", reps_v3
        gens = sorted(os.listdir(os.path.join(cert_dir, ".versions")))
        assert gens == ["del-2", "del-3"], gens

        # 4. Different certificate_id with same directory_name is refused (path_conflict).
        req_other_cert = dict(base_req, certificate_id="cert-other", directory_identity="", operation_id="op-5", delivery_id="del-5")
        reps_other = run_agent(req_other_cert)
        assert reps_other[0].get("error") == "path_conflict", reps_other

        # 5. Read-only reconcile confirms v3 (matched_expected) and never modifies files.
        rec_req = dict(base_req, op="reconcile", operation_id="op-4", delivery_id="del-3", directory_identity="dir-id-1", expected_hashes=h3, previous_hashes=h2)
        reps_rec = run_agent(rec_req)
        assert reps_rec[0]["status"] == "matched_expected", reps_rec

        assert run_agent(dict(rec_req, operation_id="different"))[0]["status"] == "unknown"
        foreign = os.path.join(cert_dir, ".versions", ".stage-foreign")
        os.mkdir(foreign, 0o700)
        try:
            assert run_agent(req_v2)[0].get("error") == "path_conflict"
            assert os.path.isdir(foreign)
        finally:
            os.rmdir(foreign)

        # A changed ancestor must be refused before requesting key material.
        alias = os.path.join(tmp, "alias")
        os.symlink(managed_root, alias)
        redirected = dict(req_v2, managed_root=alias, directory=os.path.join(alias, "cert", "example.com"))
        assert run_agent(redirected)[0].get("error") == "path_conflict"
        if os.environ.get("M9_TEST_BIND") == "1":
            os.mkdir(os.path.join(tmp, "foreign"), 0o700)
            # Never create a mount in the calling namespace.
            run = subprocess.run(
                ["unshare", "--mount", "--propagation", "private", "sh", "-ec",
                 'mount --bind "$1" "$2" && exec "$3" -I "$4"', "sh",
                 os.path.join(tmp, "foreign"), cert_dir, sys.executable, SCRIPT],
                input=json.dumps(req_v2) + "\n", text=True, capture_output=True, check=True, timeout=10)
            assert json.loads(run.stdout).get("error") == "path_conflict"
            assert run_agent(rec_req)[0]["status"] == "matched_expected"
            print("isolated bind mount rejected")

        # 6. Tampered permission is detected (not falsely unchanged!).
        os.chmod(os.path.join(cert_dir, ".versions", "del-3", "privkey.pem"), 0o644)
        reps_tamper = run_agent(dict(base_req, directory_identity="dir-id-1", operation_id="op-6", delivery_id="del-6", expected_hashes=h3))
        assert reps_tamper[0].get("error") == "verification_failed", reps_tamper

        with open(sentinel, "r", encoding="utf-8") as f:
            assert f.read() == "untouched"

    print("remote_sync_test.py PASSED")


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--fault":
        fault_child(sys.argv[2])
    else:
        main()
