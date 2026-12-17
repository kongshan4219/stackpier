import base64
import ctypes
import errno
import fcntl
import hashlib
import json
import os
import re
import stat
import sys
from contextlib import contextmanager

PUBLIC_MODES = {
    "fullchain.pem": 0o644,
    "cert.pem": 0o644,
    "chain.pem": 0o644,
    "privkey.pem": 0o600,
}
OWNER_FILE = ".stackpier-cert-owner.json"
LOCK_FILE = ".stackpier-cert-lock"
INTENT_FILE = ".stackpier-cert-intent.json"
HISTORY_FILE = ".stackpier-cert-history.json"
CREATE_LOCK = ".stackpier-cert-create.lock"
SAFE_ID = re.compile(r"^[A-Za-z0-9._-]{1,128}$")
DIR_NAME = re.compile(r"^[a-z0-9_][a-z0-9._-]{0,254}$")

O_NOFOLLOW = getattr(os, "O_NOFOLLOW", 0)
O_DIRECTORY = getattr(os, "O_DIRECTORY", 0)
O_CLOEXEC = getattr(os, "O_CLOEXEC", 0)
RENAME_NOREPLACE = 1


class SyncError(Exception):
    def __init__(self, reason):
        super().__init__(reason)
        self.reason = reason


def emit(obj):
    sys.stdout.write(json.dumps(obj, separators=(",", ":")) + "\n")
    sys.stdout.flush()


def safe_segment(name):
    return isinstance(name, str) and bool(SAFE_ID.fullmatch(name)) and name not in (".", "..")


def fsync_dir(fd):
    os.fsync(fd)


def rename_noreplace(src_dir_fd, src_name, dst_dir_fd, dst_name):
    libc = ctypes.CDLL(None, use_errno=True)
    fn = getattr(libc, "renameat2", None)
    if fn is not None:
        fn.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
        fn.restype = ctypes.c_int
        rc = fn(src_dir_fd, os.fsencode(src_name), dst_dir_fd, os.fsencode(dst_name), RENAME_NOREPLACE)
        if rc == 0:
            return
        err = ctypes.get_errno()
        if err in (errno.EEXIST, errno.ENOTEMPTY):
            raise SyncError("path_conflict")
        if err not in (errno.ENOSYS, errno.EINVAL, errno.EOPNOTSUPP):
            raise OSError(err, os.strerror(err))
    # Plain rename can overwrite another directory after the existence check.
    raise SyncError("path_conflict")


def read_mountpoints():
    mounts = set()
    try:
        with open("/proc/self/mountinfo", "r", encoding="utf-8") as f:
            for line in f:
                parts = line.split(" ")
                if len(parts) > 4:
                    mp = parts[4].replace("\\040", " ").replace("\\011", "\t")
                    mounts.add(os.path.normpath(mp))
    except (OSError, UnicodeError):
        raise SyncError("path_conflict")
    if "/" not in mounts:
        raise SyncError("path_conflict")
    return mounts


def check_no_submount(mounts, target_path):
    norm = os.path.normpath(target_path)
    prefix = norm + "/"
    for mp in mounts:
        if mp in (norm, os.path.dirname(norm), os.path.dirname(os.path.dirname(norm))) or mp.startswith(prefix):
            raise SyncError("path_conflict")


def check_ancestor_stat(st):
    if not stat.S_ISDIR(st.st_mode):
        raise SyncError("path_conflict")
    if st.st_uid != 0:
        raise SyncError("path_conflict")
    mode = stat.S_IMODE(st.st_mode)
    if (mode & 0o022) != 0:
        raise SyncError("path_conflict")


def open_dir_nofollow(parent_fd, name):
    return os.open(name, os.O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC, dir_fd=parent_fd)


