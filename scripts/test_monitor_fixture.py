import json
import unittest
from collections import Counter
from datetime import datetime, timedelta, timezone

from monitor_fixture import ROUTES, block


START = datetime(2026, 1, 1, tzinfo=timezone.utc)


class MonitorFixtureTest(unittest.TestCase):
    def test_cli_routes(self):
        names = ["checkout", "pay", "search", "catalog", "profile", "cart", "orders", "lookup"]
        self.assertEqual(ROUTES.split(","), [f"{name}=POST /{name}" for name in names])

    def test_ticks_and_signals(self):
        for minute in range(-1, 10):
            for tick in ([0] if minute == -1 else [0, 1, 19, 20, 1199]):
                with self.subTest(minute=minute, tick=tick):
                    rows = block(int(START.timestamp()), minute, tick).splitlines(keepends=True)
                    self.assertEqual(len(rows), 100)
                    when = START + timedelta(minutes=minute, milliseconds=tick*50)
                    prefix = (when.isoformat(timespec="milliseconds")[:-6] + "Z stdout F ").encode()
                    observed = Counter()
                    for row in rows:
                        self.assertEqual(len(row), 160)
                        self.assertTrue(row.startswith(prefix) and row.endswith(b"\n"))
                        item = json.loads(row[len(prefix):])
                        self.assertNotIn("service", item)
                        self.assertEqual((item["message"], item["method"]), ("request.done", "POST"))
                        observed[item["path"], item["duration"], item["status"]] += 1

                    want = Counter({("/" + name, 120, 200): 15 for name in
                                    ["checkout", "pay", "catalog", "profile", "cart", "orders"]})
                    want["/search", 120, 200] = 10
                    if tick == 0:
                        want["/lookup", 2100, 200] = 1
                        want["/orders", 120, 200] -= 1
                    if minute in (1, 2):
                        want["/checkout", 2100, 200] = want.pop(("/checkout", 120, 200))
                    if minute in (2, 3):
                        want["/pay", 120, 200] -= 3
                        want["/pay", 120, 503] = 3
                    if minute == 3:
                        want["/orders", 120, 200] += want.pop(("/search", 120, 200))
                    self.assertEqual(observed, want)

    def test_out_of_range(self):
        for minute, tick in [(-1, 1), (-2, 0), (10, 0), (0, -1), (9, 1200)]:
            with self.assertRaises(ValueError):
                block(0, minute, tick)
