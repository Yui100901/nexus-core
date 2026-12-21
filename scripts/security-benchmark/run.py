"""Self-contained loopback test only. No external API endpoint is accepted."""
import argparse
import contextlib
import hashlib
import json
import os
from pathlib import Path
import platform
import secrets
import shutil
import socket
import sqlite3
import subprocess as sp
import tempfile
import time

HERE = Path(__file__).resolve().parent


def build(repo, target, files):
    sp.run(["go", "build", "-mod=readonly", "-o", target, *files], check=True, cwd=repo)


def revision(repo):
    try:
        return sp.check_output(["git", "rev-parse", "HEAD"], text=True, cwd=repo, stderr=sp.DEVNULL).strip()
    except sp.CalledProcessError:
        return "source archive"


def free_ports():
    with contextlib.ExitStack() as resources:
        socks = [resources.enter_context(socket.socket()) for _ in range(3)]
        for s in socks:
            s.bind(("127.0.0.1", 0))
        return [s.getsockname()[1] for s in socks]


def ready(proc, predicate, label):
    deadline = time.monotonic() + 22
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"{label} stopped unexpectedly, return code {proc.returncode}")
        if predicate():
            return
        time.sleep(.05)
    raise RuntimeError(f"{label} did not become ready")


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(12)
        except sp.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise


def gateway_ready(port):
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=.5):
            return True
    except OSError:
        return False


def fixture(root, count, days=1):
    # Use a fresh test certificate, application, ACL and credential set on each invocation.
    sp.run(["openssl", "req", "-x509", "-nodes", "-newkey", "rsa:2048", "-subj", "/CN=127.0.0.1",
            "-addext", "subjectAltName=IP:127.0.0.1", "-days", str(days), "-out", "cert.pem", "-keyout", "key.pem"],
           check=True, cwd=root, stderr=sp.DEVNULL)
    passwords = {f"d{i:05d}": secrets.token_hex(18) for i in range(2, count, 3)}
    server_pass = secrets.token_hex(32)
    with (root / "users").open("w") as users, (root / "acl").open("w") as acl:
        print("server:" + server_pass, file=users)
        print("user server\ntopic read nexus/access/v1/+/request\ntopic write nexus/access/v1/+/response", file=acl)
        for u, password in passwords.items():
            print(f"{u}:{password}", file=users)
            print(f"user {u}\ntopic write nexus/access/v1/{u}/request\ntopic read nexus/access/v1/{u}/response", file=acl)
    sp.run(["mosquitto_passwd", "-U", "users"], cwd=root, check=True)
    return passwords, server_pass


def launch(stack, work, label, command, env, cpus, procs):
    out = stack.enter_context((work / (label+".log")).open("w"))
    p = sp.Popen(["taskset", "-c", cpus, *command], cwd=work, env=dict(env, GOMAXPROCS=str(procs)),
                 stdout=out, stderr=sp.STDOUT)
    stack.callback(stop, p)
    return p


def sqlite_snapshot(db):
    with contextlib.closing(sqlite3.connect(f"{db.as_uri()}?mode=ro", uri=True)) as conn:
        def one(q):
            return conn.execute(q).fetchone()[0]
        return {
            "journal": one("pragma journal_mode"),
            "activated": one("select count(*) from license where activated_at is not null"),
            "bound": one("select count(*) from node_license_binding where deleted_at is null"),
            "renewals": one("select count(*) from license_renewal"),
            "added_hours": one("select sum(validity_hours - 720) from license"),
            "db_and_wal_bytes": sum(p.stat().st_size for p in db.parent.glob(db.name + "*"))
        }


def security_env():
    return {"NEXUS_TRANSPORT": "proxy"}


def trial_settings(a, label):
    if label == "before":
        wire = "legacy" if a.legacy_before else ("v2" if a.baseline_v2 else "v1")
    else:
        wire = "v1" if a.candidate_v1 else "v2"
    timing = a.timing_both or (a.timing and label == "after")
    return wire, timing