def open_walk_dir(abs_path, create_tail=0, tail_mode=0o700):
    if not abs_path.startswith("/") or "\x00" in abs_path:
        raise SyncError("path_conflict")
    parts = [p for p in abs_path.split("/") if p]
    if not parts:
        raise SyncError("path_conflict")
    for p in parts:
        if p in (".", ".."):
            raise SyncError("path_conflict")
    fd = os.open("/", os.O_RDONLY | O_DIRECTORY | O_CLOEXEC)
    try:
        check_ancestor_stat(os.fstat(fd))
        total = len(parts)
        for idx, part in enumerate(parts):
            remaining = total - idx
            try:
                nxt = open_dir_nofollow(fd, part)
            except FileNotFoundError:
                if remaining <= create_tail:
                    mode = tail_mode if remaining == 1 else 0o755
                    try:
                        os.mkdir(part, mode, dir_fd=fd)
                        fsync_dir(fd)
                    except FileExistsError:
                        # Another certificate can create the shared base concurrently.
                        pass
                    nxt = open_dir_nofollow(fd, part)
                else:
                    raise
            except OSError as e:
                if e.errno in (errno.ELOOP, errno.ENOTDIR):
                    raise SyncError("path_conflict")
                raise
            os.close(fd)
            fd = nxt
            st = os.fstat(fd)
            check_ancestor_stat(st)
        return fd
    except Exception:
        os.close(fd)
        raise


def read_regular_file(dir_fd, name, expected_mode, expected_dev, max_bytes=2 * 1024 * 1024):
    try:
        fd = os.open(name, os.O_RDONLY | O_NOFOLLOW | O_CLOEXEC, dir_fd=dir_fd)
    except OSError as e:
        if e.errno == errno.ELOOP:
            raise SyncError("path_conflict")
        raise
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise SyncError("path_conflict")
        if st.st_dev != expected_dev or st.st_uid != 0 or st.st_gid != 0:
            raise SyncError("path_conflict")
        if st.st_nlink != 1:
            raise SyncError("path_conflict")
        if stat.S_IMODE(st.st_mode) != expected_mode:
            raise SyncError("verification_failed")
        if st.st_size > max_bytes:
            raise SyncError("verification_failed")
        chunks = []
        total = 0
        while True:
            buf = os.read(fd, 65536)
            if not buf:
                break
            total += len(buf)
            if total > max_bytes:
                raise SyncError("verification_failed")
            chunks.append(buf)
        return b"".join(chunks)
    finally:
        os.close(fd)


def write_regular_file_excl(dir_fd, name, data, mode):
    fd = os.open(name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | O_NOFOLLOW | O_CLOEXEC, mode, dir_fd=dir_fd)
    try:
        os.fchown(fd, 0, 0)
        os.fchmod(fd, mode)
        view = memoryview(data)
        sent = 0
        while sent < len(view):
            n = os.write(fd, view[sent:])
            if n <= 0:
                raise OSError(errno.EIO, "short write")
            sent += n
        os.fsync(fd)
    finally:
        os.close(fd)


