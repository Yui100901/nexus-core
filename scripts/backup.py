#!/usr/bin/env python3
"""Online SQLite backup and isolated restore for a local Nexus Core deployment."""

import argparse
import base64
import datetime as dt
import hmac
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import sys
import tempfile
import time
from contextlib import closing, contextmanager

from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

MAGIC = b"NXB1"
DB_NAME = "nexus-core.db"
HMAC_NAME = "license-hmac.key"
KEY_DIR = "access-keys"
CHUNK = 1024 * 1024
MAX_VOLUME = (1 << 36) - 32  # bytes per GCM message
TAG_SIZE = 16


class Invalid(Exception):
    pass


def require(condition, message):
    if not condition:
        raise Invalid(message)


@contextmanager
def private_reader(path, limit):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as f:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode) and info.st_mode & 0o077 == 0,
                "expected private regular file")
        require(0 < info.st_size <= limit, "invalid file size")
        yield f


def read_key(path):
    with private_reader(path, 32) as f:
        key = f.read(33)
    require(len(key) == 32, "expected 32 byte key")
    return key


def flush(f):
    f.flush()
    os.fsync(f.fileno())


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def copy_ciphertext(src, dst, size, ctx):
    while size:
        block = src.read(min(size, CHUNK))
        require(block, "incomplete volume")
        dst.write(ctx.update(block))
        size -= len(block)
    dst.write(ctx.finalize())


def seal(src, volume, key, generation, limit):
    # Independent nonce per volume. AAD binds its version, snapshot and role.
    nonce = os.urandom(12)
    header = MAGIC + generation + nonce
    ctx = Cipher(algorithms.AES(key), modes.GCM(nonce)).encryptor()
    ctx.authenticate_additional_data(header + volume.name.encode("ascii"))
    with private_reader(src, limit) as f, volume.open("xb") as g:
        g.write(header)
        copy_ciphertext(f, g, os.fstat(f.fileno()).st_size, ctx)
        g.write(ctx.tag)
        flush(g)


def unseal(volume, target, key, generation, limit):
    # The target is inside a new private staging directory. No reader may use
    # these bytes (including SQLite) until finalize has verified the GCM tag.
    with private_reader(volume, limit + 32 + TAG_SIZE) as f:
        header = f.read(32)
        size = os.fstat(f.fileno()).st_size - 32 - TAG_SIZE
        require(size > 0 and header[:4] == MAGIC, "invalid volume header")
        if generation is not None:
            require(header[4:20] == generation, "volumes belong to different snapshots")
        f.seek(-TAG_SIZE, os.SEEK_END)
        tag = f.read(TAG_SIZE)
        f.seek(32)
        ctx = Cipher(algorithms.AES(key), modes.GCM(header[20:], tag)).decryptor()
        ctx.authenticate_additional_data(header + volume.name.encode("ascii"))
        with target.open("xb") as g:
            copy_ciphertext(f, g, size, ctx)
            flush(g)
    return header[4:20]


def snapshot(db, target, timeout):
    require(stat.S_ISREG(db.lstat().st_mode), "expected SQLite file")
    deadline = time.monotonic() + timeout

    def progress(*_):
        if time.monotonic() > deadline:
            raise Invalid("SQLite snapshot timeout")

    with closing(sqlite3.connect(db.absolute().as_uri() + "?mode=ro", uri=True)) as src, \
            closing(sqlite3.connect(target)) as dst:
        src.backup(dst, pages=256, progress=progress)


