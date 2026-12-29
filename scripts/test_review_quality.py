"""Exercise the offline summary at its stdin/stdout boundary."""

import json
from pathlib import Path
import subprocess
import sys
import unittest


SCRIPT = Path(__file__).with_name("review-quality.py")
SECRET = "private-fixture-value"


def record(status, routes=None):
    return {"service": SECRET, "ai_status": status,
            "discovery": {"routes": [] if routes is None else routes}}


def reviewed(status=None):
    review = {"primary": SECRET}
    if status is not None:
        review["assessment"] = {"status": status}
    return {"rca": {"review": review}}


def encode(*records):
    return b"".join(json.dumps(item).encode() + b"\n" for item in records)


def run_cli(data, *args):
    return subprocess.run([sys.executable, SCRIPT, *args], input=data,
                          capture_output=True, timeout=10)


class ReviewQualityTest(unittest.TestCase):
    def summary(self, data):
        result = run_cli(data)
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, b"")
        self.assertNotIn(SECRET.encode(), result.stdout)
        return json.loads(result.stdout)

    def test_mixed_discovery_rounds(self):
        data = encode(
            record("selected", [{}, {"rca": {}}, reviewed("aligned")]),
            record("selected", [reviewed("disagrees")]),
            record("selected", [reviewed("aligned")]),
            record("selected", [reviewed("inconclusive")]),
            record("selected", [reviewed()]),
            record("fallback"), record("disabled"), record("budget"),
            record("skipped"), record("skipped"),
        )
        self.assertEqual(self.summary(data.rstrip()), {
            "records": 10,
            "ai_status": {"selected": 5, "fallback": 1, "disabled": 1,
                          "skipped": 2, "budget": 1},
            "assessment": {"aligned": 2, "disagrees": 1, "inconclusive": 2},
            "evaluable": 3, "agreement": 2 / 3,
        })

    def test_repair_accounting(self):
        selected = record("selected", [reviewed("aligned")])
        result = self.summary(encode(
            selected, dict(selected, ai_repair={"status": "recovered"}),
            *(dict(record("fallback"), ai_repair={"status": status})
              for status in ["failed", "cancelled", "budget"]),
        ))
        self.assertEqual(result["first_pass_selected"], 1)
        self.assertEqual(result["repair"], {
            "failed": 1, "recovered": 1, "cancelled": 1, "budget": 1,
        })
        self.reject(encode(dict(selected, ai_repair={"status": "failed"})))
        self.reject(encode(dict(record("fallback"), ai_repair={"status": SECRET})))

    def test_no_denominator(self):
        for data in [b"", encode(record("fallback")),
                     encode(record("selected", [reviewed()]),
                            record("selected", [reviewed("inconclusive")]))]:
            result = self.summary(data)
            self.assertEqual(result["evaluable"], 0)
            self.assertIsNone(result["agreement"])

    def reject(self, data):
        result = run_cli(encode(record("disabled")) + data)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, b"")
        self.assertEqual(result.stderr, b"invalid discovery monitor JSONL\n")

    def test_invalid_or_ambiguous_records(self):
        for item in [
            None, [], {"ai_status": "disabled"}, record(SECRET), record([]),
            record("disabled", {}), record("skipped", [None]),
            record("budget", [{"rca": []}]), record("selected"),
            record("selected", [reviewed(), reviewed("aligned")]),
            record("fallback", [reviewed("aligned")]),
            record("selected", [reviewed(SECRET)]),
            record("selected", [{"rca": {"review": None}}]),
            record("selected", [{"rca": {"review": {"assessment": {}}}}]),
        ]:
            with self.subTest(item=item):
                self.reject(encode(item))

    def test_bad_json_never_echoes_input(self):
        for data in [b"\n", SECRET.encode(), b"\xff", b"[" * 2000,
                     encode(dict(record("disabled"), sample=float("nan"))),
                     b'{"ai_status":"private-fixture-value",' + encode(record("disabled"))[1:]]:
            self.reject(data)

    def test_line_bound_includes_newline(self):
        row = encode(record("disabled"))
        limit = b" " * ((1 << 20) - len(row)) + row
        self.assertEqual(self.summary(limit * 2)["records"], 2)
        self.reject(b" " + limit)

    def test_arguments_are_rejected_without_echo(self):
        result = run_cli(b"", SECRET)
        self.assertEqual(result.returncode, 2)
        self.assertEqual(result.stdout, b"")
        self.assertNotIn(SECRET.encode(), result.stderr)


if __name__ == "__main__":
    unittest.main()
