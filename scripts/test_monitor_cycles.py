from datetime import datetime, timezone
import unittest

from monitor_oracle import LABELS, check_round, check_trend, expected_events, expected_minute
from test_monitor_oracle import report


def repeated_report(end, first):
    """Reuse the short-run fixture, adding full preceding minutes at wraparound."""
    phase = (end - 1) % 10 + 1 if end else 0
    out = report(phase, first)
    if end <= 10 or phase >= 5:
        return out
    for row in out["cri_routes"]:
        name, v = row["route_label"], row["stream"]
        if v["state"] == "idle":
            continue
        # The four possible prior-cycle minutes all have normal traffic.
        n = {"lookup": 5, "search": 60000, "orders": 89995}.get(name, 90000)
        if name == "orders" and phase == 4:
            n += 12000
        if name == "lookup":
            v["slow_requests"] = 5
        v.update(matched=n, slow_rate=v["slow_requests"]/n, error_5xx_rate=v["errors_5xx"]/n)
        row["samples"][0]["metrics"].update(matched=n, unknown=n, p50_ms=2100 if name == "lookup" else 120)
    return out


START = 1767225600


def trend(end):
    points = []
    for i in range(end + 1):
        stamp = datetime.fromtimestamp(START + i*60, timezone.utc).isoformat().replace("+00:00", "Z")
        points.append(dict(end=stamp, routes=list(expected_minute(i-1).values())))
    return points[-60:]


class SoakOracleTest(unittest.TestCase):
    def test_full_schedule(self):
        changes = 0
        for end in range(121):
            with self.subTest(end=end):
                new = repeated_report(end, True)
                check_round(new, end, True)
                check_round(repeated_report(end, False), end, False)
                changes += new["changed"]
                self.assertEqual(expected_events(end), changes)
        self.assertEqual(changes, 73)

    def test_cross_cycle_populations_and_recovery(self):
        self.assertEqual(expected_minute(10), expected_minute(0))
        self.assertEqual(expected_minute(119), expected_minute(9))
        self.assertNotEqual(expected_minute(9), expected_minute(-1))
        with self.assertRaises(RuntimeError):
            check_round(report(1), 11, True)
        with self.assertRaises(RuntimeError):
            check_round(repeated_report(118, True), 118, False)
        out = repeated_report(113, True)
        out["cri_routes"][LABELS.index("checkout")]["samples"][0]["metrics"]["p50_ms"] = 2100
        with self.assertRaises(RuntimeError):
            check_round(out, 113, True)

    def test_reject_unexpected_effects_and_wrong_signals(self):
        for change in (dict(usage={}), dict(changed=False), dict(signals=[]), dict(notify_status="sent")):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                check_round(dict(repeated_report(42, True), **change), 42, True)
        for key, val in (("slow_rate", float("nan")), ("history_gap", True), ("gap_reason", "truncated")):
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                out = repeated_report(70, False)
                out["cri_routes"][0]["stream"][key] = val
                check_round(out, 70, False)

    def test_trend_eviction(self):
        for end in (0, 1, 59, 60, 61, 120):
            check_trend(trend(end), START, end)
        old, latest = trend(119), trend(120)
        self.assertEqual(len(latest), 60)
        self.assertEqual(latest[0]["end"], "2026-01-01T01:01:00Z")
        for bad in (old, latest[1:], [old[0]] + latest, list(reversed(latest))):
            with self.assertRaises(RuntimeError):
                check_trend(bad, START, 120)
        latest[0]["routes"][0]["matched"] += 1
        with self.assertRaises(RuntimeError):
            check_trend(latest, START, 120)

    def test_bounds(self):
        for minute in (-2, 120, False):
            with self.assertRaises(ValueError):
                expected_minute(minute)
        for end in (-1, 121, 10.0):
            with self.assertRaises(ValueError):
                expected_events(end)