def trial(a, root, pair, label, apps, passwords, server_pass):
    print(f"pair {pair} {label}", flush=True)
    wire, timing = trial_settings(a, label)
    secure, compact = wire != "legacy", wire == "v2"
    runner = apps["baseline_runner" if label == "before" else "runner"]
    with tempfile.TemporaryDirectory(prefix="nexus-ephemeral-", dir=a.work_root) as d, contextlib.ExitStack() as stack:
        work = Path(d).resolve()
        service, gateway, broker = free_ports()
        for name in ["users", "acl", "key.pem", "cert.pem"]:
            shutil.copyfile(root / name, work / name)
        env = {k: v for k, v in os.environ.items() if not k.startswith("NEXUS_")}
        env.update(SSL_CERT_FILE=str(work / "cert.pem"), GIN_MODE="release", GOMEMLIMIT="800MiB")
        (work / "broker.conf").write_text(
            f"listener {broker} 127.0.0.1\nallow_anonymous false\npassword_file users\nacl_file acl\n"
            "certfile cert.pem\nkeyfile key.pem\ntls_version tlsv1.3\nretain_available false\n"
            "persistence false\nmessage_size_limit 16384\nmax_inflight_messages 128\nconnection_messages false\n")
        b = launch(stack, work, "mqtt", ["mosquitto", "-c", "broker.conf"], env, a.broker_cpu, 1)
        ready(b, lambda: "running" in (work / "mqtt.log").read_text(), "broker")
        cfg = {"port": service, "auto_open_browser": False, "swagger_enabled": False,
               "db_list": {"default_db_name": "test", "connect_list": [
                   {"name": "test", "db_type": "sqlite", "db_path": "./fixture.db",
                    "max_open_conns": 1, "max_idle_conns": 1, "conn_max_lifetime": 30}]},
               "mqtt_access": {"enabled": True, "broker_url": f"ssl://127.0.0.1:{broker}", "username": "server"}}
        (work / "config-dev.yml").write_text(json.dumps(cfg))
        admin = secrets.token_hex(30)
        server_env = dict(env, NEXUS_ADMIN_TOKEN=admin, NEXUS_CONTROL_ENABLED="false", NEXUS_SEAT_MODE="memory",
                          NEXUS_MQTT_ACCESS_PASSWORD=server_pass, NEXUS_ACCESS_CONCURRENCY="4",
                          NEXUS_ACCESS_QUEUE_SIZE="1024", NEXUS_ACCESS_QUEUE_TIMEOUT_MS="8000")
        if secure:
            server_env.update(security_env())
        if timing:
            server_env["NEXUS_ACCESS_TIMING"] = "1"
        svc = launch(stack, work, "service", [apps[label]], server_env, a.server_cpu, 3)
        ready(svc, lambda: "MQTT access subscribed" in (work / "service.log").read_text(), "service")
        (work / "setup.json").write_text(json.dumps({
            "Admin": admin, "Devices": a.devices, "Workers": a.workers,
            "SteadyRounds": a.steady, "MixedRounds": a.mixed, "Secure": secure, "Compact": compact, "Passwords": passwords,
            "ServicePort": service, "GatewayPort": gateway, "BrokerPort": broker, "ServerPID": svc.pid,
            "Clock": os.sysconf("SC_CLK_TCK")}))
        gw = launch(stack, work, "proxy", [apps["runner"], "proxy"], env, a.proxy_cpu, 2)
        ready(gw, lambda: gateway_ready(gateway), "gateway")
        out = sp.run(["taskset", "-c", a.driver_cpu, runner], cwd=work, env=dict(env, GOMAXPROCS="3"),
                     stdout=sp.PIPE, timeout=260, check=True)
        phases = json.loads(out.stdout)
        db = sqlite_snapshot(work / "fixture.db")
        stop(svc)
        if svc.returncode or "timed out" in (work / "service.log").read_text():
            raise RuntimeError("unclean shutdown")
        valid = all(p["success"] == p["attempts"] and p["seats"] == (0 if i < 2 else a.devices)
                    for i, p in enumerate(phases))
        valid &= db["activated"] == db["bound"] == a.devices
        valid &= db["added_hours"] == db["renewals"] == a.devices // 20 * a.mixed
        record = {"pair": pair, "label": label, "wire": wire, "valid": valid, "phases": phases, "database": db}
        if timing:
            allowed = {"requests", "admitted", "opened", "processed", "queue_us", "open_us",
                       "business_us", "seal_us", "db_wait_count", "db_wait_us"}
            record["timing"] = []
            for line in (work / "service.log").read_text().splitlines():
                _, marker, fields = line.partition("access_timing ")
                if marker:
                    row = {}
                    for field in fields.split():
                        name, _, value = field.partition("=")
                        if name in allowed and value.isdecimal():
                            row[name] = int(value)
                    if set(row) == allowed:
                        record["timing"].append(row)
        return record


