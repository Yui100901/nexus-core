"""Unprivileged deployment drill using an isolated user-service manager and real API."""

import argparse
import http.client
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import unittest

DEPLOY = Path(__file__).resolve().with_name("deploy.py")
SERVICE = None
LEGACY = True


class TestManager(socketserver.StreamRequestHandler):
    """Emulate only systemd's unit lifecycle. The binary and database are real."""

    def handle(self):
        action = self.rfile.readline().decode().strip()
        manager = self.server
        if not action.startswith(manager.prefix):
            return
        action = action.removeprefix(manager.prefix)
        proc = manager.proc
        if action == "show":
            self.wfile.write(str(manager.root).encode())
        elif action == "pid":
            self.wfile.write(str(proc.pid if proc and proc.poll() is None else 0).encode())
        elif action == "start":
            if proc and proc.poll() is None:
                return
            manager.proc = subprocess.Popen([manager.root / "current/nexus-core"],
                                            cwd=manager.root, env=manager.env,
                                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            self.wfile.write(b"ok")
        elif action == "stop":
            if proc and proc.poll() is None:
                proc.terminate()
                proc.wait(timeout=12)
            self.wfile.write(b"ok")
        elif action == "is-active" and proc and proc.poll() is None:
            self.wfile.write(b"active")


class DeploymentDrill(unittest.TestCase):
    def setUp(self):
        if SERVICE is None:
            self.skipTest("run with --service /path/to/nexus-core")
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name)
        self.root = self.work / "site"
        self.web = self.work / "dist"
        self.backups = self.work / "snapshots"
        data = self.root / "data"
        self.key = self.work / "backup-key"
        self.key.write_bytes(os.urandom(32))
        self.key.chmod(0o600)
        for d in [self.root, self.web, data, data / "keys"]:
            d.mkdir(mode=0o700)
        self.db = data / "state.db"
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            self.port = listener.getsockname()[1]
        db = dict(name="production", db_type="sqlite", db_path=str(self.db))
        config = dict(port=self.port, db_list=dict(default_db_name="production", connect_list=[db]))
        cfg = self.root / "config-dev.yml"
        cfg.write_text(json.dumps(config))
        cfg.chmod(0o600)
        self.token = secrets.token_hex(32)
        env = dict(GIN_MODE="release", NEXUS_PRODUCTION="true", NEXUS_TRANSPORT="proxy",
                   NEXUS_ADMIN_TOKEN=self.token, NEXUS_ACCESS_KEY_DIR=str(data / "keys"),
                   NEXUS_LICENSE_HMAC_FILE=str(data / "hmac.key"))
        runtime = self.root / "runtime.env"
        runtime.write_text("".join(f"{k}={v}\n" for k, v in env.items()))
        runtime.chmod(0o600)
        manager = socketserver.TCPServer(("127.0.0.1", 0), TestManager)
        manager.prefix = secrets.token_hex(24)
        address = manager.server_address
        manager.root, manager.env, manager.proc = self.root, env, None
        self.manager = manager
        worker = threading.Thread(target=manager.serve_forever, daemon=True)
        worker.start()

        def stop():
            manager.shutdown()
            manager.server_close()
            if manager.proc and manager.proc.poll() is None:
                manager.proc.terminate()
                manager.proc.wait(timeout=12)
        self.addCleanup(stop)
        ctl = self.work / "systemctl"
        ctl.write_text(f"""#!{sys.executable}
import socket, sys
assert sys.argv[1] == "--user" and sys.argv[3] == "nexus-core.service"
action = "pid" if "--property=MainPID" in sys.argv else sys.argv[2]
with socket.socket() as client:
    client.connect({address!r})
    client.sendall(({manager.prefix!r}+action+"\\n").encode())
    reply=client.recv(1024)
    print(reply.decode())
    sys.exit(0 if reply else 1)
""")
        ctl.chmod(0o700)
        self.client_env = {k: v for k, v in os.environ.items() if not k.startswith("NEXUS_")}
        self.client_env["PATH"] = str(self.work) + os.pathsep + os.environ["PATH"]
        self.backup_args = ["--writes-stopped", "--compatible", "--backup-key-file",
                            self.key, "--backup-dir", self.backups]

    def cli(self, action, version=None, *args, fail=False, service=None):
        cmd = [sys.executable, "-B", DEPLOY, action, "--root", self.root, "--timeout", "2"]
        if LEGACY:
            cmd.append("--legacy-probe")
        if version:
            cmd.extend(["--version", version])
        if action in ("install", "upgrade"):
            cmd.extend(["--service", service or SERVICE, "--web-dist", self.web])
        result = subprocess.run([*cmd, *args], env=self.client_env, timeout=45, capture_output=True)
        self.assertNotIn(self.token.encode(), result.stdout + result.stderr)
        self.assertNotIn(b"Traceback", result.stderr)
        if fail:
            self.assertNotEqual(result.returncode, 0)
            return result.stderr.decode()
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout.splitlines()[-1])["version"]

    def products(self, create=False):
        c = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        headers = {"Authorization": "Bearer " + self.token, "X-Forwarded-Proto": "https",
                   "Content-Type": "application/json"}
        try:
            c.request("POST" if create else "GET", "/products",
                      b'{"name":"kept"}' if create else None, headers)
            response = c.getresponse()
            self.assertEqual(response.status, 200)
            return json.loads(response.read())["data"]
        finally:
            c.close()

    def test_install_upgrade_rollback_and_failure(self):
        index = self.web / "index.html"
        index.write_text("first")
        self.assertEqual(self.cli("install", "v1"), "v1")
        pid = self.manager.proc.pid
        self.assertEqual(self.cli("install", "v1"), "v1")
        self.assertEqual(self.manager.proc.pid, pid)
        self.products(create=True)
        inode = self.db.stat().st_ino
        index.write_text("second")
        self.cli("install", "v1", fail=True)
        self.cli("upgrade", "v2", fail=True)
        self.assertEqual(self.manager.proc.pid, pid)
        self.assertEqual(self.cli("upgrade", "v2", *self.backup_args), "v2")
        page = self.root / "current/web/dist/index.html"
        self.assertEqual(page.read_text(), "second")
        self.assertEqual(self.cli("rollback", "v1", *self.backup_args), "v1")
        self.assertEqual(page.read_text(), "first")
        broken = self.work / "broken"
        broken.write_text("#!/bin/sh\nexit 1\n")
        broken.chmod(0o700)
        msg = self.cli("upgrade", "bad", *self.backup_args, fail=True, service=broken)
        self.assertIn("previous release restarted", msg)
        self.assertEqual(self.cli("status"), "v1")
        self.assertEqual(page.read_text(), "first")
        self.assertEqual(self.db.stat().st_ino, inode)
        self.assertEqual(self.products()[0]["name"], "kept")
        copies = list(self.backups.iterdir())
        self.assertEqual(len(copies), 3)
        self.assertTrue(all((p / "database.nxb").is_file() for p in copies))
        self.key.chmod(0o644)
        self.assertIn("backup failed", self.cli("upgrade", "v2", *self.backup_args, fail=True))
        self.assertEqual(self.cli("status"), "v1")
        page.write_text("modified")
        self.cli("status", fail=True)

    def test_existing_data_and_no_implicit_downgrade(self):
        (self.web / "index.html").write_text("first")
        self.cli("install", "v1")
        self.products(create=True)
        self.manager.proc.terminate()
        self.manager.proc.wait(timeout=12)
        (self.root / "current").unlink()
        self.cli("install", "v2", fail=True)
        self.cli("install", "v2", "--adopt", *self.backup_args)
        self.assertEqual(self.products()[0]["name"], "kept")
        broken = self.work / "broken"
        broken.write_text("#!/bin/sh\nexit 1\n")
        broken.chmod(0o700)
        args = [arg for arg in self.backup_args if arg != "--compatible"]
        msg = self.cli("upgrade", "bad", *args, fail=True, service=broken)
        self.assertIn("service stopped", msg)
        self.assertIsNotNone(self.manager.proc.poll())
        self.cli("rollback", "v2", *args, fail=True)
        self.assertIsNotNone(self.manager.proc.poll())
        self.cli("rollback", "v2", *self.backup_args)
        self.assertEqual(self.products()[0]["name"], "kept")

    def test_reject_wrong_layout_and_probe(self):
        self.cli("install", "../v1", fail=True)
        self.cli("install", "v1", fail=True)
        (self.web / "index.html").symlink_to(self.root / "runtime.env")
        self.cli("install", "v1", fail=True)
        self.assertFalse(self.db.exists())
        (self.web / "index.html").unlink()
        (self.web / "index.html").write_text("test")
        self.cli("install", "v1")
        self.client_env["NEXUS_MONITOR_TOKEN"] = secrets.token_hex(32)
        self.cli("status", fail=True)
        self.client_env["NEXUS_MONITOR_TOKEN"] = self.token
        self.assertEqual(self.cli("status"), "v1")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--service", type=Path, required=True)
    parser.add_argument("--strict-probe", action="store_true")
    options, extra = parser.parse_known_args()
    LEGACY = not options.strict_probe
    SERVICE = options.service.resolve(strict=True)
    unittest.main(argv=[sys.argv[0], *extra])
