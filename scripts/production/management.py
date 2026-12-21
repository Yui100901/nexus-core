"""Loopback only. Exercise a prebuilt service and Vite dist using disposable credentials."""

import argparse
import base64
import hashlib
import hmac
import http.client
import http.server
import json
import mimetypes
import os
import secrets
import socket
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright


def totp(seed):
    count = (int(time.time()) // 30).to_bytes(8, "big")
    h = hmac.digest(seed, count, "sha1")
    offset = h[-1] & 15
    return "%06d" % ((int.from_bytes(h[offset : offset + 4], "big") & 0x7FFFFFFF) % 1000000)


def run(server, repo, dist, work, chromium):
    report = {}
    with socket.socket() as x:
        x.bind(("127.0.0.1", 0))
        port = x.getsockname()[1]
    database = work / "app.db"
    keys = work / "access-keys"
    keys.mkdir(mode=0o700)
    users = work / "admins.yaml"
    tokens = {}
    seeds = {}
    identities = []
    for name, role in [
        ("owner", "admin"),
        ("manager", "admin"),
        ("service", "operator"),
        ("observer", "viewer"),
    ]:
        raw = secrets.token_hex(32)
        tokens[name] = raw
        row = {"name": name, "role": role, "token_sha256": hashlib.sha256(raw.encode()).hexdigest()}
        if role != "viewer":
            seed = secrets.token_bytes(20)
            seeds[name] = seed
            row["totp_secret"] = base64.b32encode(seed).decode()
        identities.append(row)
    users.write_text(json.dumps({"users": identities}))
    (work / "config-dev.yml").write_text(
        json.dumps(
            {
                "port": port,
                "swagger_enabled": False,
                "auto_open_browser": False,
                "db_list": {
                    "default_db_name": "prod",
                    "connect_list": [
                        {
                            "name": "prod",
                            "db_type": "sqlite",
                            "db_path": str(database),
                            "max_open_conns": 1,
                            "max_idle_conns": 1,
                            "conn_max_lifetime": 30,
                        }
                    ],
                },
            }
        )
    )
    cert = work / "ca.pem"
    key = work / "tls.key"
    subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-keyout",
            key,
            "-out",
            cert,
            "-days",
            "1",
            "-subj",
            "/CN=127.0.0.1",
            "-addext",
            "subjectAltName=IP:127.0.0.1",
        ],
        check=True,
        capture_output=True,
    )
    pubkey = subprocess.check_output(["openssl", "x509", "-in", cert, "-noout", "-pubkey"])
    der = subprocess.check_output(["openssl", "pkey", "-pubin", "-outform", "DER"], input=pubkey)
    pin = base64.b64encode(hashlib.sha256(der).digest()).decode()
    ctx = ssl.create_default_context(cafile=cert)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.minimum_version = ssl.TLSVersion.TLSv1_3
    tls.load_cert_chain(str(cert), str(key))
    env = {
        k: v
        for k, v in os.environ.items()
        if not k.startswith("NEXUS_")
        and k.lower() not in ("sslkeylogfile", "http_proxy", "https_proxy", "all_proxy")
    }
    env.update(
        NEXUS_PRODUCTION="true",
        NEXUS_TRANSPORT="proxy",
        GIN_MODE="release",
        NEXUS_ADMIN_USERS_FILE=str(users),
        NEXUS_LICENSE_HMAC_FILE=str(work / "license-hmac.key"),
        NEXUS_ACCESS_KEY_DIR=str(keys),
    )

    class Proxy(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def forward(self):
            path = urlsplit(self.path).path
            if path.startswith("/api/"):
                upstream = http.client.HTTPConnection("127.0.0.1", port, timeout=8)
                try:
                    headers = {
                        k: self.headers[k]
                        for k in ["Authorization", "X-Nexus-OTP", "Content-Type"]
                        if k in self.headers
                    }
                    headers["X-Forwarded-Proto"] = "https"
                    body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                    upstream.request(self.command, self.path[4:], headers=headers, body=body)
                    res = upstream.getresponse()
                    data = res.read()
                    self.send_response(res.status)
                    self.send_header("Content-Type", res.getheader("Content-Type", "application/json"))
                except OSError:
                    self.send_error(502)
                    return
                finally:
                    upstream.close()
            else:
                f = dist / "index.html"
                if path.startswith("/assets/"):
                    f = (dist / path[1:]).resolve()
                    if dist not in f.parents or not f.is_file():
                        self.send_error(404)
                        return
                data = f.read_bytes()
                self.send_response(200)
                self.send_header("Content-Type", mimetypes.guess_type(f.name)[0] or "text/html")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        do_GET = do_POST = do_DELETE = do_PATCH = do_PUT = forward

    proxy = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Proxy)
    proxy.socket = tls.wrap_socket(proxy.socket, server_side=True)
    threading.Thread(target=proxy.serve_forever, daemon=True).start()
    base = "https://127.0.0.1:%d" % proxy.server_port

    def request(path, who="", status=200, body=None, otp=None):
        c = http.client.HTTPSConnection("127.0.0.1", proxy.server_port, context=ctx, timeout=10)
        try:
            headers = {"Content-Type": "application/json"}
            if who:
                headers["Authorization"] = "Bearer " + tokens[who]
            if otp:
                headers["X-Nexus-OTP"] = otp
            c.request(
                "GET" if body is None else "POST",
                "/api" + path,
                body=json.dumps(body).encode() if body is not None else None,
                headers=headers,
            )
            r = c.getresponse()
            data = r.read()
            assert r.status == status, (path, r.status, status)
            return data
        finally:
            c.close()

    def watch(bad=False, event=None):
        r = subprocess.run(
            [
                sys.executable,
                "-B",
                repo / "scripts/watch.py",
                "--base",
                base + "/api",
                "--state",
                work / "watch.json",
                "--ca",
                cert,
            ],
            check=False,
            env=dict(env, NEXUS_MONITOR_TOKEN=tokens["observer"]),
            capture_output=True,
            timeout=15,
        )
        assert r.returncode == int(bad), ("watch", r.returncode, r.stderr[:100])
        if event:
            val = json.loads(r.stdout)
            assert val["event"] == event
            if bad:
                assert val["reason"] == "probe_failed"
        else:
            assert not r.stdout

    def stop():
        if process.poll() is None:
            process.terminate()
            process.wait(12)

    def wait():
        for _ in range(100):
            if process.poll() is not None:
                raise RuntimeError("unexpected application exit")
            try:
                request("/health")
                return
            except AssertionError:
                time.sleep(0.06)
        raise TimeoutError("failed to start")

    with (work / "service.log").open("wb") as log:
        options = dict(env=env, cwd=work, stdout=log, stderr=subprocess.STDOUT)
        subprocess.run([server, "--init-production"], **options, check=True, timeout=12)
        process = subprocess.Popen([server], **options)
        try:
            wait()
            for p in ["/readyz", "/metrics", "/admin/session"]:
                request(p, status=401)
                request(p, "observer")
            assert b"nexus_access_total" in request("/metrics", "observer")
            report["production_proxy_tls13_and_probe_auth"] = True
            watch()
            db = sqlite3.connect(database)
            try:
                db.execute("BEGIN IMMEDIATE")
                request("/health")
                request("/readyz", "observer", 503)
                watch(True, "alert")
                watch(True)
            finally:
                db.rollback()
                db.close()
            watch(False, "recovered")
            report["sqlite_busy_liveness_200_ready_503_alert_dedup_recovered"] = True
            request("/audit-logs", "observer", 403)
            request("/products", "service", 403, {"name": "forbidden"}, totp(seeds["service"]))
            request("/products", "owner", 403, {"name": "missing"})
            with sync_playwright() as pw:
                browser = pw.chromium.launch(
                    executable_path=chromium,
                    args=[
                        "--disable-background-networking",
                        "--ignore-certificate-errors-spki-list=" + pin,
                    ],
                )
                try:
                    page = browser.new_page(viewport={"width": 1500, "height": 960})
                    page.set_default_timeout(6000)
                    page.add_init_script(
                        'localStorage.setItem("nexus-core-api-base",location.origin+"/api")'
                    )
                    page.goto(base + "/products")
                    page.get_by_label("管理员令牌").fill(tokens["manager"])
                    page.get_by_role("button", name="登录", exact=True).click()
                    expect(page.get_by_text("manager · 管理员")).to_be_visible()
                    page.get_by_role("button", name="新增产品", exact=True).click()
                    panel = page.locator("form.modal-panel")
                    panel.get_by_label("名称", exact=True).fill("Real local UI")
                    panel.get_by_role("button", name="保存", exact=True).click()
                    challenge = page.get_by_role("dialog", name="二次验证")
                    challenge.get_by_label("动态验证码").fill(totp(seeds["manager"]))
                    challenge.get_by_role("button", name="验证并提交").click()
                    expect(page.locator("tbody")).to_contain_text("Real local UI")
                finally:
                    browser.close()
            report["chromium_https_login_totp_create_product"] = True
            code = totp(seeds["owner"])
            request("/products", "owner", 200, {"name": "Real local API"}, code)
            request("/product/createProduct", "owner", 403, {"name": "duplicate"}, code)
            assert len(json.loads(request("/products", "observer"))["data"]) == 2
            operators = {a["operator"] for a in json.loads(request("/audit-logs", "owner"))["data"]}
            assert {"admin:owner", "admin:manager"} <= operators
            report["distinct_audit_identities_and_alias_replay_rejection"] = True
            stop()
            watch(True, "alert")
            watch(True)
            process = subprocess.Popen([server], **options)
            wait()
            watch(False, "recovered")
            request("/products", "owner", 403, {"name": "repeated"}, code)
            assert len(json.loads(request("/products", "observer"))["data"]) == 2
            report["restart_replay_denied_watch_recovered"] = True
            stop()
            raw = (work / "service.log").read_bytes()
            assert all(t.encode() not in raw for t in tokens.values())
            assert all(base64.b32encode(s) not in raw for s in seeds.values())
            report["no_raw_token_or_totp_seed_in_service_log"] = True
        finally:
            stop()
            proxy.shutdown()
            proxy.server_close()
    print(json.dumps(report, sort_keys=True))


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--server", type=Path, required=True)
    parser.add_argument("--chromium", help="optional Playwright Chromium binary")
    repo = Path(__file__).resolve().parents[2]
    parser.add_argument("--dist", type=Path, default=repo / "web" / "dist")
    a = parser.parse_args()
    if not __debug__:
        parser.error("enable assertions for this drill")
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="nx-admin-test-") as td:
        run(a.server.resolve(), repo, a.dist.resolve(), Path(td), a.chromium)