def write_json_atomic(dir_fd, name, obj, op_id):
    tmp = f".tmp-{name}-{op_id}"
    raw = json.dumps(obj, separators=(",", ":"), sort_keys=True).encode("utf-8")
    write_regular_file_excl(dir_fd, tmp, raw, 0o600)
    os.replace(tmp, name, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
    fsync_dir(dir_fd)


def check_owner(dir_fd, expected_dev, req):
    try:
        raw = read_regular_file(dir_fd, OWNER_FILE, 0o600, expected_dev, max_bytes=65536)
    except FileNotFoundError:
        raise SyncError("path_conflict")
    except SyncError:
        raise SyncError("path_conflict")
    try:
        owner = json.loads(raw.decode("utf-8"))
    except Exception:
        raise SyncError("path_conflict")
    if not isinstance(owner, dict):
        raise SyncError("path_conflict")
    for k in ("manager_id", "certificate_id", "server_id", "directory_name", "directory"):
        if owner.get(k) != req.get(k):
            raise SyncError("path_conflict")
    dir_id = owner.get("directory_identity", "")
    if not safe_segment(dir_id):
        raise SyncError("path_conflict")
    want_id = req.get("directory_identity", "")
    if want_id and dir_id != want_id:
        raise SyncError("path_conflict")
    return dir_id


def verify_public_layout(dir_fd, expected_dev):
    for name in PUBLIC_MODES:
        try:
            target = os.readlink(name, dir_fd=dir_fd)
        except OSError:
            raise SyncError("path_conflict")
        if target != f".current/{name}":
            raise SyncError("path_conflict")
    try:
        cur = os.readlink(".current", dir_fd=dir_fd)
    except OSError:
        raise SyncError("path_conflict")
    if not cur.startswith(".versions/"):
        raise SyncError("path_conflict")
    delivery_id = cur[len(".versions/"):]
    if "/" in delivery_id or not safe_segment(delivery_id):
        raise SyncError("path_conflict")
    versions_fd = open_dir_nofollow(dir_fd, ".versions")
    try:
        vst = os.fstat(versions_fd)
        if vst.st_dev != expected_dev or vst.st_uid != 0 or vst.st_gid != 0 or stat.S_IMODE(vst.st_mode) != 0o700:
            raise SyncError("path_conflict")
        gen_fd = open_dir_nofollow(versions_fd, delivery_id)
        try:
            gst = os.fstat(gen_fd)
            if gst.st_dev != expected_dev or gst.st_uid != 0 or gst.st_gid != 0 or stat.S_IMODE(gst.st_mode) != 0o700:
                raise SyncError("path_conflict")
            hashes = {}
            for name, mode in PUBLIC_MODES.items():
                data = read_regular_file(gen_fd, name, mode, expected_dev)
                hashes[name] = hashlib.sha256(data).hexdigest()
            return delivery_id, hashes
        finally:
            os.close(gen_fd)
    finally:
        os.close(versions_fd)


def verify_fresh_from_root(req, original_fd, expected_dev, expected_hashes, expected_id):
    managed_root, directory_name = req["managed_root"], req["directory_name"]
    mounts = read_mountpoints()
    cert_dir_path = os.path.join(managed_root, "cert", directory_name)
    check_no_submount(mounts, cert_dir_path)
    cert_fd = open_walk_dir(os.path.join(managed_root, "cert"), create_tail=0)
    try:
        if os.fstat(cert_fd).st_dev != expected_dev:
            raise SyncError("path_conflict")
        dir_fd = open_dir_nofollow(cert_fd, directory_name)
        try:
            st = os.fstat(dir_fd)
            if st.st_dev != expected_dev or st.st_uid != 0 or st.st_gid != 0 or stat.S_IMODE(st.st_mode) != 0o700:
                raise SyncError("path_conflict")
            if not os.path.samestat(st, os.fstat(original_fd)):
                raise SyncError("path_conflict")
            check_owner(dir_fd, expected_dev, req)
            delivery_id, hashes = verify_public_layout(dir_fd, expected_dev)
            if delivery_id != expected_id or hashes != expected_hashes:
                raise SyncError("verification_failed")
            return delivery_id
        finally:
            os.close(dir_fd)
    finally:
        os.close(cert_fd)


def read_record(fd, dev, name):
    try:
        raw = read_regular_file(fd, name, 0o600, dev, max_bytes=262144)
        obj = json.loads(raw)
        if isinstance(obj, dict):
            return obj
    except FileNotFoundError:
        return {}
    except (ValueError, UnicodeError):
        pass
    raise SyncError("path_conflict")


def history_for(fd, dev, current):
    history = read_record(fd, dev, HISTORY_FILE).get("deliveries")
    if not isinstance(history, list) or not 1 <= len(history) <= 2 or not all(isinstance(g, str) and safe_segment(g) for g in history):
        raise SyncError("path_conflict")
    if history[-1] != current:
        raise SyncError("path_conflict")
    return history


def cleanup_generations(dir_fd, expected_dev, keep, history):
    # No prefix-based deletion. Even a recorded generation may contain foreign data.
    versions_fd = open_dir_nofollow(dir_fd, ".versions")
    try:
        check_private_dir(versions_fd, expected_dev)
        names = set(os.listdir(versions_fd))
        if names - set(history) - keep:
            raise SyncError("path_conflict")
        for gen in names - keep:
            if not safe_segment(gen):
                raise SyncError("path_conflict")
            remove_generation(versions_fd, gen, expected_dev)
        fsync_dir(versions_fd)
    finally:
        os.close(versions_fd)


def remove_generation(parent, name, dev):
    fd = open_dir_nofollow(parent, name)
    try:
        check_private_dir(fd, dev)
        names = os.listdir(fd)
        if set(names) - set(PUBLIC_MODES):
            raise SyncError("path_conflict")
        for item in names:
            read_regular_file(fd, item, PUBLIC_MODES[item], dev)
        for item in names:
            os.unlink(item, dir_fd=fd)
    finally:
        os.close(fd)
    os.rmdir(name, dir_fd=parent)


def check_private_dir(fd, dev):
    st = os.fstat(fd)
    if (st.st_dev, st.st_uid, st.st_gid, stat.S_IMODE(st.st_mode)) != (dev, 0, 0, 0o700):
        raise SyncError("path_conflict")


def acquire_lock(dir_fd, expected_dev, create=True, name=LOCK_FILE):
    flags = os.O_RDWR | O_NOFOLLOW | O_CLOEXEC
    if create:
        flags |= os.O_CREAT
    try:
        fd = os.open(name, flags, 0o600, dir_fd=dir_fd)
    except FileNotFoundError:
        return None
    except OSError as e:
        if e.errno == errno.ELOOP:
            raise SyncError("path_conflict")
        raise
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_dev != expected_dev or st.st_uid != 0 or st.st_nlink != 1:
            raise SyncError("path_conflict")
        if st.st_gid != 0 or stat.S_IMODE(st.st_mode) != 0o600:
            raise SyncError("path_conflict")
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise SyncError("busy")
        return fd
    except Exception:
        os.close(fd)
        raise


@contextmanager
def creation_guard(cert_fd, dev, req, create):
    name = CREATE_LOCK + "-" + hashlib.sha256(req["directory_name"].encode()).hexdigest()
    lock = acquire_lock(cert_fd, dev, create=create, name=name)
    try:
        yield
    finally:
        if lock is not None:
            os.close(lock)


def handle_reconcile(req, mounts):
    base = os.path.join(req["managed_root"], "cert")
    name = req["directory_name"]
    check_no_submount(mounts, os.path.join(base, name))
    try:
        cert_fd = open_walk_dir(base)
    except FileNotFoundError:
        emit({"status": "not_written"})
        return
    try:
        dev = os.fstat(cert_fd).st_dev
        with creation_guard(cert_fd, dev, req, False):
            check_private_dir(cert_fd, dev)
            try:
                fd = open_dir_nofollow(cert_fd, name)
            except FileNotFoundError:
                emit({"status": "not_written"})
                return
            try:
                check_private_dir(fd, dev)
                lock = acquire_lock(fd, dev, create=False)
                try:
                    owner = check_owner(fd, dev, req)
                    delivery, hashes = verify_public_layout(fd, dev)
                    status = "unknown"
                    if delivery == req.get("delivery_id") and hashes == req.get("expected_hashes"):
                        proof = read_record(fd, dev, INTENT_FILE) or read_record(fd, dev, HISTORY_FILE)
                        if (proof.get("operation_id") == req.get("operation_id") and
                                proof.get("delivery_id") == delivery):
                            status = "matched_expected"
                    elif delivery == req.get("previous_delivery_id") and hashes == req.get("previous_hashes"):
                        status = "matched_previous"
                    emit({"status": status, "delivery_id": delivery, "directory_identity": owner})
                finally:
                    if lock is not None:
                        os.close(lock)
            finally:
                os.close(fd)
    finally:
        os.close(cert_fd)


def read_step2():
    line = sys.stdin.readline()
    if not line:
        return None
    obj = json.loads(line)
    if not isinstance(obj, dict):
        raise SyncError("transfer_failed")
    return obj


def decode_and_verify_files(step2, req):
    expected_hashes = req["expected_hashes"]
    if any(step2.get(k) != req[k] for k in ("operation_id", "delivery_id")):
        raise SyncError("transfer_failed")
    raw_files = step2.get("files")
    if not isinstance(raw_files, dict) or set(raw_files.keys()) != set(PUBLIC_MODES.keys()):
        raise SyncError("transfer_failed")
    decoded = {}
    for name in PUBLIC_MODES:
        data = base64.b64decode(raw_files[name].encode("ascii"), validate=True)
        if hashlib.sha256(data).hexdigest() != expected_hashes.get(name):
            raise SyncError("verification_failed")
        decoded[name] = data
    return decoded


def proof(req, deliveries):
    return {"delivery_id": req["delivery_id"], "operation_id": req["operation_id"],
            "deliveries": deliveries}


def authorized(req, owner):
    emit({"status": "ready", "delivery_id": req["delivery_id"], "directory_identity": owner})
    reply = read_step2()
    if reply is None:
        return False
    if any(reply.get(k) != req[k] for k in ("delivery_id", "operation_id")):
        raise SyncError("transfer_failed")
    return reply.get("commit") is True


def check_base(req, cert_fd, name):
    base = os.path.join(req["managed_root"], "cert")
    check_no_submount(read_mountpoints(), os.path.join(base, name))
    fresh = open_walk_dir(base)
    try:
        if not os.path.samestat(os.fstat(fresh), os.fstat(cert_fd)):
            raise SyncError("path_conflict")
        check_private_dir(fresh, os.fstat(cert_fd).st_dev)
    finally:
        os.close(fresh)


def verify_candidate(versions, req, dev):
    check_private_dir(versions, dev)
    fd = open_dir_nofollow(versions, req["delivery_id"])
    try:
        check_private_dir(fd, dev)
        if set(os.listdir(fd)) != set(PUBLIC_MODES):
            raise SyncError("path_conflict")
        for name, mode in PUBLIC_MODES.items():
            data = read_regular_file(fd, name, mode, dev)
            if hashlib.sha256(data).hexdigest() != req["expected_hashes"][name]:
                raise SyncError("verification_failed")
    finally:
        os.close(fd)


def write_candidate(versions, req, dev, files):
    delivery = req["delivery_id"]
    check_private_dir(versions, dev)
    # This exclusive directory is unreachable via .current until authorized.
    os.mkdir(delivery, 0o700, dir_fd=versions)
    fd = open_dir_nofollow(versions, delivery)
    try:
        check_private_dir(fd, dev)
        for name, mode in PUBLIC_MODES.items():
            write_regular_file_excl(fd, name, files[name], mode)
        fsync_dir(fd)
    finally:
        os.close(fd)
    fsync_dir(versions)
    verify_candidate(versions, req, dev)


def remove_first_stage(cert_fd, stage, fd, dev, req):
    check_base(req, cert_fd, stage)
    if not os.path.samestat(os.lstat(stage, dir_fd=cert_fd), os.fstat(fd)):
        raise SyncError("path_conflict")
    links = {name: ".current/" + name for name in PUBLIC_MODES}
    links[".current"] = ".versions/" + req["delivery_id"]
    entries = set(os.listdir(fd))
    if entries - set(links) - {".versions", HISTORY_FILE, OWNER_FILE}:
        raise SyncError("path_conflict")
    for name in entries.intersection(links):
        if os.readlink(name, dir_fd=fd) != links[name]:
            raise SyncError("path_conflict")
    if ".versions" in entries:
        versions = open_dir_nofollow(fd, ".versions")
        try:
            check_private_dir(versions, dev)
            if set(os.listdir(versions)) - {req["delivery_id"]}:
                raise SyncError("path_conflict")
            if req["delivery_id"] in os.listdir(versions):
                remove_generation(versions, req["delivery_id"], dev)
        finally:
            os.close(versions)
        os.rmdir(".versions", dir_fd=fd)
    for name in entries - {".versions"}:
        os.unlink(name, dir_fd=fd)
    os.rmdir(stage, dir_fd=cert_fd)
    fsync_dir(cert_fd)


def handle_first_delivery(cert_fd, dev, req):
    op, delivery, owner = req["operation_id"], req["delivery_id"], req["new_directory_identity"]
    if not safe_segment(owner) or req.get("directory_identity"):
        raise SyncError("path_conflict")
    stage = ".stage-" + op
    if stage in os.listdir(cert_fd):
        raise SyncError("path_conflict")
    emit({"status": "need_upload", "first_delivery": True, "directory_identity": owner})
    step = read_step2()
    if step is None:
        return
    files = decode_and_verify_files(step, req)
    check_base(req, cert_fd, stage)
    os.mkdir(stage, 0o700, dir_fd=cert_fd)
    fd = open_dir_nofollow(cert_fd, stage)
    try:
        check_private_dir(fd, dev)
        req["directory_identity"] = owner
        metadata = {k: req[k] for k in ("manager_id", "certificate_id", "server_id",
                                         "directory_name", "directory", "directory_identity")}
        write_json_atomic(fd, OWNER_FILE, metadata, op)
        os.mkdir(".versions", 0o700, dir_fd=fd)
        versions = open_dir_nofollow(fd, ".versions")
        try:
            write_candidate(versions, req, dev, files)
        finally:
            os.close(versions)
        os.symlink(".versions/" + delivery, ".current", dir_fd=fd)
        for name in PUBLIC_MODES:
            os.symlink(".current/" + name, name, dir_fd=fd)
        write_json_atomic(fd, HISTORY_FILE, proof(req, [delivery]), op)
        fsync_dir(fd)
        if not authorized(req, owner):
            remove_first_stage(cert_fd, stage, fd, dev, req)
            emit({"status": "superseded"})
            return
        check_base(req, cert_fd, stage)
        check_base(req, cert_fd, req["directory_name"])
        if not os.path.samestat(os.lstat(stage, dir_fd=cert_fd), os.fstat(fd)):
            raise SyncError("path_conflict")
        check_private_dir(fd, dev)
        check_owner(fd, dev, req)
        if verify_public_layout(fd, dev) != (delivery, req["expected_hashes"]):
            raise SyncError("verification_failed")
        rename_noreplace(cert_fd, stage, cert_fd, req["directory_name"])
        req["_switched"] = True
        fsync_dir(cert_fd)
        verify_fresh_from_root(req, fd, dev, req["expected_hashes"], delivery)
        emit({"status": "synced", "delivery_id": delivery, "directory_identity": owner})
    except Exception:
        if not req["_switched"] and stage in os.listdir(cert_fd):
            remove_first_stage(cert_fd, stage, fd, dev, req)
        raise
    finally:
        os.close(fd)


def replace_current(fd, delivery, op):
    link = ".current.next-" + op
    os.symlink(".versions/" + delivery, link, dir_fd=fd)
    os.replace(link, ".current", src_dir_fd=fd, dst_dir_fd=fd)


def finish_intent(fd, dev, current, intent):
    # An interrupted cleanup is replayable. Drop proof only after pruning.
    delivery, previous = intent["delivery_id"], intent["previous_delivery_id"]
    op = intent["operation_id"]
    if not all(safe_segment(v) for v in (delivery, previous, op)) or current not in (delivery, previous):
        raise SyncError("path_conflict")
    history = read_record(fd, dev, HISTORY_FILE).get("deliveries")
    if current == delivery and history == [previous, delivery]:
        # The new history reached disk before the interrupted intent unlink.
        history = history_for(fd, dev, delivery)
    else:
        history = history_for(fd, dev, previous)
    keep = [previous, delivery] if current == delivery else history
    cleanup_generations(fd, dev, set(keep), history + [delivery])
    if current == delivery:
        write_json_atomic(fd, HISTORY_FILE, proof(intent, keep), op)
    os.unlink(INTENT_FILE, dir_fd=fd)
    fsync_dir(fd)


def handle_existing_delivery(cert_fd, dev, fd, req):
    op, delivery = req["operation_id"], req["delivery_id"]
    check_private_dir(fd, dev)
    owner = check_owner(fd, dev, req)
    req["directory_identity"] = owner
    previous, hashes = verify_public_layout(fd, dev)
    if set(os.listdir(fd)) - set(PUBLIC_MODES) - {
            LOCK_FILE, HISTORY_FILE, OWNER_FILE, INTENT_FILE, ".versions", ".current"}:
        raise SyncError("path_conflict")
    if INTENT_FILE in os.listdir(fd):
        old = read_record(fd, dev, INTENT_FILE)
        if (not old or old.get("directory_identity") != owner or
                hashes != old.get("expected_hashes" if previous == old.get("delivery_id") else "previous_hashes")):
            raise SyncError("path_conflict")
        finish_intent(fd, dev, previous, old)
    history = history_for(fd, dev, previous)
    versions = open_dir_nofollow(fd, ".versions")
    try:
        check_private_dir(versions, dev)
        if set(os.listdir(versions)) != set(history):
            raise SyncError("path_conflict")
        if hashes == req["expected_hashes"]:
            emit({"status": "unchanged", "delivery_id": previous, "directory_identity": owner})
            return
        if delivery in history:
            raise SyncError("path_conflict")
        emit({"status": "need_upload", "first_delivery": False,
              "previous_delivery_id": previous, "directory_identity": owner})
        step = read_step2()
        if step is None:
            return
        files = decode_and_verify_files(step, req)
        verify_fresh_from_root(req, fd, dev, hashes, previous)
        if set(os.listdir(versions)) != set(history):
            raise SyncError("path_conflict")
        intent = dict(operation_id=op, delivery_id=delivery, previous_delivery_id=previous,
                      expected_hashes=req["expected_hashes"], previous_hashes=hashes, directory_identity=owner)
        write_json_atomic(fd, INTENT_FILE, intent, op)
        write_candidate(versions, req, dev, files)
        if not authorized(req, owner):
            verify_fresh_from_root(req, fd, dev, hashes, previous)
            finish_intent(fd, dev, previous, intent)
            emit({"status": "superseded"})
            return
        verify_fresh_from_root(req, fd, dev, hashes, previous)
        if not os.path.samestat(os.fstat(versions), os.lstat(".versions", dir_fd=fd)):
            raise SyncError("path_conflict")
        verify_candidate(versions, req, dev)
        replace_current(fd, delivery, op)
        req["_switched"] = True
        fsync_dir(fd)
        try:
            verify_fresh_from_root(req, fd, dev, req["expected_hashes"], delivery)
        except (SyncError, OSError):
            check_base(req, cert_fd, req["directory_name"])
            check_owner(fd, dev, req)
            if (not os.path.samestat(os.fstat(fd), os.lstat(req["directory_name"], dir_fd=cert_fd)) or
                    os.readlink(".current", dir_fd=fd) != ".versions/" + delivery):
                raise SyncError("rollback_failed")
            verify_candidate(versions, {"delivery_id": previous, "expected_hashes": hashes}, dev)
            replace_current(fd, previous, op)
            fsync_dir(fd)
            verify_fresh_from_root(req, fd, dev, hashes, previous)
            finish_intent(fd, dev, previous, intent)
            emit({"status": "rolled_back", "reason": "verification_failed",
                  "delivery_id": previous, "directory_identity": owner})
            return
        finish_intent(fd, dev, delivery, intent)
        emit({"status": "synced", "delivery_id": delivery, "directory_identity": owner})
    finally:
        os.close(versions)


def handle_sync(req, mounts):
    base = os.path.join(req["managed_root"], "cert")
    name = req["directory_name"]
    if not all(safe_segment(req[key]) for key in ("operation_id", "delivery_id")):
        raise SyncError("transfer_failed")
    check_no_submount(mounts, os.path.join(base, name))
    cert_fd = open_walk_dir(base, create_tail=2, tail_mode=0o700)
    try:
        dev = os.fstat(cert_fd).st_dev
        check_private_dir(cert_fd, dev)
        with creation_guard(cert_fd, dev, req, True):
            check_base(req, cert_fd, name)
            try:
                fd = open_dir_nofollow(cert_fd, name)
            except FileNotFoundError:
                handle_first_delivery(cert_fd, dev, req)
                return
            try:
                check_private_dir(fd, dev)
                check_owner(fd, dev, req)
                lock = acquire_lock(fd, dev)
                try:
                    handle_existing_delivery(cert_fd, dev, fd, req)
                finally:
                    os.close(lock)
            finally:
                os.close(fd)
    finally:
        os.close(cert_fd)


def main():
    if os.geteuid() != 0:
        emit({"error": "permission_denied"})
        return
    line = sys.stdin.readline()
    if not line:
        emit({"error": "transfer_failed"})
        return
    req = json.loads(line)
    op = req.get("op", "")
    directory_name = req.get("directory_name", "")
    if (not DIR_NAME.fullmatch(directory_name) or directory_name.endswith(".") or
            req.get("directory") != os.path.join(req["managed_root"], "cert", directory_name)):
        emit({"error": "path_conflict"})
        return
    os.umask(0o022)
    req["_switched"] = False
    try:
        mounts = read_mountpoints()
        if op == "reconcile":
            handle_reconcile(req, mounts)
        elif op == "sync":
            handle_sync(req, mounts)
        else:
            raise SyncError("transfer_failed")
    except (SyncError, OSError, ValueError, KeyError, TypeError) as error:
        reason = error.reason if isinstance(error, SyncError) else (
            "permission_denied" if getattr(error, "errno", None) in (errno.EACCES, errno.EPERM) else "transfer_failed")
        if op == "reconcile":
            emit({"error": reason})
        else:
            emit({"error": reason, "status": "needs_review" if req["_switched"] else "failed"})


if __name__ == "__main__":
    main()
