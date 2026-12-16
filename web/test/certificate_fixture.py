"""Isolated M8 protocol fixtures for the packaged Linux binary. No production hooks."""
import base64
import datetime as dt
import hashlib
import http.server
import json
from pathlib import Path
import secrets
import socket
import socketserver
import ssl
import struct
import subprocess
import threading
import uuid
from urllib.parse import parse_qs, urlsplit


CA = "https://acme-v02.api.letsencrypt.org"
NS = "ns1.example.org"
ZONE = {"a" * 32: "example.com", "b" * 32: "example.net"}


def run(*args, data=None):
    return subprocess.run(args, input=data, check=True, capture_output=True).stdout


def encode(b):
    return base64.urlsafe_b64encode(b).decode().rstrip("=")


def decode(s):
    return base64.urlsafe_b64decode(s + "==")


def keypair(name, root=False):
    args = ["openssl", "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
            "-nodes", "-keyout", name + ".key", "-subj", "/CN=M8 " + name]
    if root:
        args += ["-x509", "-days", "10", "-addext", "basicConstraints=critical,CA:TRUE"]
    return run(*args)


def sign(csr, issuer, domains=(), fmt="PEM"):
    ext = "basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\n"
    if domains:
        ext = ("basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n"
               "extendedKeyUsage=serverAuth\nsubjectAltName=" + ",".join("DNS:" + d for d in domains) + "\n")
    # A separate extension file for each request allows concurrent finalizations.
    path = Path("ext-" + uuid.uuid4().hex)
    path.write_text(ext)
    try:
        return run("openssl", "x509", "-req", "-inform", fmt, "-CA", issuer + ".crt",
                   "-CAkey", issuer + ".key", "-set_serial", "0x" + secrets.token_hex(16),
                   "-extfile", str(path), "-days", "8", data=csr)
    finally:
        path.unlink()


def prepare():
    for root in ("public", "local"):
        Path(root + ".crt").write_bytes(keypair(root, True))
    intermediate = sign(keypair("issuer"), "public")
    Path("issuer.crt").write_bytes(intermediate)
    Path("transport.crt").write_bytes(sign(keypair("transport"), "local",
                                           ["api.cloudflare.com", urlsplit(CA).hostname]))
    for name in ("legacy", "new", "private"):
        ca = "local" if name == "private" else "issuer"
        leaf = sign(keypair(name), ca, ["legacy.example.com"])
        Path(name + ".pem").write_bytes(leaf + (intermediate if ca == "issuer" else Path("local.crt").read_bytes()))


def dns_name(name):
    return b"".join(bytes([len(part)]) + part.encode() for part in name.split(".")) + b"\0"


class DNS(socketserver.BaseRequestHandler):
    def handle(self):
        packet, conn = self.request
        pos, labels = 12, []
        while packet[pos]:
            length = packet[pos]
            labels.append(packet[pos + 1:pos + length + 1].decode())
            pos += length + 1
        qtype, = struct.unpack("!H", packet[pos+1:pos+3])
        name = ".".join(labels).lower()
        answers = []
        if qtype == 2 and name in ZONE.values():
            answers.append(dns_name(NS))
        elif qtype == 1 and name == NS:
            answers.append(socket.inet_aton("127.0.0.1"))
        elif qtype == 16:
            with self.server.state.lock:
                for rec in self.server.state.records.values():
                    if name == rec["name"]:
                        txt = rec["content"].strip('"').encode()
                        answers.append(bytes([len(txt)]) + txt)
        hdr = packet[:2] + struct.pack("!HHHHH", 0x8580, 1, len(answers), 0, 0)
        rr = b"".join(struct.pack("!HHHIH", 0xc00c, qtype, 1, 1, len(v)) + v for v in answers)
        conn.sendto(hdr + packet[12:pos+5] + rr, self.client_address)