def parse_args(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--before", type=Path, required=True, help="baseline checkout with its own secure SDK and load driver")
    p.add_argument("--legacy-before", action="store_true", help="explicitly select the pre-security baseline for historical replay")
    p.add_argument("--candidate-v1", action="store_true", help="keep v1 on both sides of a strict comparison")
    p.add_argument("--baseline-v2", action="store_true", help="use strict v2 on both checkouts (requires v2 drivers)")
    timing = p.add_mutually_exclusive_group()
    timing.add_argument("--timing", action="store_true", help="collect numeric timing windows on the candidate only")
    timing.add_argument("--timing-both", action="store_true", help="collect numeric timing windows on both versions")
    p.add_argument("--after", type=Path, required=True, help="final Go source directory with secureaccess")
    p.add_argument("--work-root", type=Path, required=True, help="directory for disposable SQLite files")
    p.add_argument("--output", type=Path, required=True, help="new JSON file")
    p.add_argument("--devices", type=int, default=1200)
    p.add_argument("--workers", type=int, default=48)
    p.add_argument("--pairs", type=int, default=4)
    p.add_argument("--steady", type=int, default=5)
    p.add_argument("--mixed", type=int, default=3)
    p.add_argument("--server-cpu", default="0-2")
    p.add_argument("--driver-cpu", default="3-5")
    p.add_argument("--proxy-cpu", default="6-7")
    p.add_argument("--broker-cpu", default="8")
    a = p.parse_args(argv)
    if a.baseline_v2 and (a.legacy_before or a.candidate_v1):
        p.error("--baseline-v2 cannot be combined with --legacy-before or --candidate-v1")
    if a.timing_both and a.legacy_before:
        p.error("--timing-both requires two secure versions")
    if a.baseline_v2:
        # Older drivers silently ignore the Compact field in setup.json.
        for repo in (a.before, a.after):
            source = repo / "scripts/security-benchmark/secure.go"
            if not source.is_file() or "secureaccess.SealCompactRequest" not in source.read_text():
                p.error(f"--baseline-v2 requires a compact-capable driver in {repo}")
    if a.devices % 60 or a.devices < 60 or min(a.workers, a.pairs, a.steady, a.mixed) < 1:
        p.error("use a multiple of 60 devices and positive worker/round counts")
    if not a.work_root.is_dir():
        p.error("work-root must be an existing directory on the filesystem under test")
    if a.output.exists():
        p.error("output already exists")
    return a


def main():
    a = parse_args()
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="nexus-build-") as d:
        root = Path(d).resolve()
        apps = {v: root / v for v in ("before", "after", "runner")}
        build(a.before, apps["before"], ["."])
        build(a.after, apps["after"], ["."])
        # Each checkout supplies its own SDK. Keep the TLS proxy identical.
        build(a.after, apps["runner"], ["./scripts/security-benchmark"])
        if a.legacy_before:
            apps["baseline_runner"] = apps["runner"]
        else:
            apps["baseline_runner"] = root / "baseline_runner"
            build(a.before, apps["baseline_runner"], ["./scripts/security-benchmark"])
        passwords, server_pass = fixture(root, a.devices)
        result = {
            "before": revision(a.before), "after": revision(a.after),
            "binary_digest": {k: hashlib.sha256(f.read_bytes()).hexdigest() for k, f in apps.items()},
            "host": {"os": platform.system(), "machine": platform.machine(),
                     "go": sp.check_output(["go", "version"], text=True).strip(),
                     "broker": sp.run(["mosquitto", "-h"], capture_output=True, text=True).stdout.splitlines()[0],
                     "file_system": sp.check_output(["findmnt", "-n", "-o", "FSTYPE", "-T", a.work_root], text=True).strip(),
                     "model": next(line.split(":", 1)[1].strip() for line in Path("/proc/cpuinfo").read_text().splitlines()
                                   if line.startswith("model name")),
                     "cpu_time_ticks_per_second": os.sysconf("SC_CLK_TCK")},
            "params": {k: v for k, v in vars(a).items() if not isinstance(v, Path)},
            "runs": []}
        for i in range(a.pairs):
            for label in (["before", "after"] if i % 2 == 0 else ["after", "before"]):
                result["runs"].append(trial(a, root, i+1, label, apps, passwords, server_pass))
                a.output.write_text(json.dumps(result, indent=2, ensure_ascii=False)+"\n")
                time.sleep(.5)
        if not all(t["valid"] for t in result["runs"]):
            raise SystemExit("Completed with request errors or mismatched state. See output.")


if __name__ == "__main__":
    main()
