from datetime import datetime, timezone
import json
import unittest
from unittest.mock import patch

from monitor_fixture import block
from monitor_acceptance import Audit, check_restart, report_end, tick_block
from test_monitor_cycles import START, repeated_report, trend


def sample(end, first=True):
    report = repeated_report(end, first)
    stamp = datetime.fromtimestamp(START + 60 * end, timezone.utc).isoformat().replace("+00:00", "Z")
    for route in report["cri_routes"]:
        route["stream"].update(backlog_bytes=0, pending_files=0)
        for item in route["samples"] or []:
            item["end"] = stamp
    return report


class SoakMonitorTest(unittest.TestCase):
    def test_cycle_rollover_preserves_utc_without_reseeding(self):
        for minute in (0, 9, 10, 11, 59, 60, 119):
            for tick in (0, 1199):
                data = tick_block(START, minute * 1200 + tick)
                self.assertEqual(data, block(START + 600 * (minute // 10), minute % 10, tick))
                self.assertEqual(data.count(b'"/lookup"'), int(tick == 0))
        self.assertTrue(tick_block(START, 12000).startswith(b"2026-01-01T00:10:00.000Z"))
        self.assertTrue(tick_block(START, 144000-1).startswith(b"2026-01-01T01:59:59.950Z"))

    def test_report_boundaries(self):
        self.assertEqual(report_end(sample(120), START, 120), 120)
        with self.assertRaises(RuntimeError):
            report_end(sample(61), START, 60)
        report = sample(0)
        report["cri_routes"][1]["samples"][0]["end"] = "2026-01-01T00:01:00Z"
        with self.assertRaisesRegex(RuntimeError, "different minute"):
            report_end(report, START, 60)

    def test_synthetic_reports_and_saved_history(self):
        audit = Audit(START, 120)
        history = []
        for end in range(121):
            first = sample(end)
            if first["changed"]:
                history.insert(0, first)
            points = trend(end)
            snapshot = dict(latest=first, incidents=history, cri_trend=points)
            audit.accept(first, snapshot, end * 60000)
            if end in (0, 10, 11, 59, 60, 61, 120):
                repeated = sample(end, False)
                audit.accept(repeated, dict(snapshot, latest=repeated), end * 60000 + 5000)
            if end in (60, 120):
                self.assertEqual(len(audit.trend), 60)
                self.assertEqual(len(audit.transitions), 37 if end == 60 else 73)
        self.assertEqual(audit.rounds[-1], [7205000, 120, 0, 0])

    def test_reject_divergent_dashboard_and_skipped_minutes(self):
        first = sample(0)
        seen = dict(latest=first, incidents=[first], cri_trend=trend(0))
        for override in (dict(latest={}), dict(incidents=[]), dict(cri_trend=[])):
            with self.assertRaises(RuntimeError):
                Audit(START, 60).accept(first, dict(seen, **override), 0)
        with self.assertRaisesRegex(RuntimeError, "missed"):
            Audit(START, 60).accept(sample(1), seen, 0)
        first["cri_routes"][1]["stream"]["backlog_bytes"] = 160
        with self.assertRaisesRegex(RuntimeError, "different reader"):
            Audit(START, 60).accept(first, seen, 0)

    @patch("monitor_acceptance.dashboard")
    @patch("monitor_acceptance.subprocess")
    def test_restart_checks_singleton_and_readonly_dashboard(self, proc, fetch):
        audit = Audit(START, 60)
        audit.trend = trend(60)
        audit.incidents = [sample(59)]
        proc.run.return_value.returncode = 1
        proc.run.return_value.stdout = json.dumps(sample(60, False))
        proc.Popen.return_value.poll.return_value = None
        fetch.return_value = dict(cri_trend=audit.trend, incidents=audit.incidents)
        check_restart(["opsagent"], "history.db", 8080, audit)
        self.assertEqual(proc.run.call_args.args[0][-1], "--once")
        fetch.return_value = dict(cri_trend=audit.trend, incidents=[])
        with self.assertRaisesRegex(RuntimeError, "restart changed history"):
            check_restart(["opsagent"], "history.db", 8080, audit)


def fragment(end):
    report = sample(end)
    report.update(status="incomplete", changed=True, signals=[])
    points = trend(end)
    for row, point in zip(report["cri_routes"], points[-1]["routes"]):
        row.update(status="incomplete", changed=True, samples=None, signals=[], missing=["cri"])
        row["stream"].update(state="partial", matched=0, slow_requests=0, errors_5xx=0,
                             p95_ms=0, slow_rate=None, error_5xx_rate=None, backlog_bytes=96,
                             other_requests=0)
        point.update(state="partial", matched=0, slow_requests=0, errors_5xx=0,
                     p50_ms=0, p95_ms=0, p99_ms=0)
    return report, points


class PartialSnapshotTest(unittest.TestCase):
    def interrupted(self, end=47):
        audit = Audit(START, 60)
        audit.last = end - 1  # Start with the previous minute already validated.
        partial, points = fragment(end)
        audit.accept(partial, dict(latest=partial, incidents=[partial], cri_trend=points), 1000)
        self.assertEqual(audit.last, end - 1)
        return audit, partial

    def test_must_reconcile_the_interrupted_window(self):
        for end in (0, 2, 4, 47, 60):
            audit, partial = self.interrupted(end)
            resumed = sample(end)
            resumed["changed"] = True
            for row in resumed["cri_routes"]:
                row["changed"] = True
                if row["status"] == "ok":
                    row["status"] = "recovered"
            audit.accept(resumed, dict(latest=resumed, incidents=[resumed, partial],
                                       cri_trend=trend(end)), 6000)
            self.assertEqual(audit.last, end)
            self.assertEqual(audit.rounds, [[1000, end, 96, 0], [6000, end, 0, 0]])

    def test_partial_inside_a_previously_checked_minute(self):
        audit = Audit(START, 60)
        initial = sample(0)
        audit.accept(initial, dict(latest=initial, incidents=[initial], cri_trend=trend(0)), 0)
        partial, points = fragment(0)
        audit.accept(partial, dict(latest=partial, incidents=[partial, initial], cri_trend=points), 5000)
        resumed = sample(1)
        resumed["changed"] = True
        for r in resumed["cri_routes"]:
            r["changed"] = True
            if r["status"] == "ok":
                r["status"] = "recovered"
        audit.accept(resumed, dict(latest=resumed, incidents=[resumed, partial, initial],
                                    cri_trend=trend(1)), 10000)
        self.assertEqual(audit.partial_rounds, [1])
        self.assertEqual(len(audit.transitions), 17)
        alert = sample(2)
        audit.accept(alert, dict(latest=alert, incidents=[alert, resumed, partial, initial],
                                  cri_trend=trend(2)), 15000)
        self.assertEqual(len(audit.transitions), 18)

    def test_reject_false_partial_and_bad_progress(self):
        for key, value in (("backlog_bytes", 0), ("backlog_bytes", 160), ("pending_files", 1),
                           ("matched", 1), ("history_gap", True), ("state", "unavailable")):
            partial, points = fragment(0)
            for row in partial["cri_routes"]:
                row["stream"][key] = value
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                Audit(START, 60).accept(partial, dict(latest=partial, incidents=[partial],
                                                     cri_trend=points), 1000)
        partial, points = fragment(0)
        with self.assertRaises(RuntimeError):
            Audit(START, 60).accept(partial, dict(latest=partial, incidents=[partial],
                                                 cri_trend=trend(0)), 1000)

    def test_reject_persistent_partial_and_missing_recovery(self):
        audit, partial = self.interrupted()
        with self.assertRaises(RuntimeError):
            audit.accept(partial, dict(latest=partial, incidents=[partial],
                                       cri_trend=fragment(47)[1]), 6000)
        for end in (47, 48):
            normal = sample(end)
            with self.assertRaises(RuntimeError):
                audit.accept(normal, dict(latest=normal, incidents=[partial],
                                          cri_trend=trend(end)), 6000)
