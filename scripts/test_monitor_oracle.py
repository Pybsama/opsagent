import unittest

from monitor_oracle import LABELS, HTTP, LATENCY, check_round, expected_minute


def report(end, first=True):
    """Build sample CLI output using a separate schedule of known transitions."""
    base = dict(sources=["cri"], ai_status="disabled", notify_status="disabled")
    routes = []
    group = dict(base, cri_routes=routes, status="incomplete", changed=False,
                 signals=[], missing=["cri"])
    for name in LABELS:
        rows = [expected_minute(i)[name] for i in range(max(-1, end-5), end)]
        latest = rows[-1]
        if latest["state"] == "idle":
            rows = []
        n = sum(r["matched"] for r in rows)
        slow = sum(r["slow_requests"] for r in rows)
        errors = sum(r["errors_5xx"] for r in rows)
        p95 = 2100 if slow else (120 if n else 0)
        p50 = 2100 if name == "lookup" or (name == "checkout" and end == 3) else 120
        v = dict(latest, matched=n, slow_requests=slow, errors_5xx=errors, p95_ms=p95,
                 history_gap=False, min_requests=10, window_minutes=5, threshold_ms=1500,
                 other_requests=(120000 if end else 100)-latest["matched"],
                 slow_rate=slow/n if n else None, error_5xx_rate=errors/n if n else None)
        sample = dict(source="cri", metrics=dict(matched=n, unknown=n, decidable=0,
                      p50_ms=p50, p95_ms=p95, p99_ms=p95, errors_5xx=errors))
        changed = end in {"lookup": (0,), "checkout": (2, 8), "pay": (3, 9),
                          "search": (4, 5)}.get(name, ())
        child = dict(base, route_label=name, status="ok", changed=first and changed,
                     stream=v, signals=[], samples=[sample] if n else None)
        if n < 10:
            child.update(status="incomplete", missing=["cri"])
        elif slow or errors:
            signal = LATENCY if slow else HTTP
            child.update(status="alert", signals=[signal])
            group["status"] = "alert"
            group["signals"].append(name + " · " + signal)
        elif child["changed"]:
            child["status"] = "recovered"
        routes.append(child)
        group["changed"] |= child["changed"]
    return group


class MonitorOracleTest(unittest.TestCase):
    def test_minutes(self):
        for i in range(-1, 10):
            rows = expected_minute(i)
            self.assertEqual(tuple(rows), LABELS)
            self.assertEqual(sum(row["matched"] for row in rows.values()), 100 if i == -1 else 120000)
            self.assertEqual(rows["lookup"]["slow_requests"], 1)
            self.assertEqual(rows["checkout"]["p95_ms"], 2100 if i in (1, 2) else 120)
            self.assertEqual(rows["pay"]["errors_5xx"], 3600 if i in (2, 3) else 0)
        self.assertEqual(expected_minute(-1)["orders"]["matched"], 14)
        self.assertEqual(expected_minute(3)["orders"]["matched"], 29999)
        self.assertEqual(expected_minute(3)["search"], dict(route_label="search", state="idle",
                         matched=0, p50_ms=0, p95_ms=0, p99_ms=0, errors_5xx=0, slow_requests=0))

    def test_first_and_repeated_reports(self):
        for end in range(11):
            for first in (True, False):
                with self.subTest(end=end, first=first):
                    check_round(report(end, first), end, first)

    def test_reject_incorrect_report(self):
        for end, route, field, wrong in [
                (0, "lookup", "status", "alert"), (2, "checkout", "signals", []),
                (3, "pay", "changed", False), (4, "search", "status", "recovered"),
                (5, "search", "status", "ok"), (8, "checkout", "status", "ok"),
                (9, "pay", "status", "ok"), (9, "lookup", "ai_status", "selected")]:
            with self.subTest(end=end, route=route, field=field), self.assertRaises(RuntimeError):
                out = report(end)
                out["cri_routes"][LABELS.index(route)][field] = wrong
                check_round(out, end, True)
        for change in [dict(status="ok"), dict(changed=True), dict(notify_status="sent"),
                       dict(usage={}), dict(cri_routes=[]), dict(signals=["unexpected"])]:
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                check_round(dict(report(10), **change), 10, True)
        with self.assertRaises(RuntimeError):
            check_round(report(8), 8, False)

    def test_reject_bad_metrics(self):
        for field, wrong in [("error_5xx_rate", float("nan")), ("slow_rate", False),
                             ("p95_ms", 2100), ("history_gap", True), ("other_requests", 0),
                             ("matched", 36000), ("errors_5xx", 3601), ("gap_reason", "truncated")]:
            with self.subTest(field=field), self.assertRaises(RuntimeError):
                out = report(3)
                out["cri_routes"][LABELS.index("pay")]["stream"][field] = wrong
                check_round(out, 3, True)
        out = report(3)
        out["cri_routes"][LABELS.index("pay")]["stream"]["error_5xx_rate"] += 1e-14
        check_round(out, 3, True)
        out["cri_routes"][LABELS.index("checkout")]["samples"][0]["metrics"]["p50_ms"] = 120
        with self.assertRaises(RuntimeError):
            check_round(out, 3, True)
