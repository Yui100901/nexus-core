"""Deterministic tests for the capacity search, with no network or credentials."""
from unittest import TestCase, main

from capacity import aggregate, search


class SearchTests(TestCase):
    def test_refine_and_confirm(self):
        seen = []
        def probe(n, mode):
            seen.append((n, mode))
            return n <= 25500
        bound = search([12000, 24000, 36000, 48000], 1500, probe)
        self.assertEqual(bound["highest_confirmed"], 25500)
        self.assertEqual(bound["first_unstable"], 27000)
        self.assertEqual(seen[-3:], [(27000, "upper-repeat"), (25500, "confirm-1"), (25500, "confirm-2")])
        self.assertNotIn(48000, bound["outcomes"])

    def test_disqualify_transient(self):
        def probe(n, mode):
            return n < 24000 or (n == 24000 and mode != "confirm-2")
        bound = search([12000, 24000, 30000], 1500, probe)
        self.assertEqual(bound["highest_confirmed"], 22500)
        self.assertEqual(bound["first_unstable"], 24000)
        self.assertTrue(bound["upper_ever_passed"])

    def test_no_failure_yields_lower_bound_only(self):
        bound = search([6000, 12000], 1500, lambda n, mode: True)
        self.assertEqual(bound["highest_confirmed"], 12000)
        self.assertIsNone(bound["first_unstable"])
        self.assertEqual(bound["outcomes"][12000], [True, True, True])

    def test_no_success(self):
        bound = search([6000, 12000], 1500, lambda n, mode: False)
        self.assertEqual(bound["highest_confirmed"], 0)
        self.assertEqual(bound["first_unstable"], 1500)

    def test_global_percentiles_duration_and_errors(self):
        first = {"times_us": [100, 200, 300], "origin_ns": 1000000000, "seconds": 1,
                 "attempts": 3, "success": 3, "errors": {}, "max_gap_s": 0, "detail": {},
                 "server_peak_rss_kib": 1024, "client_cpu_ms": 30, "server_cpu_ms": 100}
        later = dict(first, origin_ns=1200000000, times_us=[10000], seconds=2, success=1, errors={"miss": 2})
        stats = aggregate([first, later])
        self.assertEqual(stats["seconds"], 2.2)
        self.assertEqual(stats["p95_ms"], 10)
        self.assertEqual(stats["p50_ms"], .2)
        self.assertEqual(stats["success"], 4)
        self.assertEqual(stats["errors"], {"miss": 2})


if __name__ == "__main__":
    main()
