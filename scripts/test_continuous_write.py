import json
import unittest

from continuous_write import record, validate, WIDTH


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
