"""CLI recovery drill. Runs only isolated service binaries on ephemeral loopback ports."""

import argparse
from contextlib import contextmanager
import http.client
import json
import os
from pathlib import Path
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest

CLI = Path(__file__).with_name("backup.py")
SERVICE = None


@contextmanager
def server(directory):
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    db = dict(name="drill", db_type="sqlite", db_path="./data/nexus-core.db")
    config = dict(port=port, auto_open_browser=False, swagger_enabled=False,
                  db_list=dict(default_db_name="drill", connect_list=[db]))
    (directory / "config-dev.yml").write_text(json.dumps(config))
    env = {k: v for k, v in os.environ.items() if not k.startswith("NEXUS_")}
    admin = secrets.token_hex(32)
    env.update(NEXUS_ADMIN_TOKEN=admin, NEXUS_TRANSPORT="local", GIN_MODE="release")
    proc = subprocess.Popen([SERVICE], cwd=directory, env=env,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def request(path, data=None, token=admin):
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
        headers = {"Content-Type": "application/json"}
        if token:
            headers["Authorization"] = "Bearer " + token
        try:
            conn.request("GET" if data is None else "POST", path,
                         None if data is None else json.dumps(data), headers)
            response = conn.getresponse()
            result = json.loads(response.read())
            if response.status != 200 or result["code"] != 200:
                raise AssertionError(f"request failed: {path} HTTP {response.status}")
            return result["data"]
        finally:
            conn.close()

    try:
        deadline = time.monotonic() + 12
        while proc.poll() is None and time.monotonic() < deadline:
            try:
                request("/products?page_size=1")
                break
            except ConnectionRefusedError:
                time.sleep(.05)
        else:
            raise AssertionError("isolated test service failed to start")
        yield request
    finally:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()


class BackupDrill(unittest.TestCase):
    def setUp(self):
        if not SERVICE:
            self.skipTest("run backup_test.py --service /path/to/nexus-core")
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.key = self.root / "master"
        self.key.write_bytes(os.urandom(32))
        self.key.chmod(0o600)
        self.dest = self.root / "encrypted"
        self.data = self.root / "data"
        self.db = self.data / "nexus-core.db"
        self.mac = self.data / "license-hmac.key"
        self.apps = self.data / "access-keys"
        self.target = self.root / "restored"
        self.create = ["create", "--db", self.db, "--hmac-file", self.mac,
                       "--access-dir", self.apps, "--dest", self.dest]
        with server(self.root) as call:
            product = call("/products", {"name": "demo"})["id"]
            call("/products/versions", dict(product_id=product, version_code="1.0.0", release_method=0))
            issued = call("/licenses", dict(product_id=product, validity_hours=24, max_nodes=1, max_concurrent=1))
            self.license_key = issued["license_key"]
            self.device = dict(product_id=product, version_code="1.0.0", device_code="backup-drill")
            registered = call("/access/register", dict(self.device, license_key=self.license_key,
                                                        request_session=True), token=None)
            self.token = registered["session_token"]
            self.assertTrue(call("/access/heartbeat", self.device, self.token)["online"])
            strict = call("/products", {"name": "strict"})["id"]
            self.policy = f"/products/{strict}/access-security"
            self.profile = call(self.policy, dict(action="enable", confirm=True))["profile"]
            self.license = f'/licenses/{issued["id"]}'
            self.order = dict(extra_hours=3, operation_id="paid")
            call(self.license + "/renew", self.order)
            self.assertGreater(Path(str(self.db) + "-wal").stat().st_size, 32)
            self.backup = self.dest / self.cli(*self.create)["snapshot"]
            call(self.license + "/renew", dict(extra_hours=5, operation_id="later"))
            call(self.policy, dict(action="rotate", confirm=True))

    def cli(self, *args, fail=False):
        result = subprocess.run([sys.executable, "-B", CLI, *args, "--key-file", self.key],
                                capture_output=True, timeout=30)
        for private in [self.license_key, self.token]:
            if private.encode() in result.stdout + result.stderr:
                self.fail("credential appeared in backup output")
        if fail:
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(result.stdout)
            self.assertNotIn(b"Traceback", result.stderr)
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        status = json.loads(result.stdout)
        self.assertEqual(status["status"], "ok")
        self.assertEqual(status["licenses"], 1)
        return status

    def restore(self, fail=False):
        self.cli("restore", "--out", self.target, "--snapshot", self.backup, fail=fail)

    def test_online_snapshot_and_isolated_restart(self):
        volumes = {p.name: p.read_bytes() for p in self.backup.iterdir()}
        self.assertEqual(set(volumes), {"database.nxb", "hmac.nxb", "app-0.nxb"})
        for blob in volumes.values():
            self.assertNotIn(b"SQLite format 3", blob)
            if self.mac.read_bytes() in blob:
                self.fail("License HMAC key visible in archive")
        self.assertEqual(self.cli("verify", "--snapshot", self.backup)["applications"], 1)
        self.restore()
        self.assertEqual(self.target.stat().st_mode & 0o777, 0o700)
        for file in self.target.rglob("*"):
            if file.is_file():
                self.assertEqual(file.stat().st_mode & 0o777, 0o600)
        with server(self.target) as call:
            self.assertEqual(call(self.policy)["profile"], self.profile)
            call(self.license + "/renew", self.order)
            self.assertEqual(call(self.license)["validity_hours"], 27)
            self.assertTrue(call("/access/heartbeat", self.device, self.token)["online"])
            self.assertEqual(call("/licenses/lookup", dict(license_key=self.license_key))["validity_hours"], 27)
        with server(self.root) as call:
            self.assertEqual(call(self.license)["validity_hours"], 32)
        self.assertEqual({p.name: p.read_bytes() for p in self.backup.iterdir()}, volumes)

    def test_wrong_backup_key_corruption_or_mixed_snapshot(self):
        good = self.key.read_bytes()
        self.key.write_bytes(os.urandom(32))
        self.restore(fail=True)
        self.key.write_bytes(good)
        other = self.dest / self.cli(*self.create)["snapshot"]
        for f in self.backup.iterdir():
            raw = f.read_bytes()
            f.write_bytes(raw[:-1] + bytes([raw[-1] ^ 1]))
            self.restore(fail=True)
            f.write_bytes((other / f.name).read_bytes())
            self.restore(fail=True)
            f.write_bytes(raw)
            self.assertFalse(self.target.exists())
        (self.backup / "app-0.nxb").unlink()
        self.cli("verify", "--snapshot", self.backup, fail=True)

    def test_incorrect_source_keys_and_unsafe_permissions(self):
        old = self.mac.read_bytes()
        self.mac.write_bytes(os.urandom(32))
        self.cli(*self.create, fail=True)
        self.mac.write_bytes(old)
        self.key.chmod(0o644)
        self.cli(*self.create, fail=True)
        self.key.chmod(0o600)
        older = self.apps / (self.profile["app_key"] + ".key")
        newer = next(p for p in self.apps.glob("*.key") if p != older)
        shutil.copyfile(older, newer)
        self.cli(*self.create, fail=True)
        newer.unlink()
        newer.symlink_to(older)
        self.cli(*self.create, fail=True)
        self.assertEqual(list(self.dest.iterdir()), [self.backup])

    def test_no_overwrite_or_source_creation(self):
        self.target.mkdir()
        self.restore(fail=True)
        self.assertFalse(list(self.target.iterdir()))
        absent = self.root / "missing.db"
        self.cli(*self.create, "--db", absent, fail=True)
        self.assertFalse(absent.exists())
        self.assertEqual(list(self.dest.iterdir()), [self.backup])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--service", type=Path, required=True)
    options, extra = parser.parse_known_args()
    SERVICE = options.service.resolve(strict=True)
    unittest.main(argv=[sys.argv[0], *extra])
