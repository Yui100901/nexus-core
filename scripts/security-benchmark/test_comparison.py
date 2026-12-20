"""Exercise benchmark controls and report generation without running a server."""
from contextlib import redirect_stderr
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, main

import analyze
from run import HERE, parse_args, trial_settings


class ComparisonTests(TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name)
        self.output = self.work / "result.json"
        self.repo = HERE.parents[1]

    def settings(self, *args, before=None):
        a = parse_args(["--before", str(before or self.repo), "--after", str(self.repo),
                        "--work-root", str(self.work), "--output", str(self.output), *args])
        return [trial_settings(a, side) for side in ("before", "after")]

    def test_strict_v2(self):
        self.assertEqual(self.settings("--baseline-v2"), [("v2", False), ("v2", False)])
        self.assertEqual(self.settings("--baseline-v2", "--timing-both"), [("v2", True), ("v2", True)])

    def test_historical_comparisons(self):
        self.assertEqual(self.settings("--timing"), [("v1", False), ("v2", True)])
        self.assertEqual(self.settings("--candidate-v1"), [("v1", False), ("v1", False)])
        self.assertEqual(self.settings("--legacy-before", "--candidate-v1"), [("legacy", False), ("v1", False)])

    def test_incompatible_settings(self):
        for args in [("--legacy-before", "--baseline-v2"), ("--baseline-v2", "--candidate-v1"),
                     ("--timing", "--timing-both"), ("--timing-both", "--legacy-before")]:
            with self.subTest(args=args), redirect_stderr(StringIO()), self.assertRaises(SystemExit):
                self.settings(*args)

    def test_old_driver_cannot_silently_ignore_v2(self):
        source = self.work / "scripts/security-benchmark/secure.go"
        source.parent.mkdir(parents=True)
        source.write_text("seal := secureaccess.SealRequest\n")
        with redirect_stderr(StringIO()), self.assertRaises(SystemExit):
            self.settings("--baseline-v2", before=self.work)

    def test_renewal_and_wire_reporting(self):
        params = dict(pairs=1, devices=60, steady=1, mixed=1, workers=6, server_cpu="0", driver_cpu="1",
                      proxy_cpu="2", broker_cpu="3", legacy_before=False, candidate_v1=False)
        host = dict.fromkeys(("os", "machine", "model", "go", "broker", "file_system"), "test")
        data = dict(params=params, before="abc", after="def", host=host, runs=[])
        for label, elapsed in (("before", 1), ("after", .5)):
            detail = dict(https={}, wss={}, mqtts={}, heartbeat={},
                          renew=dict(success=3, attempts=3, p50_ms=4, p95_ms=8, p99_ms=9))
            phases = [dict(name=k, attempts=60, success=60, seconds=elapsed, successful_ops_s=60/elapsed,
                           detail=detail, seats=60, client_cpu_ms=7, server_cpu_ms=10, server_peak_rss_kib=512)
                      for k in analyze.PHASES]
            db = dict(activated=60, bound=60, renewals=3, added_hours=3)
            data["runs"].append(dict(label=label, pair=1, phases=phases, database=db, valid=True))
        self.output.write_text(json.dumps(data))
        self.assertIn("基线使用严格认证 v1，候选版使用严格认证 v2", analyze.generate(self.output))
        params.update(baseline_v2=True, timing_both=True)
        self.output.write_text(json.dumps(data))
        report = analyze.generate(self.output)
        self.assertIn("基线使用严格认证 v2，候选版使用严格认证 v2", report)
        self.assertIn("双方已开启接入计时", report)
        self.assertIn("| 3.00 → 6.00 | 4.00 → 4.00 | 8.00 → 8.00 | 9.00 → 9.00 |", report)


if __name__ == "__main__":
    main()
