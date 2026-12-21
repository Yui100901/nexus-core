"""Atomic Linux user-service deployments. Never restores or overwrites SQLite."""

import argparse
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import socket
import ssl
import stat
import subprocess
import sys
import tempfile
import time

import yaml

BACKUP = Path(__file__).resolve().with_name("backup.py")
VERSION = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,79}")


class Refused(Exception):
    pass


def check(ok, message):
    if not ok:
        raise Refused(message)


def private(path):
    mode = path.lstat().st_mode
    check(stat.S_ISREG(mode) and not mode & 0o077, "expected a private regular file")


def settings(root):
    # Deliberately only share the literal, unquoted subset of EnvironmentFile
    # with systemd. No shell, variable interpolation or execution of config.
    source = root / "runtime.env"
    private(source)
    env = {}
    for line in source.read_text().splitlines():
        if not line or line.startswith("#"):
            continue
        key, _, value = line.partition("=")
        check(re.fullmatch(r"NEXUS_[A-Z0-9_]+|GIN_MODE", key) and key not in env
              and value and not re.search(r"""[\s'"\\]""", value), "invalid runtime.env")
        env[key] = value
    check(env.get("NEXUS_PRODUCTION") == "true" and env.get("NEXUS_TRANSPORT") in ("proxy", "tls"),
          "production TLS or proxy mode is required")
    check(bool(env.get("NEXUS_ADMIN_TOKEN")) != bool(env.get("NEXUS_ADMIN_USERS_FILE")),
          "configure exactly one admin authentication method")
    config = root / "config-dev.yml"
    private(config)
    data = yaml.safe_load(config.read_text())
    [db] = data["db_list"]["connect_list"]
    check(db["db_type"] == "sqlite" and db["name"] == data["db_list"]["default_db_name"]
          and db.get("max_open_conns", 1) == db.get("max_idle_conns", 1) == 1
          and not data.get("swagger_enabled") and not data.get("auto_open_browser")
          and type(data["port"]) is int and 1 <= data["port"] <= 65535, "invalid production configuration")
    paths = [Path(db["db_path"]), Path(env["NEXUS_LICENSE_HMAC_FILE"]), Path(env["NEXUS_ACCESS_KEY_DIR"])]
    for p in paths:
        check(p.is_absolute() and p == p.resolve() and not p.is_relative_to(root / "releases")
              and not set("?#") & set(str(p)), "unsafe storage path")
    return env, data["port"], paths


def fingerprint(service, dist):
    check(stat.S_ISREG(service.lstat().st_mode) and service.stat().st_size and os.access(service, os.X_OK),
          "missing service executable")
    check(not dist.is_symlink() and dist.is_dir() and (dist / "index.html").is_file(),
          "missing management build")
    result = {}
    for file in [service, *sorted(dist.rglob("*"))]:
        mode = file.lstat().st_mode
        if stat.S_ISDIR(mode):
            continue
        check(stat.S_ISREG(mode), "artifacts must not contain links or special files")
        h = hashlib.sha256()
        with file.open("rb") as inp:
            for part in iter(lambda: inp.read(1 << 20), b""):
                h.update(part)
        result["nexus-core" if file == service else "web/dist/" + str(file.relative_to(dist))] = h.hexdigest()
    return result


