"""Step up real authenticated devices in an isolated SQLite fixture on loopback."""
import argparse
from collections import Counter
import contextlib
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import resource
import secrets
import select
import shutil
import socket
import subprocess as sp
import tempfile
import time

from run import HERE, build, fixture, gateway_ready, launch, ready, revision, sqlite_snapshot, stop

PERIOD, TTL = 60, 120
MIB = 1024**2


class Limit(Exception):
    """A driver, host or setup limit is not an online-device threshold."""


def ports(n):
    with contextlib.ExitStack() as stack:
        slots = [stack.enter_context(socket.socket()) for _ in range(n)]
        for s in slots:
            s.bind(("127.0.0.1", 0))
        return [s.getsockname()[1] for s in slots]


def host_guard(work):
    free = shutil.disk_usage(work).free
    mem = next(int(s.split()[1]) * 1024 for s in Path("/proc/meminfo").read_text().splitlines()
               if s.startswith("MemAvailable:"))
    if free < 20 * MIB or mem < 768 * MIB:
        raise Limit("host reserve reached: less than 20 MiB disk or 768 MiB RAM available")
    return {"free_disk_mib": free // MIB, "available_ram_mib": mem // MIB}


def aggregate(parts):
    samples = sorted(t for p in parts for t in p["times_us"])
    starts = [p["origin_ns"] for p in parts]
    duration = max((s - min(starts)) / 1e9 + p["seconds"] for s, p in zip(starts, parts))
    success = sum(p["success"] for p in parts)
    if success != len(samples):
        raise Limit("incomplete latency measurements")
    errors = Counter()
    for p in parts:
        errors.update(p["errors"])
    return {
        "attempts": sum(p["attempts"] for p in parts), "success": success, "errors": dict(errors),
        "seconds": round(duration, 6), "ops_s": round(success / duration, 2),
        "max_gap_s": max(p["max_gap_s"] for p in parts),
        "server_peak_rss_mib": max(p["server_peak_rss_kib"] for p in parts) / 1024,
        "driver_cpu_s": sum(p["client_cpu_ms"] for p in parts) / 1000,
        "server_cpu_s": max(p["server_cpu_ms"] for p in parts) / 1000,
        "protocol_success": {k: sum(p["detail"].get(k, {}).get("success", 0) for p in parts)
                             for k in ("https", "wss", "mqtts")},
        **{f"p{q}_ms": samples[math.ceil(len(samples) * q / 100) - 1] / 1000 if samples else None
           for q in (50, 95, 99)}}


def rpc(work, drivers, op, **fields):
    """One request per shard, with no remote command or arbitrary URL parameter."""
    msg = json.dumps(dict(Op=op, **fields)).encode() + b"\n"
    pending = {p.stdout: i for i, p in enumerate(drivers)}
    replies = [None] * len(drivers)
    for p in drivers:
        p.stdin.write(msg)
        p.stdin.flush()
    deadline = time.monotonic() + 240
    while pending:
        host_guard(work)
        if time.monotonic() > deadline:
            raise Limit(f"timed out during {op}")
        for pipe in select.select(list(pending), [], [], .5)[0]:
            raw = pipe.readline()
            if not raw:
                raise Limit(f"driver exited during {op}")
            replies[pending.pop(pipe)] = json.loads(raw)
    return replies


def search(levels, resolution, probe):
    """Screen in ascending order, refine by bisection and confirm both boundaries."""
    good, bad, seen = {0}, set(), {}
    def measure(n, kind):
        ok = probe(n, kind)
        seen.setdefault(n, []).append(ok)
        (good if ok else bad).add(n)
        return ok
    for n in levels:
        if not measure(n, "screen"):
            break
    while True:
        hi = min(bad, default=None)
        lo = max(v for v in good if hi is None or v < hi)
        if hi and hi - lo > resolution:
            measure(lo + ((hi - lo) // (2 * resolution)) * resolution, "refine")
            continue
        # Any missed window disqualifies a level. Keep contradictory data.
        if hi and len(seen[hi]) < 2:
            measure(hi, "upper-repeat")
        if lo and not (measure(lo, "confirm-1") and measure(lo, "confirm-2")):
            continue
        return {"highest_confirmed": lo, "first_unstable": hi, "outcomes": seen,
                "upper_ever_passed": bool(hi and any(seen[hi]))}


def save(a, result):
    tmp = a.output.with_suffix(a.output.suffix + ".partial")
    tmp.write_text(json.dumps(result, indent=2) + "\n")
    os.replace(tmp, a.output)


def configure(work, total, service_port, broker_port, days=1, production=False):
    """Keep the soak and capacity tests on the same TLS, broker and seat settings."""
    passwords, broker_password = fixture(work, total, days)
    env = {k: v for k, v in os.environ.items() if not k.startswith("NEXUS_")}
    env.update(SSL_CERT_FILE=str(work / "cert.pem"), GIN_MODE="release", GOMEMLIMIT="800MiB")
    (work / "broker.conf").write_text(
        f"listener {broker_port} 127.0.0.1\nallow_anonymous false\npassword_file users\nacl_file acl\n"
        "certfile cert.pem\nkeyfile key.pem\ntls_version tlsv1.3\nretain_available false\n"
        "persistence false\nmessage_size_limit 16384\nmax_inflight_messages 128\nconnection_messages false\n")
    db = work / "fixture.db"
    if production:
        data = work / "data"
        data.mkdir(mode=0o700)
        (data / "access-keys").mkdir(mode=0o700)
        db = data / "fixture.db"
    config = {"port": service_port, "auto_open_browser": False, "swagger_enabled": False,
              "db_list": {"default_db_name": "test", "connect_list": [
                  {"name": "test", "db_type": "sqlite", "db_path": str(db) if production else "./fixture.db", "max_open_conns": 1,
                   "max_idle_conns": 1, "conn_max_lifetime": 30}]},
              "mqtt_access": {"enabled": True, "broker_url": f"ssl://127.0.0.1:{broker_port}", "username": "server"}}
    (work / "config-dev.yml").write_text(json.dumps(config))
    admin = secrets.token_hex(30)
    server_env = dict(env, NEXUS_ADMIN_TOKEN=admin, NEXUS_CONTROL_ENABLED="false", NEXUS_SEAT_MODE="memory",
                      NEXUS_MQTT_ACCESS_PASSWORD=broker_password, NEXUS_TRANSPORT="proxy",
                      NEXUS_ACCESS_CONCURRENCY="4", NEXUS_ACCESS_QUEUE_SIZE="1024", NEXUS_ACCESS_QUEUE_TIMEOUT_MS="8000")
    if production:
        server_env.update(NEXUS_PRODUCTION="true", NEXUS_ACCESS_KEY_DIR=str(data / "access-keys"),
                          NEXUS_LICENSE_HMAC_FILE=str(data / "license-hmac.key"))
    return env, server_env, db, passwords


def start_clients(a, work, stack, driver, total, service_port, broker_port, gateways,
                  server, env, admin, passwords):
    drivers, proxies = [], []
    for i, port in enumerate(gateways):
        part = work / str(i)
        part.mkdir()
        for filename in ["cert.pem", "key.pem"]:
            shutil.copyfile(work / filename, part / filename)
        (part / "setup.json").write_text(json.dumps({
            "Shard": i, "Shards": a.shards, "Workers": a.workers // a.shards, "Devices": total,
            "Secure": True, "Compact": True, "Admin": admin, "Passwords": passwords,
            "ServicePort": service_port, "BrokerPort": broker_port, "GatewayPort": port,
            "ServerPID": server.pid, "Clock": os.sysconf("SC_CLK_TCK")}))
        proxy = launch(stack, part, "proxy", [driver, "proxy"], env, a.proxy_cpu, 2)
        ready(proxy, lambda: gateway_ready(port), "gateway")
        proxies.append(proxy)
        err = stack.enter_context((part / "driver.log").open("w"))
        proc = sp.Popen(["taskset", "-c", a.driver_cpu, driver, "capacity"], cwd=part,
                        env=dict(env, GOMAXPROCS="3"), stdin=sp.PIPE, stdout=sp.PIPE, stderr=err)
        stack.callback(stop, proc)
        drivers.append(proc)
    return drivers, proxies


def capacity(a, work, stack, service, driver, result):
    service_port, broker_port, *gateways = ports(2 + a.shards)
    total = a.levels[-1]
    env, server_env, db, passwords = configure(work, total, service_port, broker_port)
    broker = launch(stack, work, "mqtt", ["mosquitto", "-c", "broker.conf"], env, a.broker_cpu, 1)
    ready(broker, lambda: "running" in (work / "mqtt.log").read_text(), "broker")
    server = launch(stack, work, "service", [service], server_env, a.server_cpu, 3)
    ready(server, lambda: "MQTT access subscribed" in (work / "service.log").read_text(), "service")
    drivers, proxies = start_clients(a, work, stack, driver, total, service_port, broker_port,
                                     gateways, server, env, server_env["NEXUS_ADMIN_TOKEN"], passwords)
    profile = rpc(work, drivers[:1], "profile")[0]
    active = largest = 0
    last_start = 0

    def probe(n, kind):
        nonlocal active, largest, last_start
        result["current"] = {"devices": n, "step": kind}
        if n != active:
            print(f"preparing {n} devices", flush=True)
            prepared = rpc(work, drivers, "prepare", Devices=n, Profile=profile)
            setup = {"from": active, "to": n}
            result["preparations"].append(setup)
            for op, expected in (("connect", max(n-active, 0)), ("enroll", max(n-largest, 0))):
                parts = [p[op] for p in prepared if op in p]
                if not parts and expected == 0:
                    continue
                if parts:
                    setup[op] = aggregate(parts)
                if not parts or setup[op]["success"] != expected or setup[op]["attempts"] != expected:
                    raise Limit(f"{op} failed preparing {n} devices")
            largest = max(n, largest)
            active = n
        second = kind == "confirm-2"
        if second and not a.smoke:
            time.sleep(max(0, PERIOD - (time.monotonic() - last_start)))
        now = time.monotonic()
        stats = aggregate(rpc(work, drivers, "wave"))
        seats = rpc(work, drivers[:1], "count", Devices=n)[0]
        stats.update(devices=n, step=kind, seats=seats, period_s=round(now-last_start, 4) if second else None,
                     **host_guard(work))
        last_start = now
        stats["fd"] = {k: [len(os.listdir(f"/proc/{p.pid}/fd")) for p in ps] for k, ps in
                       {"server": [server], "broker": [broker], "drivers": drivers, "proxies": proxies}.items()}
        stats["db_and_wal_mib"] = sum(p.stat().st_size for p in work.glob("fixture.db*")) / MIB
        stats["ok"] = (stats["attempts"] == stats["success"] == n and stats["seconds"] <= PERIOD
                       and all(v == n//3 for v in stats["protocol_success"].values())
                       and all(seats[k] == n for k in ("nodes", "licenses", "devices"))
                       and (not second or stats["max_gap_s"] < TTL))
        result["waves"].append(stats)
        save(a, result)
        print(f"{kind} {n}: {stats['success']} replies in {stats['seconds']:.3f}s, "
              f"{seats['devices']} active seats, {stats['ops_s']} ops/s, pass={stats['ok']}", flush=True)
        return stats["ok"]

    bound = search(a.levels, a.resolution, probe)
    result.pop("current", None)
    result["database"] = sqlite_snapshot(db)
    if not result["database"]["bound"] == result["database"]["activated"] == largest:
        raise Limit("inconsistent binding or activation counts")
    for p in drivers:
        p.stdin.close()
        if p.wait(timeout=15):
            raise Limit("driver exit failed")
    stop(server)
    if server.returncode or "timed out" in (work / "service.log").read_text():
        raise Limit("unclean service shutdown")
    if not a.smoke:
        result["capacity"] = bound


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--repo", type=Path, default=HERE.parents[1])
    p.add_argument("--work-root", type=Path, required=True)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--levels", default="6000,12000,18000,24000,30000,36000,42000,48000")
    p.add_argument("--workers", type=int, default=48)
    p.add_argument("--shards", type=int, default=3)
    p.add_argument("--resolution", type=int, default=1500)
    p.add_argument("--smoke", action="store_true", help="skip period wait, produce no capacity estimate")
    p.add_argument("--server-cpu", default="0-2")
    p.add_argument("--driver-cpu", default="3-5")
    p.add_argument("--proxy-cpu", default="6-7")
    p.add_argument("--broker-cpu", default="8")
    a = p.parse_args()
    a.levels = [int(n) for n in a.levels.split(",")]
    if not a.work_root.is_dir() or a.output.exists() or a.output.with_suffix(a.output.suffix+".partial").exists():
        p.error("expected a work directory and unused output path")
    if not (a.shards >= 1 and a.workers >= a.shards and a.workers % a.shards == 0
            and a.resolution >= 3 * a.shards and a.resolution % 3 == 0 and a.levels == sorted(set(a.levels))
            and all(n > 0 and not n % a.resolution for n in a.levels)):
        p.error("use ascending multiples of resolution, whole triplets and equal worker allocation")
    fds = resource.getrlimit(resource.RLIMIT_NOFILE)[0]
    volume = max(a.levels[-1] // 3, 2 * math.ceil(a.levels[-1] / a.shards / 3))
    if fds != resource.RLIM_INFINITY and volume + a.workers + 256 >= fds:
        p.error("insufficient file descriptors for this range and shard count")
    os.umask(0o077)
    host_guard(a.work_root)
    with tempfile.TemporaryDirectory(prefix="nexus-capacity-build-") as tmp:
        service, driver = Path(tmp) / "service", Path(tmp) / "driver"
        build(a.repo, service, ["."])
        build(a.repo, driver, [HERE / f for f in ("driver.go", "secure.go", "capacity.go")])
        result = {"revision": revision(a.repo), "file_limit": fds, "period_s": PERIOD, "ttl_s": TTL,
                  "host": platform.platform(), "go": sp.check_output(["go", "version"], text=True).strip(),
                  "mosquitto": sp.run(["mosquitto", "-h"], capture_output=True, text=True).stdout.splitlines()[0],
                  "file_system": sp.check_output(["findmnt","-n","-o","FSTYPE","-T",a.work_root], text=True).strip(),
                  "params": {k: v for k, v in vars(a).items() if not isinstance(v, Path)},
                  "binary_sha256": {x.name: hashlib.sha256(x.read_bytes()).hexdigest() for x in (service, driver)},
                  "preparations": [], "waves": []}
        try:
            with tempfile.TemporaryDirectory(prefix="nexus-steps-", dir=a.work_root) as td, contextlib.ExitStack() as stack:
                capacity(a, Path(td).resolve(), stack, service, driver, result)
            result["complete"] = True
        except (Limit, sp.SubprocessError, OSError, RuntimeError) as exc:
            result.update(complete=False, stopped=str(exc))
            raise SystemExit(str(exc))
        finally:
            save(a, result)


if __name__ == "__main__":
    main()
