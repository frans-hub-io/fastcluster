"""Tests of needs.py and of the workflows that use it."""

import re
import unittest
from pathlib import Path

import needs

WORKFLOWS = Path(__file__).resolve().parents[1] / "workflows"


def jobs(name):
    text = (WORKFLOWS / f"{name}.yml").read_text(encoding="utf-8").split("\njobs:\n", 1)[1]
    parts = re.split(r"^  ([\w-]+):\n", text, flags=re.M)[1:]
    return dict(zip(parts[::2], parts[1::2]))


class Needs(unittest.TestCase):
    def test_only_success_passes(self):
        for result, ok in (("success", True), ("failure", False), ("cancelled", False), ("skipped", False)):
            self.assertEqual(not needs.failed({"a": {"result": "success"}, "b": {"result": result}}, []), ok, result)

    def test_a_job_that_may_be_skipped_may_not_fail(self):
        for result, ok in (("success", True), ("skipped", True), ("failure", False), ("cancelled", False)):
            self.assertEqual(not needs.failed({"a": {"result": result}}, ["a"]), ok, result)

    def test_the_last_job_needs_all_others(self):
        for name in ("ci", "day", "package"):
            every = jobs(name)
            last = every.pop("passed")
            self.assertIn(f"    name: {name} passed\n", last)
            self.assertIn("    if: always()\n", last)
            listed = re.search(r"^    needs: \[(.*)\]$", last, re.M).group(1).split(", ")
            self.assertEqual(sorted(listed), sorted(every), name)

    def test_only_the_rehearsal_can_be_skipped(self):
        for name in ("ci", "day", "package"):
            conditional = [job for job, body in jobs(name).items() if re.search(r"^    if: ", body, re.M) and job != "passed"]
            self.assertEqual(conditional, ["rehearsal"] if name == "package" else [], name)


if __name__ == "__main__":
    unittest.main()
