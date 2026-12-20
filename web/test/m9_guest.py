"""Guest-only helpers for live-certificate-sync.py. All files live under its unique scratch root."""

from pathlib import Path
import json
import os
import runpy
import select
import socket
import sqlite3
import subprocess
import sys
import threading
import time

BASE = Path(__file__).resolve().parent


def target(user):
    # This mount is only visible to this loopback test sshd and its children.
    if not __debug__ or os.readlink("/proc/self/ns/mnt") == os.readlink("/proc/1/ns/mnt"):
        raise RuntimeError("private mount namespace and assertions required")
    assert user in ("root", "kongshan")
    if user != "root":
        policy = BASE / "sudoers"
        policy.write_text(
            f"Defaults !use_pty\n{user} ALL=(root) NOPASSWD: /usr/bin/id -u, /bin/sh -c *, /usr/bin/sh -c *\n"
        )
        policy.chmod(0o440)
        subprocess.run(["visudo", "-qcf", policy], check=True)
        subprocess.run(["mount", "--bind", policy, "/etc/sudoers"], check=True)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    conf = BASE / "sshd_config"
    conf.write_text(f"""ListenAddress 127.0.0.1
Port {port}
HostKey {BASE}/host
PidFile {BASE}/listener.pid
AuthorizedKeysFile {BASE}/login.pub
AuthenticationMethods publickey
PermitRootLogin prohibit-password
AllowUsers {user}
DisableForwarding yes
PermitTTY no
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitUserRC no
Subsystem sftp internal-sftp
ForceCommand /usr/bin/python3 -I {BASE}/m9_guest.py command
""")
    proc = subprocess.Popen(["/usr/sbin/sshd", "-D", "-e", "-f", conf], stderr=subprocess.DEVNULL)
    try:
        for _ in range(100):
            if proc.poll() is not None:
                raise RuntimeError("test sshd exited")
            if (BASE / "listener.pid").exists():
                print(port, flush=True)
                break
            time.sleep(0.05)
        select.select([sys.stdin], [], [], 900)
    finally:
        proc.terminate()
        proc.wait(timeout=10)


def command():
    # Accept only Go cert-sync POSIX/sudo commands and the SFTP subsystem.
    cmd = os.environ.get("SSH_ORIGINAL_COMMAND", "")
    if cmd == "internal-sftp":
        for srv in ("/usr/lib/openssh/sftp-server", "/usr/libexec/sftp-server"):
            if os.path.exists(srv):
                os.execl(srv, "sftp-server")
        sys.exit(127)
    allowed_prefixes = (
        "LC_ALL=C id -u",
        "LC_ALL=C sudo -n id -u",
        "LC_ALL=C sh -c ",
        "LC_ALL=C sudo -n -- sh -c ",
    )
    if not cmd.startswith(allowed_prefixes) or "python" in cmd.lower():
        sys.exit(126)
    if not (BASE / "drop-receipt").exists() or ("mv -T --" not in cmd and "mv -Tf --" not in cmd):
        os.execl("/bin/sh", "sh", "-c", cmd)
    proc = subprocess.Popen(["/bin/sh", "-c", cmd], stdout=subprocess.PIPE)
    proc.communicate(timeout=10)
    sys.exit(75)


def relay(name, conn):
    with conn, socket.socket(socket.AF_UNIX) as peer:
        route = "A" if (BASE / (name + ".wrong-key")).exists() else name
        peer.connect(str(BASE / (route + ".sock")))
        while not (BASE / (name + ".offline")).exists():
            for src in select.select([peer, conn], [], [], 0.1)[0]:
                chunk = src.recv(65536)
                if not chunk:
                    return
                (peer if src is conn else conn).sendall(chunk)


def listen(name, port):
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", port))
        listener.listen()
        while True:
            conn, _ = listener.accept()
            threading.Thread(target=relay, args=(name, conn), daemon=True).start()


if __name__ == "__main__":
    if sys.argv[1] == "target":
        target(sys.argv[2])
    elif sys.argv[1] == "command":
        command()
    elif sys.argv[1] == "manager":
        sys.path.insert(0, str(BASE))
        m8 = runpy.run_path(str(BASE / "loopback-certificates.py"))
        m8["isolate"]()
        for name, port in (("A", 2221), ("B", 2222)):
            threading.Thread(target=listen, args=(name, port), daemon=True).start()
        import certificate_fixture as fixture

        regular_sign = fixture.sign

        def sign(csr, issuer, domains=(), fmt="PEM"):
            if fmt != "DER" or Path("serial").exists():
                return regular_sign(csr, issuer, domains, fmt)
            # Issue one already in its renewal window without touching the guest clock.
            for _ in range(300):
                if Path("release").exists():
                    break
                time.sleep(0.1)
            else:
                raise TimeoutError("waiting for target selection")
            Path("serial").touch()
            Path("leaf.ext").write_text(
                """basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName="""
                + ",".join("DNS:" + d for d in domains)
                + "\n"
            )
            start = time.strftime("%Y%m%d%H%M%SZ", time.gmtime(time.time() - 4 * 86400))
            end = time.strftime("%Y%m%d%H%M%SZ", time.gmtime(time.time() + 86400))
            return fixture.run(
                "openssl",
                "x509",
                "-req",
                "-inform",
                fmt,
                "-CA",
                issuer + ".crt",
                "-CAkey",
                issuer + ".key",
                "-set_serial",
                "1000",
                "-extfile",
                "leaf.ext",
                "-not_before",
                start,
                "-not_after",
                end,
                data=csr,
            )

        fixture.sign = sign
        manager = m8["Manager"](BASE / "stackpier")
        try:
            manager.start()
            manager.browser(int(os.environ["M8_fd"]))
        finally:
            manager.stop()
        assert manager.state.finalized == len(manager.state.orders) == 5
        assert list(manager.state.records) == ["external"]
        print(manager.state.stats(), flush=True)
        db = Path("app/data/stackpier.db")
        with sqlite3.connect(db.absolute().as_uri() + "?mode=ro", uri=True) as con:
            tables = con.execute(
                "SELECT name FROM sqlite_schema WHERE type='table' AND (name LIKE 'certificate_sync_%' OR name='tasks')"
            ).fetchall()
            assert len(tables) == 6, tables
            for (name,) in tables:
                for row in con.execute('SELECT * FROM "' + name.replace('"', '""') + '"'):
                    manager.clean(repr(row).encode())
            counts = dict(
                con.execute("SELECT trigger, count(*) FROM certificate_sync_tasks GROUP BY trigger")
            )
            assert not con.execute(
                "SELECT 1 FROM tasks WHERE workload_id IS NOT NULL OR action != 'certificate_sync'"
            ).fetchone()
            print("task counts", counts, flush=True)
            assert counts == dict(manual=4, publish=14, retry=3, reconcile=1), counts
        con.close()
    elif sys.argv[1] == "site":
        os.umask(0o077)
        import tempfile

        with tempfile.TemporaryDirectory(dir=BASE, prefix="cert-") as work, socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            fd = listener.fileno()
            env = dict(
                os.environ,
                M8_net=os.readlink("/proc/self/ns/net"),
                M8_mnt=os.readlink("/proc/self/ns/mnt"),
                M8_fd=str(fd),
            )
            sys.exit(
                subprocess.call(
                    [
                        "unshare",
                        "--net",
                        "--mount",
                        "--propagation",
                        "private",
                        sys.executable,
                        "-B",
                        str(BASE / "m9_guest.py"),
                        "manager",
                    ],
                    cwd=work,
                    env=env,
                    pass_fds=(fd,),
                )
            )
