"""Isolated history-policy tests against the actual service's SQLite schema."""

import argparse
from contextlib import closing
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import unittest

import backup_test
import retention

BEFORE = "2020-01-01T00:00:00Z"
OLD = "2020-01-01 07:59:59.999999999+08:00"
EQUAL = "2019-12-31 16:00:00-08:00"
AFTER = "2020-01-01 08:00:00.000000001+08:00"
CLI = Path(__file__).with_name("retention.py")


class HistoryTests(unittest.TestCase):
    def setUp(self):
        if not backup_test.SERVICE:
            self.skipTest("run test_retention.py --service /path/to/nexus-core")
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.file = self.root / "data" / "nexus-core.db"
        self.key = self.root / "master"
        self.key.write_bytes(os.urandom(32))
        self.key.chmod(0o600)
        self.dest = self.root / "archives"
        self.output = self.root / "isolated"
        self.run_args = ["run", "--db", self.file, "--before", BEFORE]
        self.apply = [*self.run_args, "--apply", "--operator", "batch.1",
                      "--key-file", self.key, "--dest", self.dest]
        with backup_test.server(self.root) as call:
            product = call("/products", {"name": "history"})["id"]
            call("/products/versions", dict(product_id=product, version_code="1.0.0", release_method=0))
            license_id = call("/licenses", dict(product_id=product, validity_hours=24,
                                                max_nodes=1, max_concurrent=1))["id"]
            call(f"/licenses/{license_id}/renew", dict(extra_hours=1, operation_id="paid"))
        self.db = sqlite3.connect(self.file)
        self.addCleanup(self.db.close)
        with self.db:
            self.db.execute("INSERT INTO access_nonce (id, expires) VALUES('protected',1)")
            self.db.executemany("INSERT INTO license_cleanup_preview(id,operator,expires_at,snapshot) VALUES(?,'x',?,'{}')",
                                [("expired", OLD), ("exact", EQUAL), ("newer", AFTER), ("active", "2099-01-01T00:00:00Z")])
            for tag, when, updated, action in [
                ("a", OLD, OLD, "register"),
                ("b", OLD, OLD, "resume_device_session"),
                ("equal", EQUAL, EQUAL, "register"),
                ("updated", OLD, AFTER, "register"),
                ("newer", AFTER, AFTER, "register"),
                ("nozone", "2019-01-01 10:20:31", OLD, "register"),
                ("invalid", "2019-99-01 10:20:31Z", OLD, "register"),
                ("protected", OLD, OLD, "revoke_access_session")]:
                self.db.execute("""INSERT INTO audit_log (created_at,updated_at,resource_type,resource_id,
                                    action,operator,data) VALUES(?,?,'node',1,?,?,?)""",
                                (when, updated, action, tag, b'{"field":"secret-placeholder"}'))
        self.initial = self.records()

    def records(self):
        return {t: self.db.execute(f"SELECT * FROM {t} ORDER BY rowid").fetchall()
                for t in ("audit_log", "license_cleanup_preview", "access_nonce", "license", "license_renewal")}

    def cli(self, *args, fail=False):
        result = subprocess.run([sys.executable, "-B", CLI, *args], capture_output=True, timeout=15)
        if b"secret-placeholder" in result.stdout + result.stderr:
            self.fail("raw history exposed in job output")
        if fail:
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(result.stdout)
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)

    def test_preview_boundaries_batching_repeat_and_evidence(self):
        plan = self.cli(*self.run_args)
        self.assertFalse(plan["applied"])
        self.assertEqual(plan["counts"], {"audit_log": 2, "license_cleanup_preview": 1})
        self.assertEqual(self.records(), self.initial)
        self.assertFalse(self.dest.exists())
        first = self.cli(*self.apply, "--limit", "2")
        self.assertEqual(first["counts"], {"audit_log": 2, "license_cleanup_preview": 0})
        self.assertTrue(first["more"])
        second = self.cli(*self.apply)
        self.assertEqual(second["counts"], {"audit_log": 0, "license_cleanup_preview": 1})
        self.assertFalse(second["more"])
        self.assertFalse(self.cli(*self.apply)["applied"])
        self.assertEqual(len(list(self.dest.iterdir())), 2)
        final = self.records()
        for table in ("access_nonce", "license", "license_renewal"):
            self.assertEqual(final[table], self.initial[table])
        self.assertEqual({r[0] for r in final["license_cleanup_preview"]}, {"exact", "newer", "active"})
        remaining = {r[0] for r in self.db.execute("SELECT operator FROM audit_log WHERE resource_type='node'")}
        self.assertEqual(remaining, {"equal", "updated", "newer", "nozone", "invalid", "protected"})
        evidence = self.db.execute("SELECT operator,data FROM audit_log WHERE action='history_archive'").fetchall()
        self.assertEqual(len(evidence), 2)
        self.assertEqual({(op, json.loads(d)["archive"]) for op, d in evidence},
                         {("batch.1", first["archive"]), ("batch.1", second["archive"])})
        self.db.close()
        with backup_test.server(self.root) as call:
            self.assertEqual(len(call("/audit-logs?action=history_archive")), 2)

    def test_export_recovery_and_tamper(self):
        receipt = self.cli(*self.apply)
        archive = self.dest / receipt["archive"]
        args = ["--archive", archive, "--key-file", self.key]
        self.assertEqual(self.cli("verify", *args)["counts"], receipt["counts"])
        self.cli("restore", *args, "--out", self.output)
        self.cli("restore", *args, "--out", self.output, fail=True)
        with closing(sqlite3.connect(self.output / "history.db")) as restored:
            self.assertEqual(restored.execute("SELECT operator,data FROM audit_log ORDER BY operator").fetchall(),
                             [(op, b'{"field":"secret-placeholder"}') for op in ("a", "b")])
            self.assertEqual(restored.execute("SELECT id FROM license_cleanup_preview").fetchall(), [("expired",)])
            self.assertIsNone(restored.execute("SELECT 1 FROM sqlite_master WHERE name='license'").fetchone())
        volume = archive / "history.nxb"
        raw = volume.read_bytes()
        self.assertNotIn(b"secret-placeholder", raw)
        volume.write_bytes(raw[:-1] + bytes([raw[-1] ^ 1]))
        self.cli("verify", *args, fail=True)
        out = self.root / "other"
        self.cli("restore", *args, "--out", out, fail=True)
        self.assertFalse(out.exists())

    def test_refuse_invalid_controls_and_archive_failure(self):
        self.cli(*self.run_args, "--apply", fail=True)
        for value in ("0", "501"):
            self.cli(*self.apply, "--limit", value, fail=True)
        for cutoff in ("2099-05-01T00:00:00Z", "2019-01-01", "2020-02-31T00:00:00Z"):
            self.cli(*self.apply, "--before", cutoff, fail=True)
        self.cli(*self.apply, "--key-file", self.file.parent / "license-hmac.key", fail=True)
        self.dest.write_text("not a directory")
        self.cli(*self.apply, fail=True)
        self.assertEqual(self.records(), self.initial)

    def test_audit_write_failure_rolls_back_entire_batch(self):
        self.db.execute("""CREATE TRIGGER fail_archive BEFORE INSERT ON audit_log
                           WHEN NEW.action='history_archive' BEGIN SELECT RAISE(ABORT,'test'); END""")
        self.cli(*self.apply, fail=True)
        self.assertEqual(self.records(), self.initial)
        self.assertEqual(len(list(self.dest.iterdir())), 1)

    def test_intervening_change_aborts_prior_deletes(self):
        batch, _ = retention.select_batch(self.db, retention.parse(BEFORE), 100)
        with self.db:
            self.db.execute("UPDATE license_cleanup_preview SET expires_at=? WHERE id='expired'", (AFTER,))
        expected = self.records()
        with self.assertRaises(retention.backup.Invalid):
            retention.apply_batch(self.db, batch, {}, "drill")
        self.assertEqual(self.records(), expected)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--service", type=Path, required=True)
    options, extra = parser.parse_known_args()
    backup_test.SERVICE = options.service.resolve(strict=True)
    unittest.main(argv=[sys.argv[0], *extra])
