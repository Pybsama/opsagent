import json
import unittest

from continuous_write import record, validate, validate_reader, WIDTH


class ContinuousWriteTest(unittest.TestCase):
    def test_records(self):
        for i in (1, 99, 100, 300000):
            line = record(i)
            self.assertEqual(len(line), WIDTH)
            self.assertTrue(line.endswith(b"\n"))
            body = json.loads(line.split(b" F ")[1])
            self.assertEqual(int(body["seq"]), i)
            self.assertEqual(body["status"], 503 if i % 100 == 0 else 200)

    def test_coverage(self):
        batch = dict(source="cri", start_offset=99*WIDTH, end_offset=101*WIDTH,
                     more=True, partial=False, result=dict(matched=2, lines=2, errors_5xx=1))
        self.assertEqual(validate(batch, 99, 200, 2*WIDTH), 101)
        for change in [dict(start_offset=98*WIDTH), dict(start_offset=100*WIDTH),
                       dict(end_offset=101*WIDTH+1), dict(end_offset=98*WIDTH),
                       dict(gap="truncated"), dict(partial=True), dict(result=None),
                       dict(result=dict(batch["result"], errors_5xx=0)),
                       dict(result=dict(batch["result"], matched=1))]:
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                validate(dict(batch, **change), 99, 200, 2*WIDTH)
        with self.assertRaises(RuntimeError):
            validate(batch, 99, 100, 2*WIDTH)
        with self.assertRaises(RuntimeError):
            validate(batch, 99, 200, WIDTH)
        empty = dict(batch, start_offset=101*WIDTH, more=False, result=None)
        self.assertEqual(validate(empty, 101, 101, 2*WIDTH), 101)
        with self.assertRaises(RuntimeError):
            validate(batch, 101, 101, 2*WIDTH)

    def test_reader_snapshot(self):
        # The writer advanced by a row between the read snapshot and the report.
        reader = dict(snapshot_bytes=3*WIDTH, backlog_bytes=WIDTH, batch=1, max_batches=8,
                      state="catching_up", checkpoint_state="resumed", lag_status="ok",
                      observed_at="2026-01-08T01:31:01.234567891Z", lag_ms=1234, oldest_lag_ms=1234)
        batch = dict(reader=reader, start_offset=WIDTH, end_offset=2*WIDTH,
                     more=True, result=dict(matched=1))
        self.assertEqual(validate_reader(batch, 4, WIDTH, 8), WIDTH)
        for change in [dict(snapshot_bytes=5*WIDTH), dict(backlog_bytes=0), dict(batch=0),
                       dict(state="batch_limit"), dict(checkpoint_state="new"),
                       dict(lag_ms=1235), dict(oldest_lag_ms=0), dict(lag_status="empty")]:
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                validate_reader(dict(batch, reader=dict(reader, **change)), 4, WIDTH, 8)
        reader.update(batch=8, state="batch_limit")
        self.assertEqual(validate_reader(batch, 4, WIDTH, 8), WIDTH)

    def test_reader_empty_restart(self):
        reader = dict(snapshot_bytes=WIDTH, backlog_bytes=0, batch=1, max_batches=1,
                      state="caught_up", checkpoint_state="resumed", lag_status="empty",
                      observed_at="2026-01-08T01:31:02Z", lag_ms=None, oldest_lag_ms=None)
        batch = dict(reader=reader, start_offset=WIDTH, end_offset=WIDTH, more=False, result=None)
        self.assertEqual(validate_reader(batch, 1, WIDTH, 1), 0)
        with self.assertRaises(RuntimeError):
            validate_reader(batch, 1, WIDTH, 8)
        reader.update(lag_ms=0)
        with self.assertRaises(RuntimeError):
            validate_reader(batch, 1, WIDTH, 1)