class Providers:
    def __init__(self):
        self.lock = threading.RLock()
        self.tokens = {secrets.token_hex(20): z for z in ZONE}
        self.records = {"external": dict(id="external", name="_acme-challenge.example.com",
                                         type="TXT", content='"external-owner"', comment="unrelated")}
        self.orders = {}
        self.thumb = None
        self.created = self.deleted = self.finalized = self.shared = 0
        self.seen = []
        self.errors = []
        self.pause = None
        self.written = threading.Event()
        self.release = threading.Event()

    def start(self):
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain("transport.crt", "transport.key")
        web = http.server.ThreadingHTTPServer(("127.0.0.1", 443), Provider)
        web.socket = tls.wrap_socket(web.socket, server_side=True)
        for server in (web, socketserver.UDPServer(("127.0.0.1", 53), DNS)):
            server.state = self
            threading.Thread(target=server.serve_forever, daemon=True).start()

    def stats(self):
        return dict(orders=len(self.orders), finalized=self.finalized, created=self.created,
                    deleted=self.deleted, shared=self.shared, remaining=len(self.records), errors=self.errors)


class Provider(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, obj, code=200, location=None):
        state = self.server.state
        if (state.pause and self.command == state.pause[0] and state.pause[1] in self.path
                and state.created >= state.pause[2]):
            # The provider committed the operation. Withhold the response until
            # the caller has terminated the original StackPier process.
            state.pause = None
            state.written.set()
            assert state.release.wait(30)
        cert = isinstance(obj, bytes)
        data = obj if cert else json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/pem-certificate-chain" if cert else "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Replay-Nonce", secrets.token_hex(16))
        if location:
            self.send_header("Location", CA + location)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def do_GET(self):
        state = self.server.state
        url = urlsplit(self.path)
        raw = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        with state.lock:
            state.seen.append((self.command, url.path))
            try:
                if url.path.startswith("/client/v4/"):
                    self.cloudflare(state, url, json.loads(raw or b"{}"))
                else:
                    self.acme(state, url.path, json.loads(raw or b"{}"))
            except (BrokenPipeError, ConnectionResetError, ssl.SSLEOFError):
                return
            except Exception as exc:
                state.errors.append([self.command, url.path, type(exc).__name__])
                self.reply({"error": "unexpected provider request"}, 400)
            finally:
                Path("stats.json.tmp").write_text(json.dumps(state.stats()))
                Path("stats.json.tmp").replace("stats.json")

    do_POST = do_HEAD = do_DELETE = do_GET

    def cloudflare(self, state, url, obj):
        zone = state.tokens.get(self.headers.get("Authorization", "").removeprefix("Bearer "))
        if not zone:
            return self.reply(dict(success=False, errors=[dict(code=10000, message="invalid")]), 403)
        p = url.path.removeprefix("/client/v4/").strip("/").split("/")
        if p == ["user", "tokens", "verify"]:
            result = dict(id=zone, status="active")
        elif p == ["zones"]:
            result = [dict(id=zone, name=ZONE[zone], name_servers=[NS], status="active")]
        else:
            assert p[:3] == ["zones", zone, "dns_records"]
            if len(p) == 4:
                if p[3] not in state.records:
                    return self.reply(dict(success=False, errors=[dict(code=81044, message="missing")]), 404)
                result = state.records[p[3]]
                if self.command == "DELETE":
                    assert p[3] != "external"
                    if Path("deny-cleanup").exists():
                        return self.reply(dict(success=False, errors=[dict(code=10000, message="denied")]), 403)
                    state.records.pop(p[3])
                    state.deleted += 1
            elif self.command == "POST":
                assert obj["type"] == "TXT" and obj["name"].endswith("." + ZONE[zone])
                assert obj["comment"]
                result = dict(obj, id=uuid.uuid4().hex)
                state.records[result["id"]] = result
                state.created += 1
            else:
                name = parse_qs(url.query)["name.exact"][0]
                result = [r for r in state.records.values() if r["name"] == name]
        payload = dict(success=True, result=result, errors=[], messages=[])
        if isinstance(result, list):
            payload["result_info"] = dict(page=1, total_pages=1, count=len(result), per_page=100)
        self.reply(payload)

    def acme(self, state, path, body):
        if path == "/directory":
            return self.reply(dict(newNonce=CA + "/nonce", newAccount=CA + "/account",
                                   newOrder=CA + "/new-order", meta=dict(termsOfService=CA + "/tos")))
        if path == "/nonce":
            return self.reply({})
        hdr = json.loads(decode(body["protected"]))
        assert hdr["url"] == CA + path and hdr["nonce"]
        obj = json.loads(decode(body["payload"]) or b"{}")
        if path in ("/account", "/acct/1"):
            if path == "/account":
                if obj.get("onlyReturnExisting") and state.thumb is None:
                    return self.reply({"type": "urn:ietf:params:acme:error:accountDoesNotExist"}, 400)
                encoded = json.dumps(hdr["jwk"], sort_keys=True, separators=(",", ":")).encode()
                state.thumb = encode(hashlib.sha256(encoded).digest())
            return self.reply(dict(status="valid", contact=obj.get("contact", [])),
                              201 if path == "/account" and not obj.get("onlyReturnExisting") else 200, "/acct/1")
        if path == "/new-order":
            key = str(len(state.orders) + 1)
            domains = [item["value"] for item in obj["identifiers"]]
            assert all(d.removeprefix("*.").split(".")[-2:] in (["example", "com"], ["example", "net"])
                       for d in domains)
            expiry = (dt.datetime.now(dt.timezone.utc) + dt.timedelta(days=1)).strftime("%Y-%m-%dT%H:%M:%SZ")
            order = dict(status="pending", expires=expiry, identifiers=obj["identifiers"],
                         authorizations=[f"{CA}/auth/{key}/{i}" for i in range(len(domains))],
                         finalize=f"{CA}/finalize/{key}")
            state.orders[key] = dict(order=order, domains=domains, complete=set(),
                                     tokens=[secrets.token_urlsafe(24) for _ in domains])
            return self.reply(order, 201, "/order/" + key)
        _, action, key, *args = path.split("/")
        entry = state.orders[key]
        order, domains = entry["order"], entry["domains"]
        if action == "order":
            return self.reply(order, location="/order/" + key)
        if action == "cert":
            return self.reply(entry["chain"])
        if action == "finalize":
            assert order["status"] == "ready"
            entry["chain"] = sign(decode(obj["csr"]), "issuer", domains, "DER") + Path("issuer.crt").read_bytes()
            state.finalized += 1
            order.update(status="valid", certificate=CA + "/cert/" + key)
            return self.reply(order, location="/order/" + key)
        i = int(args[0])
        name = domains[i].removeprefix("*.")
        if action == "challenge":
            # Independently compute the expected values from the account JWK.
            wanted = {encode(hashlib.sha256((entry["tokens"][j] + "." + state.thumb).encode()).digest())
                      for j, d in enumerate(domains) if d.removeprefix("*.") == name and j not in entry["complete"]}
            found = {r["content"].strip('"') for r in state.records.values()
                     if r["name"] == "_acme-challenge." + name}
            assert wanted <= found
            if len(wanted) > 1:
                state.shared += 1
            entry["complete"].add(i)
            if len(entry["complete"]) == len(domains):
                order["status"] = "ready"
        status = "valid" if i in entry["complete"] else "pending"
        challenge = dict(type="dns-01", token=entry["tokens"][i], status=status, url=f"{CA}/challenge/{key}/{i}")
        if action == "challenge":
            return self.reply(challenge)
        assert action == "auth"
        return self.reply(dict(status=status, identifier=dict(type="dns", value=name),
                               wildcard=domains[i].startswith("*."), challenges=[challenge], expires=order["expires"]))
