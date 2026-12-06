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

    def test_gate_requires_both_systems_and_exact_hits(self):
        from contextlib import redirect_stdout
        from io import StringIO
        import json
        from unittest.mock import patch
        from coverage_gate import check

        with tempfile.TemporaryDirectory() as tmp, patch("coverage_gate.source_digest", return_value="same"):
            darwin, linux = (Path(tmp) / name for name in ("darwin.json", "linux.json"))
            def emit(path, os_name, hit):
                path.write_text(json.dumps({"os": os_name, "source": "same", "blocks": {
                    "pkg.go:1.1,3.1": [20000, True], "pkg.go:4.1,5.1": [1, hit]}}))
            emit(darwin, "darwin", False)
            with self.assertRaises(ValueError):
                check([darwin])
            emit(linux, "linux", False)
            with redirect_stdout(StringIO()):
                self.assertEqual(check([darwin,linux]), 1)
                emit(linux, "linux", True)
                self.assertEqual(check([darwin,linux]), 0)
            with patch("coverage_gate.source_digest", return_value="changed"):
                with self.assertRaises(ValueError):
                    check([darwin,linux])
