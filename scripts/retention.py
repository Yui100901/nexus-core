#!/usr/bin/env python3
"""Preview or archive one bounded batch of historical Nexus Core events."""

import argparse
from contextlib import closing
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

import backup

UTC = dt.timezone.utc
MAX_BATCH = 500
VOLUME = "history.nxb"
# Only fields from these fixed schemas may be copied and deleted. A new
# column must first be reviewed and added to the archive format.
FIELDS = {
    "audit_log": "id,created_at,updated_at,deleted_at,created_by,updated_by,resource_type,resource_id,action,operator,data",
    "license_cleanup_preview": "id,operator,expires_at,executed_at,snapshot",
}
CANDIDATES = {
    "audit_log": """
        WHERE created_at < ? AND deleted_at IS NULL
          AND ((resource_type='node' AND action IN ('register','resume_device_session'))
            OR (resource_type='node_capability' AND action='report'))
          AND is_old(created_at) AND is_old(updated_at)
        ORDER BY created_at, id LIMIT ?
    """,
    "license_cleanup_preview": """
        WHERE expires_at < ? AND is_old(expires_at) ORDER BY expires_at, id LIMIT ?
    """,
}


def parse(value):
    # Compare instants, not offset-bearing SQLite strings. A whole-second
    # cutoff makes truncating Go's fractional seconds safe.
    if not isinstance(value, str):
        return None
    match = re.fullmatch(
        r"(\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d)(?:\.\d{1,9})?(Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)", value)
    if not match:
        return None
    try:
        return dt.datetime.fromisoformat(match[1] + match[2].replace("Z", "+00:00"))
    except ValueError:
        return None


def select_batch(db, before, limit):
    def old(value):
        instant = parse(value)
        return instant is not None and instant.year > 1 and instant < before

    db.create_function("is_old", 1, old, deterministic=True)
    # Keep the indexed text scan conservative even for offsets near midnight.
    upper = (before.date() + dt.timedelta(days=2)).isoformat()
    batch = {}
    more = False
    for table, cols in FIELDS.items():
        actual = {r[1] for r in db.execute(f"PRAGMA table_xinfo({table})")}
        backup.require(set(cols.split(",")) == actual, "unrecognized source schema")
        rows = db.execute(f"SELECT {cols} FROM {table} " + CANDIDATES[table], (upper, limit + 1)).fetchall()
        more |= len(rows) > limit
        batch[table] = rows[:limit]
        limit -= len(batch[table])
    return batch, more


