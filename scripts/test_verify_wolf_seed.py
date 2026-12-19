import json
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest.mock import patch

import verify_wolf_seed


class PriorSeedSelectionTests(unittest.TestCase):
    def test_recognizes_missing_glibc_symbol_version(self):
        error = RuntimeError("/bin/wolf: version `GLIBC_2.38' not found")
        self.assertTrue(verify_wolf_seed.is_glibc_compatibility_error(error))

    def test_does_not_treat_other_runtime_errors_as_glibc_mismatch(self):
        self.assertFalse(verify_wolf_seed.is_glibc_compatibility_error(RuntimeError("permission denied")))

    def test_recognizes_prior_seed_missing_new_runtime_declaration(self):
        error = RuntimeError("llvm-as: error: use of undefined value '@wolf_path_canonicalize'")
        self.assertEqual(
            verify_wolf_seed.seed_reinitialization_reason(error, "ubuntu-22.04"),
            "prior seed predates runtime API wolf_path_canonicalize",
        )
        self.assertEqual(
            verify_wolf_seed.seed_reinitialization_reason(error, "windows-2025"),
            "prior seed predates runtime API wolf_path_canonicalize",
        )

    def test_only_reinitializes_for_known_seed_compatibility_errors(self):
        self.assertEqual(
            verify_wolf_seed.seed_reinitialization_reason(
                RuntimeError("version 'GLIBC_2.38' not found"), "ubuntu-22.04"
            ),
            "prior seed requires newer glibc",
        )
        self.assertIsNone(
            verify_wolf_seed.seed_reinitialization_reason(
                RuntimeError("version 'GLIBC_2.38' not found"), "windows-2025"
            )
        )
        self.assertIsNone(
            verify_wolf_seed.seed_reinitialization_reason(
                RuntimeError("permission denied"), "ubuntu-22.04"
            )
        )

    def test_recognizes_missing_prior_platform_artifact(self):
        error = RuntimeError("command failed: no artifact matches any of the names or patterns provided")
        self.assertTrue(verify_wolf_seed.is_missing_platform_seed_artifact(error))

    def test_does_not_treat_other_download_failures_as_missing_artifact(self):
        self.assertFalse(verify_wolf_seed.is_missing_platform_seed_artifact(RuntimeError("network timeout")))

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