def inspect_db(path):
    # The SQLite backup/restore handle is closed before reading this isolated copy.
    with closing(sqlite3.connect(path.absolute().as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "SQLite integrity check failed")
        require(db.execute("PRAGMA foreign_key_check").fetchone() is None, "invalid foreign key")
        count = db.execute("SELECT count(*) FROM license").fetchone()[0]
        rows = db.execute("SELECT verifier FROM license_key_protection WHERE id=1").fetchall()
        require(len(rows) == 1, "missing HMAC verifier")
        apps = db.execute("SELECT app_key, signing_key, encryption_key FROM access_application ORDER BY app_key").fetchall()
        for name, sign, enc in apps:
            require(re.fullmatch("[0-9a-f]{32}", name) and sign != enc, "invalid application profile")
        return count, rows[0][0], apps


def check_application(path, sign, enc):
    with private_reader(path, 4096) as f:
        pair = json.loads(f.read(4097))
    require(isinstance(pair, list) and len(pair) == 2, "invalid application key file")
    for private, expected in zip(pair, (sign, enc)):
        key = serialization.load_der_private_key(base64.b64decode(private, validate=True), password=None)
        require(isinstance(key, ec.EllipticCurvePrivateKey) and isinstance(key.curve, ec.SECP256R1),
                "expected P-256 application key")
        public = key.public_key().public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
        require(base64.urlsafe_b64encode(public).rstrip(b"=") == expected.encode("ascii"),
                "application private key does not match snapshot")


def extract(folder, data, key):
    data.mkdir(mode=0o700)
    keys = data / KEY_DIR
    keys.mkdir(mode=0o700)
    generation = unseal(folder / "database.nxb", data / DB_NAME, key, None, MAX_VOLUME)
    count, verifier, apps = inspect_db(data / DB_NAME)
    unseal(folder / "hmac.nxb", data / HMAC_NAME, key, generation, 32)
    secret = read_key(data / HMAC_NAME)
    require(not hmac.compare_digest(key, secret), "use a separate backup key")
    require(hmac.compare_digest(hmac.digest(secret, b"license-key-verifier/v1", "sha256").hex(), verifier),
            "License HMAC key does not match snapshot")
    for i, (name, sign, enc) in enumerate(apps):
        path = keys / (name + ".key")
        unseal(folder / f"app-{i}.nxb", path, key, generation, 4096)
        check_application(path, sign, enc)
    require(len(list(folder.iterdir())) == len(apps) + 2, "unexpected volume")
    sync_dir(keys)
    sync_dir(data)
    return {"licenses": count, "applications": len(apps)}


def create(a, key):
    require(not hmac.compare_digest(key, read_key(a.hmac_file)), "use a separate backup key")
    a.dest.mkdir(mode=0o700, exist_ok=True)
    mode = a.dest.lstat().st_mode
    require(stat.S_ISDIR(mode) and mode & 0o077 == 0, "expected private destination directory")
    generation = os.urandom(16)
    name = dt.datetime.now(dt.timezone.utc).strftime("%Y%m%dT%H%M%SZ-") + generation.hex()
    with tempfile.TemporaryDirectory(prefix=".partial-", dir=a.dest) as stage, \
            tempfile.TemporaryDirectory(prefix="nexus-snapshot-") as work:
        folder = Path(stage)
        db = Path(work) / DB_NAME
        snapshot(a.db, db, a.timeout)
        _, _, apps = inspect_db(db)
        seal(db, folder / "database.nxb", key, generation, MAX_VOLUME)
        db.unlink()
        seal(a.hmac_file, folder / "hmac.nxb", key, generation, 32)
        for i, (app, _, _) in enumerate(apps):
            seal(a.access_dir / (app + ".key"), folder / f"app-{i}.nxb", key, generation, 4096)
        # Validate the actual encrypted volumes, not only the input files.
        result = extract(folder, Path(work) / "verified", key)
        sync_dir(folder)
        folder.rename(a.dest / name)
        sync_dir(a.dest)
        return dict(result, snapshot=name)


def recover(a, key):
    require(stat.S_ISDIR(a.snapshot.lstat().st_mode), "expected snapshot directory")
    out = a.out if a.command == "restore" else None
    if out:
        require(not os.path.lexists(out), "restore target already exists")
        require(not out.resolve().is_relative_to(a.snapshot.resolve()), "target inside snapshot")
    with tempfile.TemporaryDirectory(prefix=".nexus-verify-", dir=out.parent if out else None) as work:
        data = Path(work) / "data"
        result = extract(a.snapshot, data, key)
        if out:
            out.mkdir(mode=0o700)  # exclusive, even after a concurrent restore
            data.rename(out / "data")
            sync_dir(out)
            sync_dir(out.parent)
        return result


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    for verb in ("create", "verify", "restore"):
        p = sub.add_parser(verb)
        options = ["key-file"]
        if verb == "create":
            options += ["db", "hmac-file", "access-dir", "dest"]
            p.add_argument("--timeout", type=int, default=300, help="SQLite snapshot deadline in seconds")
        else:
            options += ["snapshot"]
            if verb == "restore":
                options += ["out"]
        for opt in options:
            p.add_argument("--" + opt, type=Path, required=True)
    a = parser.parse_args()
    try:
        key = read_key(a.key_file)
        result = (create if a.command == "create" else recover)(a, key)
    except Exception as exc:
        # Library errors can contain secret file paths or data. Only report
        # our own fixed messages and the external error class.
        detail = str(exc) if isinstance(exc, Invalid) else type(exc).__name__
        print(f"backup {a.command} failed: {detail}", file=sys.stderr)
        return 1
    print(json.dumps(dict(result, status="ok")))
    return 0


if __name__ == "__main__":
    sys.exit(main())