def inspect(path):
    with closing(sqlite3.connect(path.absolute().as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        backup.require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "bad history archive")
        row = db.execute("SELECT archive, before_utc, operator FROM history_v1").fetchone()
        batch = {t: db.execute(f"SELECT {cols} FROM {t} ORDER BY rowid").fetchall() for t, cols in FIELDS.items()}
        return row, batch


def archive(dest, key, batch, before, operator):
    dest.mkdir(mode=0o700, exist_ok=True)
    mode = dest.lstat().st_mode
    backup.require(stat.S_ISDIR(mode) and mode & 0o077 == 0, "expected private archive root")
    nonce = os.urandom(16)
    name = dt.datetime.now(UTC).strftime("history-%Y%m%dT%H%M%SZ-") + nonce.hex()
    meta = (name, before, operator)
    with tempfile.TemporaryDirectory(prefix=".partial-", dir=dest) as stage, \
            tempfile.TemporaryDirectory(prefix="nexus-history-") as work:
        plain = Path(work) / "history.db"
        with closing(sqlite3.connect(plain)) as db, db:
            db.execute("CREATE TABLE history_v1(archive, before_utc, operator)")
            db.execute("INSERT INTO history_v1 VALUES(?,?,?)", meta)
            for table, cols in FIELDS.items():
                # No type affinity conversion, so BLOBs are archived verbatim.
                db.execute(f"CREATE TABLE {table}({cols})")
                fields = ",".join("?" for _ in cols.split(","))
                db.executemany(f"INSERT INTO {table} VALUES({fields})", batch[table])
        folder = Path(stage)
        backup.seal(plain, folder / VOLUME, key, nonce, backup.MAX_VOLUME)
        plain.unlink()
        backup.unseal(folder / VOLUME, plain, key, nonce, backup.MAX_VOLUME)
        backup.require(inspect(plain) == (meta, batch), "archive verification failed")
        backup.sync_dir(folder)
        folder.rename(dest / name)
        backup.sync_dir(dest)
    return name


def apply_batch(db, batch, receipt, operator):
    # The only write transaction. Abort the whole batch on any intervening
    # edit, including deletion of expired previews by the application.
    with db:
        db.execute("BEGIN IMMEDIATE")
        start = db.total_changes
        for table, cols in FIELDS.items():
            for row in batch[table]:
                got = db.execute(f"SELECT {cols} FROM {table} WHERE id=?", (row[0],)).fetchone()
                backup.require(got == row, "candidate changed, preview again")
                deleted = db.execute(f"DELETE FROM {table} WHERE id=?", (row[0],))
                backup.require(deleted.rowcount == 1, "deletion rejected")
        now = dt.datetime.now(UTC).isoformat(sep=" ")
        db.execute("""INSERT INTO audit_log
            (created_at,updated_at,created_by,updated_by,resource_type,resource_id,action,operator,data)
            VALUES(?,?,'system','system','maintenance',0,'history_archive',?,?)""",
                   (now, now, operator, json.dumps(receipt)))
        expected = sum(len(rows) for rows in batch.values()) + 1
        backup.require(db.total_changes - start == expected, "unexpected database changes")


def run(a):
    before = parse(a.before)
    backup.require(before and re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", a.before)
                   and before < dt.datetime.now(UTC), "expected a past UTC cutoff in YYYY-MM-DDTHH:MM:SSZ")
    backup.require(1 <= a.limit <= MAX_BATCH, "limit must be 1 to 500")
    backup.require(stat.S_ISREG(a.db.lstat().st_mode), "expected SQLite file")
    if a.apply:
        backup.require(a.key_file and a.dest and a.operator and re.fullmatch(r"[a-zA-Z0-9._-]{1,64}", a.operator),
                       "apply requires --dest, --key-file and --operator")
    mode = "rw" if a.apply else "ro"
    with closing(sqlite3.connect(a.db.absolute().as_uri() + "?mode=" + mode, uri=True, timeout=3)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        db.execute("PRAGMA foreign_keys=ON")
        if a.apply:
            db.execute("PRAGMA synchronous=FULL")
        with db:
            db.execute("BEGIN")
            batch, more = select_batch(db, before, a.limit)
            verifier = db.execute("SELECT verifier FROM license_key_protection WHERE id=1").fetchone()
        receipt = {"before": a.before, "counts": {t: len(rows) for t, rows in batch.items()}, "more": more}
        if a.apply and any(batch.values()):
            key = backup.read_key(a.key_file)
            tag = hmac.digest(key, b"license-key-verifier/v1", "sha256").hex()
            backup.require(verifier and not hmac.compare_digest(tag, verifier[0]), "use a separate archive key")
            receipt["archive"] = archive(a.dest, key, batch, a.before, a.operator)
            apply_batch(db, batch, receipt, a.operator)
        return dict(receipt, applied="archive" in receipt)


def recover(a):
    out = a.out if a.command == "restore" else None
    backup.require(stat.S_ISDIR(a.archive.lstat().st_mode), "expected archive directory")
    if out:
        backup.require(not os.path.lexists(out) and not out.resolve().is_relative_to(a.archive.resolve()),
                       "expected a new isolated directory")
    with tempfile.TemporaryDirectory(prefix=".verify-", dir=out.parent if out else None) as work:
        db = Path(work) / "history.db"
        backup.unseal(a.archive / VOLUME, db, backup.read_key(a.key_file), None, backup.MAX_VOLUME)
        (name, before, _), batch = inspect(db)
        backup.require(name == a.archive.name, "archive identifier mismatch")
        if out:
            out.mkdir(mode=0o700)
            db.rename(out / "history.db")
            backup.sync_dir(out)
            backup.sync_dir(out.parent)
        return {"archive": name, "before": before, "counts": {t: len(rows) for t, rows in batch.items()}}


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    verbs = parser.add_subparsers(dest="command", required=True)
    p = verbs.add_parser("run", allow_abbrev=False)
    p.add_argument("--db", type=Path, required=True)
    p.add_argument("--before", required=True)
    p.add_argument("--limit", type=int, default=200)
    p.add_argument("--apply", action="store_true")
    p.add_argument("--operator")
    p.add_argument("--key-file", type=Path)
    p.add_argument("--dest", type=Path)
    for name in ("verify", "restore"):
        p = verbs.add_parser(name, allow_abbrev=False)
        p.add_argument("--archive", type=Path, required=True)
        p.add_argument("--key-file", type=Path, required=True)
        if name == "restore":
            p.add_argument("--out", type=Path, required=True)
    a = parser.parse_args()
    try:
        result = run(a) if a.command == "run" else recover(a)
    except Exception as exc:
        detail = str(exc) if isinstance(exc, backup.Invalid) else type(exc).__name__
        print(f"history {a.command} failed: {detail}", file=sys.stderr)
        return 1
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
