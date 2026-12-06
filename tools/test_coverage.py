import tempfile
import unittest
from pathlib import Path

from coverage_gate import read_profile, summarize


class ProfileTest(unittest.TestCase):
    def test_partial_blocks_remain_in_denominator(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp) / "cover.out"
            p.write_text("mode: atomic\nexample/pkg/f.go:2.1,2.9 20000 1\nexample/pkg/f.go:3.1,3.9 1 0\n")
            blocks = read_profile(p)
            self.assertEqual(summarize(blocks), (20000, 20001))
            self.assertEqual(summarize(blocks | {"example/pkg/f.go:3.1,3.9": (1, True)}), (20001, 20001))

    def test_empty_profile_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp) / "cover.out"
            p.write_text("mode: atomic\n")
            with self.assertRaises(ValueError):
                read_profile(p)
