import json
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest.mock import patch

import verify_wolf_seed


class PriorSeedSelectionTests(unittest.TestCase):
    @patch("verify_wolf_seed.run")
    def test_selects_latest_successful_seed_that_is_ancestor(self, run_mock):
        run_mock.side_effect = [
            json.dumps({"workflow_runs": [
                {"id": 12, "head_sha": "diverged"},
                {"id": 11, "head_sha": "ancestor"},
            ]}),
            json.dumps({"status": "diverged"}),
            json.dumps({"status": "ahead"}),
        ]

        self.assertEqual(verify_wolf_seed.prior_seed_run("current"), (11, "ancestor"))

    @patch("verify_wolf_seed.run")
    def test_returns_no_seed_when_no_successful_candidate_exists(self, run_mock):
        run_mock.return_value = json.dumps({"workflow_runs": []})

        self.assertIsNone(verify_wolf_seed.prior_seed_run("current"))


class BundleSafetyTests(unittest.TestCase):
    def test_rejects_zip_path_traversal(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            root = Path(temp_dir)
            archive = root / "unsafe.zip"
            with zipfile.ZipFile(archive, "w") as bundle:
                bundle.writestr("../escape.txt", "unsafe")

            with self.assertRaisesRegex(RuntimeError, "unsafe path"):
                verify_wolf_seed.extract_bundle(archive, root / "out")

    def test_provenance_value_reads_recorded_digest_case_insensitively(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            provenance = Path(temp_dir) / "provenance.txt"
            provenance.write_text("candidate bundle sha256: ABCDEF\n", encoding="utf-8")

            self.assertEqual(verify_wolf_seed.provenance_value(provenance, "candidate bundle sha256"), "abcdef")


if __name__ == "__main__":
    unittest.main()
