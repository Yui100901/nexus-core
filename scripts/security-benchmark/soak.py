"""Real-time signed heartbeats, renewals and restart drills in a disposable local fixture."""
import argparse
import contextlib
import hashlib
import json
import math
import os
from pathlib import Path
import resource
import signal
import subprocess as sp
import tempfile
import threading
import time

from capacity import (Limit, TTL, aggregate, configure, host_guard, ports, rpc, start_clients)
from run import HERE, build, gateway_ready, launch, ready, revision, sqlite_snapshot, stop


def check(condition, message):
    if not condition:
        raise Limit(message)


def measurements(parts, n, renewals=0):
    stats = aggregate(parts)
    # Never persist an error string received over a transport.
    errors = stats.pop("errors")
    stats["renewed"] = sum(p["detail"].get("renew", {}).get("success", 0) for p in parts)
    stats["ok"] = (not errors and stats["attempts"] == stats["success"] == n + renewals
                   and stats["renewed"] == renewals
                   and stats["protocol_success"] == {"https": (n+2)//3, "wss": (n+1)//3, "mqtts": n//3})
    return stats


def renewal_count(devices, sequence):
    return (devices+(sequence-1)%20)//20 if sequence else 0


def valid_state(db, seats, n, renewals):
    return (db["journal"] == "wal" and db["bound"] == db["activated"] == n
            and db["added_hours"] == db["renewals"] == renewals
            and all(seats[k] == n for k in ("all", "devices", "licenses", "nodes")))


def start_server(stack, work, service, env, cpus, port):
    # Drain access logs continuously. A multi-day run must not retain per-request
    # logs in RAM or on disk. Only signal subscription and shutdown outcomes.
    proc = sp.Popen(["taskset", "-c", cpus, service], cwd=work,
                    env=dict(env, GOMAXPROCS="3"), stdout=sp.PIPE, stderr=sp.STDOUT)
    subscribed, timeout = threading.Event(), threading.Event()

    def drain():
        with proc.stdout:
            for line in iter(lambda: proc.stdout.readline(16384), b""):
                if b"MQTT access subscribed" in line:
                    subscribed.set()
                if b"shutdown timed out" in line or b"forced to shutdown" in line:
                    timeout.set()

    thread = threading.Thread(target=drain, daemon=True)
    thread.start()
    stack.callback(thread.join, 3)
    stack.callback(stop, proc)
    ready(proc, lambda: subscribed.is_set() and gateway_ready(port), "server")
    return proc, subscribed, timeout, thread


def crash(proc):
    check(proc.poll() is None, "fixture process exited before restart drill")
    proc.kill()
    check(proc.wait(10) == -signal.SIGKILL, "unexpected status in restart drill")


def run(a, work, stack, service, driver, emit):
    server_port, broker_port, *gateways = ports(2+a.shards)
    n = a.devices
    env, server_env, db, passwords = configure(work, n, server_port, broker_port,
                                               math.ceil(a.minutes/1440)+1, a.production)

    def broker_start():
        b = launch(stack, work, "mqtt", ["mosquitto", "-c", "broker.conf"], env, a.broker_cpu, 1)
        ready(b, lambda: "running" in (work / "mqtt.log").read_text(), "broker")
        return b

    broker = broker_start()
    if a.production:
        sp.run([service, "--init-production"], env=server_env, cwd=work, timeout=30,
               stdout=sp.DEVNULL, stderr=sp.STDOUT, check=True)
        check(db.is_file(), "production initialization did not create the expected database")
    server, subscribed, timeout, thread = start_server(stack, work, service, server_env, a.server_cpu, server_port)
    drivers, proxies = start_clients(a, work, stack, driver, n, server_port, broker_port,
                                     gateways, server, env, server_env["NEXUS_ADMIN_TOKEN"], passwords)
    profile = rpc(work, drivers[:1], "profile")[0]
    prepared = rpc(work, drivers, "prepare", Devices=n, Profile=profile)
    for op in ("connect", "enroll"):
        check(all(op in p for p in prepared), "incomplete preparation")
        stats = measurements([p[op] for p in prepared], n)
        emit(op, **stats)
        check(stats["ok"], "device preparation failed")
    check(rpc(work, drivers[:1], "count", Devices=n)[0]["all"] == 0, "seat before first heartbeat")

    rounds = a.minutes*60//a.period
    faults = {1: "broker", 1+rounds//2: "server"} if a.faults else {}
    renewals = 0
    start = time.monotonic()
    for seq in range(rounds+1):
        fault = faults.get(seq)
        if fault:
            emit("fault", target=fault, wave=seq)
            interrupted = time.monotonic()
            if fault == "broker":
                subscribed.clear()
                crash(broker)
                broker = broker_start()
                ready(server, subscribed.is_set, "broker resubscription")
            else:
                crash(server)
                server, subscribed, timeout, thread = start_server(stack, work, service, server_env, a.server_cpu, server_port)
                check(rpc(work, drivers[:1], "count", Devices=n)[0]["all"] == 0,
                      "expected empty in-memory seats after server restart")
            stats = measurements(rpc(work, drivers, "reconnect", ServerPID=server.pid), n)
            emit("reconnect", target=fault, wave=seq, recovery_s=time.monotonic()-interrupted, **stats)
            check(stats["ok"], "reconnect failed")

        due = start+seq*a.period
        time.sleep(max(0, due-time.monotonic()))
        began = time.monotonic()
        added = renewal_count(n, seq)
        renewals += added
        stats = measurements(rpc(work, drivers, "soak", Sequence=seq), n, added)
        seats = rpc(work, drivers[:1], "count", Devices=n)[0]
        snapshot = sqlite_snapshot(db)
        on_time = time.monotonic() <= due+a.period
        stats["ok"] &= on_time and stats["max_gap_s"] < TTL and valid_state(snapshot, seats, n, renewals)
        fds = {k: [len(os.listdir(f"/proc/{p.pid}/fd")) for p in ps] for k, ps in
               {"server": [server], "broker": [broker], "proxies": proxies, "drivers": drivers}.items()}
        emit("heartbeat", wave=seq, after_restart=fault, start_lag_s=began-due, on_time=on_time,
             seats=seats, database=snapshot, fd=fds, **host_guard(work), **stats)
        check(stats["ok"], "heartbeat, renewal, timing or state check failed")

    elapsed = time.monotonic()-start
    check(elapsed >= a.minutes*60, "elapsed time shorter than requested")
    for p in drivers:
        p.stdin.close()
        check(p.wait(15) == 0, "driver shutdown failed")
    stop(server)
    thread.join(3)
    check(server.returncode == 0 and not timeout.is_set() and not thread.is_alive(), "server shutdown failed")
    return dict(elapsed_s=elapsed, heartbeats=n*(rounds+1), renewals=renewals, waves=rounds+1,
                reconnections=n*len(faults))


def parse(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--work-root", type=Path, required=True)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--minutes", type=int, default=3)
    p.add_argument("--period", type=int, default=60)
    p.add_argument("--devices", type=int, default=120)
    p.add_argument("--workers", type=int, default=48)
    p.add_argument("--shards", type=int, default=3)
    p.add_argument("--faults", action="store_true")
    p.add_argument("--production", action="store_true")
    p.add_argument("--server-cpu", default="0-2")
    p.add_argument("--driver-cpu", default="3-5")
    p.add_argument("--proxy-cpu", default="6-7")
    p.add_argument("--broker-cpu", default="8")
    a = p.parse_args(argv)
    if not a.work_root.is_dir() or a.output.exists():
        p.error("provide an existing working directory and an unused output path")
    if not (1 <= a.minutes <= 10080 and 1 <= a.period <= 60 and a.minutes*60 % a.period == 0):
        p.error("use 1–10080 minutes and a period of 1–60 seconds dividing the duration")
    if a.faults and a.minutes*60//a.period < 2:
        p.error("faults require two or more intervals")
    if not (1 <= a.shards <= a.workers <= 1024 and a.workers % a.shards == 0
            and max(20, 3*a.shards) <= a.devices <= 48000):
        p.error("check devices (20–48000), workers and shard distribution")
    fds = resource.getrlimit(resource.RLIMIT_NOFILE)[0]
    required = max(math.ceil(a.devices/3), 2*math.ceil(a.devices/a.shards/3))+a.workers+256
    if fds != resource.RLIM_INFINITY and fds <= required:
        p.error("insufficient file descriptors")
    return a


def interrupt(*_):
    raise KeyboardInterrupt


def main():
    a = parse()
    os.umask(0o077)
    signal.signal(signal.SIGTERM, interrupt)
    with a.output.open("x") as out:
        def emit(kind, **values):
            print(json.dumps({"event": kind, "unix": time.time(), **values}), file=out, flush=True)
            os.fsync(out.fileno())

        try:
            host_guard(a.work_root)
            repo = HERE.parents[1]
            with tempfile.TemporaryDirectory(prefix="nexus-soak-build-") as tmp:
                service, driver = Path(tmp)/"service", Path(tmp)/"driver"
                build(repo, service, ["."])
                build(repo, driver, [HERE/f for f in ("driver.go", "secure.go", "capacity.go")])
                emit("plan", revision=revision(repo), service_sha256=hashlib.sha256(service.read_bytes()).hexdigest(),
                     params={k: v for k, v in vars(a).items() if not isinstance(v, Path)})
                with (tempfile.TemporaryDirectory(prefix="nexus-soak-", dir=a.work_root) as d,
                      contextlib.ExitStack() as stack):
                    result = run(a, Path(d).resolve(), stack, service, driver, emit)
        except (Exception, KeyboardInterrupt) as exc:
            # Do not echo command lines, transport errors or exception payloads.
            reason = str(exc) if isinstance(exc, Limit) else type(exc).__name__
            emit("final", complete=False, reason=reason)
            raise SystemExit(f"soak stopped: {reason}") from None
        emit("final", complete=True, **result)


if __name__ == "__main__":
    main()
