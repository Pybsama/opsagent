import io
import json
import unittest

from tail_soak import Audit, BLOCK, WIDTH, block, complete_lines, event_ns, rotation_plan, stamp, summarize


class SoakTest(unittest.TestCase):
    def test_rotation_schedule(self):
        self.assertEqual(rotation_plan(20), [7])
        for hours in (1, 2):
            seconds = hours * 3600
            with self.subTest(hours=hours):
                plan = rotation_plan(seconds)
                self.assertEqual(len(plan), hours * 60)
                self.assertEqual((plan[0], plan[-1]), (30, seconds - 30))
                self.assertTrue(all(b - a == 60 for a, b in zip(plan, plan[1:])))
        with self.assertRaises(ValueError):
            rotation_plan(5400)

    def test_block_crosses_second(self):
        now = 1800000000000020
        start = 14400001
        lines = block(start, now).splitlines(keepends=True)
        self.assertEqual(len(lines), BLOCK)
        for i, line in enumerate(lines):
            self.assertEqual(len(line), WIDTH)
            body = json.loads(line.split(b" F ")[1])
            self.assertEqual(body["seq"], start + i)
            self.assertEqual(body["status"], 503 if i == 99 else 200)
        self.assertEqual(stamp(event_ns(80, [now])), "2027-01-15T08:00:00Z")
        self.assertEqual(stamp(event_ns(80, [now]) + 1), "2027-01-15T08:00:00.000000001Z")

    def test_split_telemetry(self):
        buf = io.BytesIO(b'{"n":1}\n{"n":2}')
        self.assertEqual(list(complete_lines(buf)), [{"n": 1}])
        self.assertEqual(buf.read(), b'{"n":2}')

    def setUp(self):
        self.audit = Audit()
        self.audit.times = [1800000000000020, 1800000000050020]
        self.report = dict(source="cri", start_offset=0, end_offset=100*WIDTH, partial=False,
                           reader=dict(snapshot_bytes=100*WIDTH, backlog_bytes=0, state="caught_up",
                                       history_gap=False, file_role="archive", lag_status="ok",
                                       lag_ms=100, oldest_lag_ms=101),
                           result=dict(lines=100, matched=100, errors_5xx=1,
                                       start=stamp(event_ns(1, self.audit.times)),
                                       end=stamp(event_ns(100, self.audit.times) + 1)))

    def test_archive_then_active(self):
        self.audit.boundaries.append(100)
        self.audit.accept(self.report, 5)
        self.report.update(gap="rotated")
        self.report["reader"].update(file_role="active", checkpoint_state="reset")
        self.report["result"].update(start=stamp(event_ns(101, self.audit.times)),
                                     end=stamp(event_ns(200, self.audit.times) + 1))
        self.audit.accept(self.report, 5.1)
        self.assertEqual(self.audit.matched, 200)
        self.assertEqual([b[1:5] for b in self.audit.batches],
                         [[0, 1, 100, True], [1, 101, 200, False]])

    def test_active_partial_resumes_on_line_boundary(self):
        self.report.update(partial=True, more=False)
        self.report["reader"].update(file_role="active", state="partial",
                                     snapshot_bytes=100*WIDTH+96, backlog_bytes=96)
        self.audit.accept(self.report, 5)
        self.assertIsNone(self.audit.safe_since)
        self.report.update(partial=False, start_offset=100*WIDTH, end_offset=200*WIDTH)
        self.report["reader"].update(state="caught_up", snapshot_bytes=200*WIDTH, backlog_bytes=0)
        self.report["result"].update(start=stamp(event_ns(101, self.audit.times)),
                                     end=stamp(event_ns(200, self.audit.times) + 1))
        self.audit.accept(self.report, 10)
        self.assertEqual(self.audit.matched, 200)
        self.assertEqual(self.audit.partial_polls, 1)

    def test_reject_partial_archive_or_invalid_remainder(self):
        self.report.update(partial=True, more=False)
        for role, size in [("archive", 96), ("active", WIDTH), ("active", 0)]:
            with self.subTest(role=role, size=size), self.assertRaisesRegex(RuntimeError, "partial"):
                self.report["reader"].update(file_role=role, state="partial",
                                             snapshot_bytes=100*WIDTH+size, backlog_bytes=size)
                self.audit.accept(self.report, 5)

    def test_history_gap_always_fails(self):
        self.report["reader"].update(history_gap=True, gap_reason="truncated")
        with self.assertRaisesRegex(RuntimeError, "truncated"):
            self.audit.accept(self.report, 5)

    def test_reject_repeated_range(self):
        self.audit.accept(self.report, 5)
        with self.assertRaisesRegex(RuntimeError, "repeated range"):
            self.audit.accept(self.report, 6)

    def test_reject_missing_range(self):
        self.report["start_offset"] = WIDTH
        with self.assertRaisesRegex(RuntimeError, "missing"):
            self.audit.accept(self.report, 5)

    def test_reject_bad_marker(self):
        self.report["result"]["errors_5xx"] = 0
        with self.assertRaisesRegex(RuntimeError, "markers"):
            self.audit.accept(self.report, 5)

    def test_summary(self):
        self.audit.accept(self.report, 5)
        out = summarize([[0, 12, 300, 310, 7, 4, 500, 1, 0],
                         [5000, 22, 400, 410, 6, 5, 600, 2, 100]], self.audit.batches, 100)
        self.assertEqual(out["cpu_pct"], 2)
        self.assertEqual(out["peak_rss_kib"], 410)
        self.assertEqual(out["lag_p95_ms"], 100)
