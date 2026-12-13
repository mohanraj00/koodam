"""Check that each e2e spec runs in exactly one part of the e2e job of CI."""
import pathlib
import re
import unittest

CI = pathlib.Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"


class E2EParts(unittest.TestCase):
    def test_the_second_part_has_each_spec_that_the_first_one_does_not_have(self):
        filters = re.findall(r'^\s+filter: "?([^"\n]+)"?$', CI.read_text(), re.MULTILINE)
        self.assertEqual(len(filters), 2, "the e2e job must have 2 parts")
        self.assertEqual(filters[1], f"!({filters[0]})")


if __name__ == "__main__":
    unittest.main()
