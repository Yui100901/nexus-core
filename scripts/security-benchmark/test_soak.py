"""No real sockets needed for the soak schedule and acceptance checks."""
import contextlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from soak import main, measurements, parse, renewal_count, valid_state


class SoakTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.output = Path(directory.name)/"measurements.jsonl"
        self.args = ["--work-root", directory.name, "--output", str(self.output)]

    @patch("soak.resource.getrlimit", return_value=(16384, 16384))
    def test_real_time_plans(self, _):
        for n, minutes, count in [(10000, 4320, 2160000), (30000, 1440, 2160000)]:
            a = parse(self.args + ["--production", "--minutes", str(minutes), "--devices", str(n)])
            self.assertEqual(a.period, 60)
            self.assertEqual(sum(renewal_count(n, i) for i in range(minutes+1)), count)

    def test_invalid_schedule(self):
        for case in [["--minutes", "0"], ["--period", "0"], ["--period", "61"],
                     ["--minutes", "1", "--faults"], ["--workers", "5", "--shards", "2"]]:
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                parse(self.args + case)

    def test_each_device_renewed_once_per_twenty_waves(self):
        for n in (20, 61, 10000):
            self.assertEqual(renewal_count(n, 0), 0)
            for seq in range(1, 42):
                self.assertEqual(renewal_count(n, seq), sum((i+seq)%20 == 0 for i in range(n)))

    def test_failed_or_misrouted_requests_and_no_secret_in_report(self):
        detail = {p: {"success": n} for p, n in zip(("https", "wss", "mqtts", "renew"), (34, 33, 33, 5))}
        part = {"times_us": [100]*105, "origin_ns": 0, "seconds": 1, "attempts": 105, "success": 105,
                "errors": {}, "max_gap_s": 60, "detail": detail, "server_peak_rss_kib": 1024,
                "client_cpu_ms": 30, "server_cpu_ms": 100}
        self.assertTrue(measurements([part], 100, 5)["ok"])
        detail["renew"]["success"] = 4
        self.assertFalse(measurements([part], 100, 5)["ok"])
        detail["renew"]["success"] = 5
        detail["wss"]["success"] = 32
        self.assertFalse(measurements([part], 100, 5)["ok"])
        stats = measurements([dict(part, errors={"sensitive text": 1})], 100, 5)
        self.assertNotIn("sensitive", json.dumps(stats))

    def test_invalid_seats_or_database_are_failures(self):
        db = {"journal": "wal", "activated": 60, "bound": 60, "renewals": 3, "added_hours": 3}
        seats = dict(all=60, nodes=60, devices=60, licenses=60)
        self.assertTrue(valid_state(db, seats, 60, 3))
        for key in db:
            self.assertFalse(valid_state({**db, key: 0}, seats, 60, 3))
        for key in seats:
            self.assertFalse(valid_state(db, {**seats, key: 0}, 60, 3))

    def test_interruption_cannot_report_complete_or_overwrite(self):
        with (patch("sys.argv", ["soak.py", *self.args]), patch("soak.signal.signal"),
              patch("soak.os.umask"), patch("soak.host_guard", side_effect=KeyboardInterrupt),
              self.assertRaises(SystemExit)):
            main()
        self.assertFalse(json.loads(self.output.read_text())["complete"])
        with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
            parse(self.args)


if __name__ == "__main__":
    unittest.main()
