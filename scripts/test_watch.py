import io
import json
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from watch import fetch, observe


class WatchTest(unittest.TestCase):
    def test_threshold_restart_and_transitions(self):
        with tempfile.TemporaryDirectory() as tmp, redirect_stdout(io.StringIO()) as log:
            path = Path(tmp) / "state"
            def check(err=0, overload=0):
                return observe(path, lambda: {"error": err, "overload": overload}, 2)
            self.assertTrue(check(8))
            self.assertTrue(check(9))
            self.assertFalse(check(11))
            self.assertFalse(check(13))
            self.assertTrue(check())
            self.assertFalse(check(0, 2))
            def network_error():
                raise OSError("private")
            self.assertFalse(observe(path, network_error, 2))
            self.assertFalse(observe(path, network_error, 2))
            self.assertTrue(check())
            self.assertEqual([json.loads(line)["reason"] for line in log.getvalue().splitlines()],
                             ["error", "ok", "overload", "probe_failed", "ok"])
            self.assertNotIn("private", log.getvalue())
            self.assertEqual(path.stat().st_mode & 0o077, 0)

    def test_transport(self):
        for base in ["http://localhost", "https://bad@host", "https://server/?query"]:
            with self.assertRaises(ValueError):
                fetch(base, "test", None)


if __name__ == "__main__":
    unittest.main()
