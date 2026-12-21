"""Run periodically. Emit one JSON alert on a state change and nonzero while unhealthy."""
import argparse
import http.client
import json
import os
from pathlib import Path
import ssl
import tempfile
from urllib.parse import urlsplit


def fetch(url, token, context):
    target = urlsplit(url)
    if target.scheme != "https" or not target.hostname or target.username is not None or target.query or target.fragment:
        raise ValueError("expected an HTTPS base URL")
    if not token:
        raise ValueError("missing credentials")
    def request(path):
        conn = http.client.HTTPSConnection(target.hostname, target.port, timeout=5, context=context)
        try:
            conn.request("GET", target.path.rstrip("/") + path, headers={"Authorization": "Bearer " + token})
            res = conn.getresponse()
            body = res.read(65537)
            if res.status != 200 or len(body) > 65536:
                raise ValueError("unhealthy endpoint")
            return body
        finally:
            conn.close()
    if json.loads(request("/readyz"))["data"]["status"] != "ready":
        raise ValueError("database not ready")
    values = {}
    for line in request("/metrics").decode().splitlines():
        if line.startswith("nexus_access_total{"):
            key, number = line.split()
            values[key] = int(number)
    return {k: values['nexus_access_total{result="' + k + '"}'] for k in ("overload", "error")}


def evaluate(previous, counters, threshold):
    if counters is None:
        return "probe_failed"
    for name in ("error", "overload"):
        old = previous.get("counters", {}).get(name, counters[name])
        # Restart resets the counters. Do not compare absolute counts across boots.
        if counters[name] - old >= threshold:
            return name
    return "ok"


def observe(state, probe, threshold):
    previous = json.loads(state.read_text()) if state.exists() else {}
    try:
        counters = probe()
    except (OSError, ValueError, KeyError, TypeError, http.client.HTTPException):
        counters = None
    status = evaluate(previous, counters, threshold)
    snapshot = {"status": status, "counters": counters if counters is not None else previous.get("counters", {})}
    with tempfile.NamedTemporaryFile("w", dir=state.parent, delete=False) as out:
        json.dump(snapshot, out)
    os.replace(out.name, state)
    if previous.get("status", "ok") != status:
        print(json.dumps({"source": "nexus", "event": "recovered" if status == "ok" else "alert", "reason": status}))
    return status == "ok"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True, help="HTTPS management API base")
    parser.add_argument("--state", required=True, type=Path)
    parser.add_argument("--threshold", type=int, default=1)
    parser.add_argument("--ca")
    args = parser.parse_args()
    if args.threshold < 1:
        parser.error("threshold must be positive")
    ctx = ssl.create_default_context(cafile=args.ca)
    def sample():
        return fetch(args.base, os.environ.get("NEXUS_MONITOR_TOKEN"), ctx)
    raise SystemExit(0 if observe(args.state, sample, args.threshold) else 1)