def fsync_dir(directory):
    fd = os.open(directory, os.O_DIRECTORY | os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def release(root, version, paths, source=None):
    check(VERSION.fullmatch(version), "invalid version name")
    dest = root / "releases" / version
    check(not dest.is_symlink(), "unsafe release directory")
    metadata = {"version": version, "storage": list(map(str, paths))}
    if source:
        exe, dist = source
        check(not dist.resolve().is_relative_to(root), "use a separate build directory")
        for location in [root, exe, *paths]:
            check(not location.resolve().is_relative_to(dist.resolve()), "keep runtime data outside web/dist")
        expected = fingerprint(exe, dist)
        if not dest.exists():
            with tempfile.TemporaryDirectory(dir=dest.parent) as tmp:
                stage = Path(tmp)
                for name in expected:
                    target = stage / name
                    target.parent.mkdir(parents=True, exist_ok=True)
                    artifact = exe if name == "nexus-core" else dist / name.removeprefix("web/dist/")
                    with artifact.open("rb") as f, target.open("xb") as out:
                        shutil.copyfileobj(f, out)
                        os.fchmod(out.fileno(), 0o700 if name == "nexus-core" else 0o640)
                        out.flush()
                        os.fsync(out.fileno())
                with (stage / "manifest.json").open("x") as out:
                    json.dump(dict(metadata, files=expected), out)
                    out.flush()
                    os.fsync(out.fileno())
                for parent, _, _ in os.walk(stage, topdown=False):
                    Path(parent).chmod(0o750)
                    fsync_dir(parent)
                stage.rename(dest)
                fsync_dir(dest.parent)
    check(dest.is_dir() and not (dest / "web").is_symlink(), "unknown release")
    manifest = dest / "manifest.json"
    private(manifest)
    actual = fingerprint(dest / "nexus-core", dest / "web/dist")
    check(json.loads(manifest.read_text()) == dict(metadata, files=actual)
          and (not source or actual == expected), "release content, version or storage mismatch")
    return dest


def switch(root, dest):
    tmp = root / (".current-" + secrets.token_hex(8))
    try:
        tmp.symlink_to(dest.relative_to(root))
        os.replace(tmp, root / "current")
        fsync_dir(root)
    finally:
        tmp.unlink(missing_ok=True)


def manager(a, action, field=None):
    cmd = ["systemctl", "--user", action, a.unit]
    if field:
        cmd.extend(["--property=" + field, "--value"])
    result = subprocess.run(cmd, capture_output=True, timeout=60)
    check(result.returncode == 0, f"systemd {action} failed")
    return result.stdout.decode().strip()


def running(a):
    pid = manager(a, "show", "MainPID")
    return (pid.isdecimal() and int(pid) > 0 and
            (a.root / "current/nexus-core").samefile(f"/proc/{pid}/exe"))


class LocalTLS(http.client.HTTPSConnection):
    """Always probe this host, while verifying the configured TLS name."""
    def connect(self):
        sock = socket.create_connection(("127.0.0.1", self.port), timeout=self.timeout)
        self.sock = self._context.wrap_socket(sock, server_hostname=self.host)


def ready(a, env, port, token):
    def get(path, auth):
        if env["NEXUS_TRANSPORT"] == "tls":
            conn = LocalTLS(a.tls_host, port, timeout=2, context=ssl.create_default_context())
            headers = {}
        else:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            headers = {"X-Forwarded-Proto": "https"}
        if auth:
            headers["Authorization"] = "Bearer " + token
        try:
            conn.request("GET", path, headers=headers)
            response = conn.getresponse()
            if response.status != 200:
                return response.status, None
            body = json.loads(response.read(1 << 20))
            return response.status, body["data"] if body["code"] == 200 else None
        finally:
            conn.close()

    deadline = time.monotonic() + a.timeout
    while time.monotonic() < deadline:
        try:
            if running(a) and get("/health", False)[1] == {"status": "ok"}:
                status, data = get("/readyz", True)
                if status == 404 and a.legacy_probe:
                    data = get("/products?page_size=1", True)[1]
                    success = isinstance(data, list)
                else:
                    success = data == {"status": "ready"}
                if success and running(a):
                    manager(a, "is-active")
                    return
        except (OSError, ValueError, http.client.HTTPException, KeyError, TypeError):
            pass
        time.sleep(.2)
    raise Refused("service readiness failed")


def snapshot(a, paths):
    db, mac, keys = paths
    result = subprocess.run([sys.executable, "-B", BACKUP, "create", "--db", db,
                             "--hmac-file", mac, "--access-dir", keys,
                             "--key-file", a.backup_key_file, "--dest", a.backup_dir],
                            capture_output=True)
    check(result.returncode == 0, "backup failed")
    info = json.loads(result.stdout)
    check(info["status"] == "ok", "backup verification failed")
    print(json.dumps({"snapshot": info["snapshot"]}), flush=True)


def deploy(a):
    root = a.root
    env, port, paths = settings(root)
    token = os.getenv("NEXUS_MONITOR_TOKEN") or env.get("NEXUS_ADMIN_TOKEN")
    check(token and len(token) >= 32 and not any(c.isspace() for c in token), "missing probe credential")
    check(env["NEXUS_TRANSPORT"] == "proxy" or a.tls_host, "direct TLS requires --tls-host")
    check(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*\.service", a.unit), "invalid service unit")
    check(manager(a, "show", "WorkingDirectory") == str(root), "systemd WorkingDirectory mismatch")
    releases = root / "releases"
    if not releases.exists():
        releases.mkdir()
        releases.chmod(0o750)
    check(releases.resolve() == releases and not releases.stat().st_mode & 0o022, "unsafe releases directory")
    current = root / "current"
    old = None
    if os.path.lexists(current):
        check(current.is_symlink() and current.resolve().parent == releases, "unsafe current link")
        old = release(root, current.resolve().name, paths)
    if a.action == "status":
        check(old, "no current release")
        ready(a, env, port, token)
        return old.name
    if a.action == "install":
        check(not old or old.name == a.version, "already installed, use upgrade")
    else:
        check(old, "not installed")
    source = None if a.action == "rollback" else (a.service, a.web_dist)
    dest = release(root, a.version, paths, source)
    if dest == old:
        ready(a, env, port, token)
        return dest.name

    if old or a.adopt:
        check(a.writes_stopped and a.backup_dir and a.backup_key_file,
              "confirm quiescence and supply backup directory and key")
        check(a.action != "rollback" or a.compatible, "confirm older program is compatible with live data")
        check(a.action != "rollback" or (dest / "activated").is_file(), "target has never passed readiness")
        was_running = manager(a, "show", "MainPID") != "0"
        check(not was_running or (old and running(a)), "unexpected service executable or process")
        manager(a, "stop")
        try:
            snapshot(a, paths)
        except Exception:
            if old and was_running:
                manager(a, "start")
                ready(a, env, port, token)
            raise
    else:
        check(not paths[0].exists(), "database exists, use explicit adoption")
        check(manager(a, "show", "MainPID") == "0", "service already running")
        init = subprocess.run([dest / "nexus-core", "--init-production"], cwd=root, env=env,
                              capture_output=True, timeout=120)
        check(init.returncode == 0, "initialization failed, check configuration and inspect destination")

    try:
        switch(root, dest)
        manager(a, "start")
        ready(a, env, port, token)
        (dest / "activated").touch()
    except Exception as error:
        manager(a, "stop")
        if old and a.compatible and (old / "activated").is_file():
            switch(root, old)
            manager(a, "start")
            ready(a, env, port, token)
            raise Refused("deployment failed, previous release restarted against current database") from error
        raise Refused("deployment failed, service stopped for manual recovery") from error
    return dest.name


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("install", "upgrade", "status", "rollback"))
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--unit", default="nexus-core.service")
    parser.add_argument("--tls-host")
    parser.add_argument("--timeout", type=int, default=30)
    parser.add_argument("--legacy-probe", action="store_true", help="allow P0 readiness fallback only on HTTP 404")
    parser.add_argument("--version")
    parser.add_argument("--service", type=Path)
    parser.add_argument("--web-dist", type=Path)
    parser.add_argument("--adopt", action="store_true", help="first deployment of existing, offline data")
    parser.add_argument("--writes-stopped", action="store_true")
    parser.add_argument("--compatible", action="store_true", help="allow prior binary with current schema and data")
    parser.add_argument("--backup-dir", type=Path)
    parser.add_argument("--backup-key-file", type=Path)
    a = parser.parse_args()
    try:
        check(a.root.is_absolute() and a.root == a.root.resolve(strict=True)
              and not a.root.stat().st_mode & 0o022, "expected a trusted absolute service root")
        check(0 < a.timeout <= 600, "invalid readiness timeout")
        check(a.action == "install" or not a.adopt, "only install accepts --adopt")
        check(a.action == "status" or a.version, "missing release version")
        check(a.action not in ("install", "upgrade") or (a.service and a.web_dist), "missing service or web/dist")
        fd = os.open(a.root / ".deploy.lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "r+") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            version = deploy(a)
        print(json.dumps({"status": "ready", "version": version}))
        return 0
    except Exception as exc:
        print("deployment failed:", str(exc) if isinstance(exc, Refused) else type(exc).__name__, file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
