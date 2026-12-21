"""Isolated TLS subscription exercise. No external targets, credentials or data."""

import argparse
import contextlib
import datetime
import http.client
import json
import os
import re
import secrets
import selectors
import signal
import socket
import sqlite3
import ssl
import subprocess as sp
import sys
import tempfile
import time
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--service", required=True, type=Path)
parser.add_argument("--client", required=True, type=Path)
parser.add_argument(
    "--quick", action="store_true", help="preflight without the timed interrupted heartbeat"
)
args = parser.parse_args()
service, client = args.service.absolute(), args.client.absolute()
started = time.monotonic()
summary = {"ok": False, "mode": "preflight" if args.quick else "full", "checks": []}
stage = "initialize"


def check(ok):
    if not ok:
        raise AssertionError


def step(label):
    global stage
    stage = label


def passed():
    summary["checks"].append(stage)


def shutdown(p):
    if p is None or p.poll() is not None:
        return
    p.terminate()
    try:
        p.wait(12)
    except sp.TimeoutExpired:
        p.kill()
        p.wait(5)


def die(*_):
    raise InterruptedError


def run(work):
    step("production_init")
    check(
        service.is_file()
        and client.is_file()
        and os.access(service, os.X_OK)
        and os.access(client, os.X_OK)
    )
    os.umask(0o077)
    proc = None
    devices = []
    clean = {
        k: v
        for k, v in os.environ.items()
        if not k.startswith("NEXUS_")
        and k.lower()
        not in ("https_proxy", "http_proxy", "all_proxy", "ssl_cert_dir", "ssl_cert_file", "sslkeylogfile")
    }
    clean.update(GOMAXPROCS="2", GIN_MODE="release", NO_PROXY="*")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    cert, key = work / "service.pem", work / "service.key"
    sp.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "ec",
            "-pkeyopt",
            "ec_paramgen_curve:prime256v1",
            "-nodes",
            "-days",
            "1",
            "-subj",
            "/CN=local-only",
            "-addext",
            "subjectAltName=IP:127.0.0.1",
            "-addext",
            "extendedKeyUsage=serverAuth",
            "-keyout",
            key,
            "-out",
            cert,
        ],
        cwd=work,
        env=clean,
        check=True,
        stdin=sp.DEVNULL,
        stdout=sp.DEVNULL,
        stderr=sp.DEVNULL,
        timeout=10,
    )
    sslctx = ssl.create_default_context(cafile=str(cert))
    sslctx.minimum_version = ssl.TLSVersion.TLSv1_3
    clean.update(SSL_CERT_FILE=str(cert))
    data = work / "data"
    keys = data / "access-keys"
    keys.mkdir(parents=True, mode=0o700)
    database = data / "real.db"
    database_config = {
        "name": "live",
        "db_type": "sqlite",
        "db_path": str(database),
        "max_open_conns": 1,
        "max_idle_conns": 1,
        "conn_max_lifetime": 30,
    }
    cfg = {
        "port": port,
        "swagger_enabled": False,
        "auto_open_browser": False,
        "db_list": {"default_db_name": "live", "connect_list": [database_config]},
    }
    (work / "config-dev.yml").write_text(json.dumps(cfg))
    token = secrets.token_hex(32)
    env = dict(
        clean,
        NEXUS_PRODUCTION="true",
        NEXUS_TRANSPORT="tls",
        NEXUS_ADMIN_TOKEN=token,
        NEXUS_TLS_CERT_FILE=str(cert),
        NEXUS_TLS_KEY_FILE=str(key),
        NEXUS_ACCESS_KEY_DIR=str(keys),
        NEXUS_LICENSE_HMAC_FILE=str(data / "hmac.key"),
        NEXUS_SEAT_MODE="memory",
        NEXUS_OFFLINE_GRACE_SECONDS="120",
        NEXUS_CONTROL_ENABLED="false",
    )

    def sql(stmt):
        with contextlib.closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=3)) as db:
            return db.execute(stmt).fetchall()

    def call(path, body=None, *, method=None, status=200, authenticated=True):
        method = method or ("GET" if body is None else "POST")
        with contextlib.closing(
            http.client.HTTPSConnection("127.0.0.1", port, timeout=5, context=sslctx)
        ) as conn:
            headers = {"Content-Type": "application/json"}
            if authenticated:
                headers["Authorization"] = "Bearer " + token
            conn.request(method, path, None if body is None else json.dumps(body), headers)
            res = conn.getresponse()
            raw = res.read()
            if res.status != status:
                summary["unexpected_http_status"] = res.status
                raise AssertionError
            if status != 200:
                return
            if path == "/metrics":
                return raw
            parsed = json.loads(raw)
            check(parsed["code"] == 200)
            return parsed.get("data")

    def launch():
        nonlocal proc
        proc = sp.Popen(
            [service], cwd=work, env=env, stdin=sp.DEVNULL, stdout=sp.DEVNULL, stderr=sp.DEVNULL
        )
        for _ in range(100):
            check(proc.poll() is None)
            try:
                call("/health")
                call("/readyz")
                return
            except (TimeoutError, ConnectionError):
                time.sleep(0.05)
        raise TimeoutError

    def seats(expected):
        check(call("/monitor/online")["total_online"] == expected)

    def device(name, op="heartbeat", *, watch=False, grant=None, devcode=None):
        command = [
            client,
            "-url",
            f"https://127.0.0.1:{port}/access/secure",
            "-profile",
            work / "profile.json",
            "-state",
            work / name,
            "-device",
            devcode or name,
            "-version",
            "1.0.0",
        ]
        if watch:
            command += ["-watch", "-grace", "120s"]
        else:
            command += ["-compact", "-op", op]
        cred = op in ("register", "activate")
        if cred:
            command += ["-key-stdin"]
        child = dict(clean)
        if grant:
            child["NEXUS_DEVICE_GRANT"] = grant
        p = sp.Popen(
            command,
            cwd=work,
            env=child,
            stdin=sp.PIPE if cred else sp.DEVNULL,
            stdout=sp.PIPE,
            stderr=sp.PIPE,
            bufsize=0,
        )
        devices.append(p)
        if cred:
            p.stdin.write((licensekey + "\n").encode())
            p.stdin.close()
            p.stdin = None
        return p

    def online(line):
        check(b"heartbeat online=true " in line)
        node = int(re.search(rb"node_id=(\d+)", line)[1])
        check(f"product_id={pid} ".encode() in line and f"license_id={lid} ".encode() in line)
        return node

    def once(name, op, *, deny=False, **kw):
        p = device(name, op, **kw)
        out, err = p.communicate(timeout=12)
        if deny:
            check(
                p.returncode != 0
                and b"online=true" not in out
                and b"refused" in err
                and (b"code=403" in err or b"code=409" in err)
            )
        else:
            check(p.returncode == 0)
            return online(out)

    def line(p, timeout=75):
        with selectors.DefaultSelector() as sel:
            sel.register(p.stdout, selectors.EVENT_READ)
            check(bool(sel.select(timeout)))
            part = p.stdout.readline()
            check(part and licensekey.encode() not in part)
            return part

    def deny_until_recovered():
        step("old_session_and_key_cannot_restore_forced_binding")
        for op in ("heartbeat", "resume", "register"):
            once("laptop", op, deny=True)
        seats(0)
        passed()
        step("single_use_device_recovery")
        grant = call(path + "/device-grants", {"device_code": "laptop", "confirm": True})["grant"]
        check(once("replacement", "register", grant=grant, devcode="laptop") == node)
        once("laptop", "heartbeat", deny=True)
        once("other-key", "register", deny=True, grant=grant, devcode="laptop")
        seats(1)
        passed()
        step("binding_limit")
        once("phone", "activate", deny=True)
        seats(1)
        passed()
        step("device_transfer")
        call("/node-bindings", {"node_id": node, "license_id": lid}, method="DELETE")
        seats(0)
        once("replacement", "heartbeat", deny=True, devcode="laptop")
        new = once("phone", "activate")
        check(new != node)
        seats(1)
        passed()
        step("ban_and_unban_do_not_restore_old_session")
        call(f"/nodes/{new}/ban", {"reason": "test"})
        seats(0)
        once("phone", "heartbeat", deny=True)
        once("phone", "register", deny=True)
        call(f"/nodes/{new}/unban", {"reason": "test"})
        once("phone", "heartbeat", deny=True)
        seats(0)
        passed()

    try:
        sp.run(
            [service, "--init-production"],
            cwd=work,
            env=env,
            stdin=sp.DEVNULL,
            stdout=sp.DEVNULL,
            stderr=sp.DEVNULL,
            check=True,
            timeout=15,
        )
        check(database.exists() and (data / "hmac.key").stat().st_size == 32)
        passed()
        step("tls13_readiness_and_auth")
        launch()
        call("/readyz", authenticated=False, status=401)
        check(b"nexus_access" in call("/metrics"))
        check(sql("PRAGMA journal_mode") == [("wal",)])
        passed()
        step("strict_product_and_new_license")
        pid = call("/products", {"name": "release-check"})["id"]
        call("/products/versions", {"product_id": pid, "version_code": "1.0.0", "release_method": 0})
        profile = call(f"/products/{pid}/access-security", {"action": "enable", "confirm": True})["profile"]
        (work / "profile.json").write_text(json.dumps(profile))
        issued = call(
            "/licenses", {"product_id": pid, "validity_hours": 24, "max_nodes": 1, "max_concurrent": 1}
        )
        lid = issued["id"]
        licensekey = issued["license_key"]
        path = f"/licenses/{lid}"
        check(sql("SELECT status,current_node_count FROM license") == [(0, 0)])
        seats(0)
        passed()
        step("v2_watch_first_activation")
        worker = device("laptop", "register", watch=True)
        node = online(line(worker, 15))
        first = time.monotonic()
        seats(1)
        check(
            sql("SELECT status,activated_at IS NOT NULL,current_node_count,validity_hours FROM license")
            == [(1, 1, 1, 24)]
        )
        check(
            all(
                licensekey.encode() not in f.read_bytes()
                for f in (work / "laptop").iterdir()
                if f.is_file()
            )
        )
        original = sql("SELECT expired_at FROM license")[0][0]
        passed()
        step("renew_idempotency_and_conflict")
        order = {"operation_id": "paid-one", "extra_hours": 3}
        call(path + "/renew", order)
        call(path + "/renew", order)
        call(path + "/renew", dict(order, extra_hours=4), status=409)
        check(sql("SELECT COUNT(*) FROM license_renewal") == [(1,)])
        check(sql("SELECT validity_hours FROM license") == [(27,)])
        expiry = sql("SELECT expired_at FROM license")[0][0]

        def parse(t):
            return datetime.datetime.fromisoformat(t.replace("Z", "+00:00"))

        check((parse(expiry) - parse(original)).total_seconds() == 10800)
        summary["renewal_hours_added"] = 3
        passed()
        if not args.quick:
            step("next_scheduled_heartbeat")
            next_online = line(worker)
            check(online(next_online) == node)
            second = time.monotonic()
            check(29 <= second - first < 70)
            seats(1)
            summary["first_heartbeat_gap_s"] = round(second - first, 3)
            passed()
            step("actual_disconnection_signed_grace")
            time.sleep(max(0, second + 55 - time.monotonic()))
            shutdown(proc)
            check(proc.returncode == 0)
            offline = time.monotonic()
            check(line(worker, 18).strip() == b"heartbeat online=false grace=true")
            check(worker.poll() is None)
            passed()
            step("automatic_reconnect_without_reregistration")
            launch()
            check(online(line(worker, 15)) == node)
            summary["outage_to_recovery_s"] = round(time.monotonic() - offline, 3)
            seats(1)
            check(sql("SELECT count(*) FROM audit_log WHERE action='register'") == [(1,)])
            call(path + "/renew", order)
            check(sql("SELECT validity_hours,expired_at FROM license") == [(27, expiry)])
            passed()
        step("force_offline_immediate_seat_release")
        if args.quick:
            shutdown(worker)
        force_at = time.monotonic()
        call(path + "/force-offline", {})
        seats(0)
        summary["force_and_verify_ms"] = round((time.monotonic() - force_at) * 1000, 2)
        passed()
        if not args.quick:
            step("watch_stops_on_signed_denial_without_grace")
            out, err = worker.communicate(timeout=80)
            check(
                worker.returncode != 0
                and b"paused=true" in out
                and b"grace=true" not in out
                and b"online=true" not in out
                and b"code=403" in err
            )
            summary["force_to_client_stop_s"] = round(time.monotonic() - force_at, 3)
            seats(0)
            passed()
        deny_until_recovered()
        step("integrity_and_persistence")
        shutdown(proc)
        check(proc.returncode == 0 and sql("PRAGMA integrity_check") == [("ok",)])
        check(sql("SELECT COUNT(*) FROM license_renewal") == [(1,)])
        check(sql("SELECT validity_hours,expired_at FROM license") == [(27, expiry)])
        check(licensekey.encode() not in database.read_bytes())
        passed()
    finally:
        for child in devices:
            shutdown(child)
        shutdown(proc)


signal.signal(signal.SIGTERM, die)
try:
    with tempfile.TemporaryDirectory(prefix="subscription-") as temp:
        run(Path(temp))
    summary["ok"] = True
except Exception as exc:
    summary.update(failed=stage, error_type=type(exc).__name__)
    tb = exc.__traceback__
    while tb.tb_next:
        tb = tb.tb_next
    if tb.tb_frame.f_code.co_filename == __file__:
        summary["line"] = tb.tb_lineno
finally:
    summary["duration_s"] = round(time.monotonic() - started, 3)
    print(json.dumps(summary, ensure_ascii=False))
sys.exit(0 if summary["ok"] else 1)
