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
