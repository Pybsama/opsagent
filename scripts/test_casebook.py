"""Negative controls for the casebook acceptance counters."""

from pathlib import Path
import runpy
import unittest

score = runpy.run_path(str(Path(__file__).with_name("check-casebook.py")))["score"]
QUERY = dict(env="lab", service="shop", expected=["A@1", "B@2"])
SCOPES = {"A": ("lab", "shop"), "B": ("lab", "shop"),
          "C": ("stage", "shop"), "D": ("lab", "other")}


def measure(*labels, query=QUERY):
    hits = [dict(id=label[0], revision=int(label[2:])) for label in labels]
    return score(query, hits, SCOPES)


class RetrievalCounts(unittest.TestCase):
    def test_hit_can_hide_a_miss(self):
        r = measure("A@1")
        self.assertEqual((r["hit_at_3"], r["missed_queries"], r["missed"], r["wrong"]), (1, 0, 1, 0))

    def test_wrong_revision_and_duplicate(self):
        r = measure("A@1", "A@1", "B@1")
        self.assertEqual((r["wrong"], r["missed"], r["scope_leaks"]), (2, 1, 0))

    def test_scope_uses_id_even_if_revision_is_wrong(self):
        r = measure("C@9", "D@1", "X@1", query=dict(QUERY, expected=[]))
        self.assertEqual((r["abstained"], r["wrong"], r["scope_leaks"]), (0, 3, 2))

    def test_fourth_slot_does_not_count(self):
        r = measure("X@1", "X@2", "X@3", "A@1")
        self.assertEqual((r["hit_at_3"], r["missed_queries"], r["wrong"], r["missed"]), (0, 1, 4, 2))

    def test_order_matters_even_with_full_recall(self):
        r = measure("B@2", "A@1")
        self.assertEqual((r["exact"], r["hit_at_3"], r["missed"], r["wrong"]), (0, 1, 0, 0))

    def test_empty_is_not_a_hit(self):
        self.assertEqual(measure()["missed_queries"], 1)
        r = measure(query=dict(QUERY, expected=[]))
        self.assertEqual((r["hit_at_3"], r["abstained"], r["exact"]), (0, 1, 1))


if __name__ == "__main__":
    unittest.main()
