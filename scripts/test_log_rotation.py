import json
import unittest

from log_rotation import at_final, audit, check, coverage, history, record, STAMP, WIDTH


class RotationTest(unittest.TestCase):
    def test_record_bounds(self):
        for seq in (1, 100, 300000):
            line = record(seq)
            self.assertEqual(len(line), WIDTH)
            self.assertTrue(line.startswith(f"{STAMP}{seq:06d}Z ".encode()))
            self.assertTrue(line.endswith(b"\n"))
            body = json.loads(line.split(b" F ")[1])
            self.assertEqual(body["seq"], seq)
            self.assertEqual(body["status"], 503 if seq % 100 == 0 else 200)

    def test_gaps_and_duplicates_do_not_cancel(self):
        self.assertEqual(coverage(10, [(1, 5), (4, 5), (8, 10)]), ([[6, 7]], 2))
        self.assertEqual(coverage(10, [(4, 9), (1, 3), (10, 10)]), ([], 0))
        self.assertEqual(coverage(10, [(3, 7)]), ([[1, 2], [8, 10]], 0))
        self.assertEqual(coverage(10, []), ([[1, 10]], 0))
        with self.assertRaises(RuntimeError):
            coverage(10, [(0, 10)])

    def test_skipped_generation_and_reset(self):
        b = dict(source="cri", gap="rotated", start_offset=0, end_offset=2 * WIDTH,
                 partial=False, more=False, reader=dict(state="caught_up", checkpoint_state="reset",
                                                       snapshot_bytes=2 * WIDTH, backlog_bytes=0),
                 result=dict(start=STAMP + "0001Z", end=STAMP + "000101001Z",
                             errors_5xx=1, lines=2, matched=2))
        def measure(batch):
            return audit([batch], [0, 80, 99, 101], 2 * WIDTH)

        r = measure(b)
        self.assertEqual(r["missing_ranges"], [[1, 99]])
        self.assertEqual(r["unique"], 2)
        self.assertFalse(r["complete"])
        self.assertEqual(r["gaps"], {"rotated": 1})
        for change in (dict(errors_5xx=0), dict(end=STAMP+"000101Z"),
                       dict(start=STAMP+"000098Z"), dict(matched=1)):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                measure(dict(b, result=dict(b["result"], **change)))
        with self.assertRaises(RuntimeError):
            measure(dict(b, reader=dict(b["reader"], checkpoint_state="resumed")))

    def test_only_active_poll_can_confirm_recovery(self):
        idle = dict(start_offset=WIDTH, end_offset=WIDTH, result=None,
                    reader=dict(file_role="archive", history_gap=False))
        self.assertFalse(at_final(idle, WIDTH, True))
        idle["reader"]["file_role"] = "active"
        self.assertTrue(at_final(idle, WIDTH, True))
        self.assertFalse(at_final(dict(idle, gap="rotated"), WIDTH, True))
        self.assertTrue(at_final(dict(idle, reader={}), WIDTH, False))

    def test_history_must_survive_idle_poll_and_restart(self):
        read = dict(start_offset=0, end_offset=WIDTH * 3,
                    reader=dict(file_role="archive", history_gap=False))
        event = dict(reader=dict(file_role="active", history_gap=True, gap_reason="truncated"))
        restart = dict(reader=dict(file_role="active", history_gap=True))
        observed = history([read, event], restart)
        self.assertEqual(observed["archive_rows"], 3)
        self.assertTrue(observed["restart_history_gap"])
        self.assertEqual(observed["gap_reasons"], ["truncated"])
        with self.assertRaises(RuntimeError):
            history([read, event], read)
        with self.assertRaises(RuntimeError):
            history([read, event, read], restart)

    def test_paired_workloads(self):
        from log_rotation import CYCLES
        before = dict(gaps={"rotated": CYCLES}, duplicates=0, missing_ranges=[[2, 3]])
        after = dict(gaps={"rotated": 2 * CYCLES}, duplicates=0, missing=0, complete=True,
                     history_gap=False)
        trial = dict(scenario="offline", boundaries=[0, 1, 3, 4], baseline=before, current=after)
        check(trial)
        missing = dict(after, missing=2, complete=False, history_gap=True)
        with self.assertRaises(RuntimeError):
            check(dict(trial, current=missing))
        truncate = dict(trial, scenario="truncate", baseline=dict(before, gaps={"truncated": CYCLES}))
        check(dict(truncate, current=missing))
        with self.assertRaises(RuntimeError):
            check(dict(truncate, current=dict(missing, history_gap=False)))
