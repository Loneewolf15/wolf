from __future__ import annotations

import hashlib
import pathlib
import tempfile
import unittest

from promote_wolf_seed_release import PLATFORMS, prepare_release


SOURCE_SHA = "0123456789abcdef0123456789abcdef01234567"


class PromoteWolfSeedReleaseTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.temp.name)
        self.artifacts = self.root / "artifacts"
        self.output = self.root / "release"
        for platform, (archive_name, workflow_platform) in PLATFORMS.items():
            folder = self.artifacts / platform
            folder.mkdir(parents=True)
            archive = folder / archive_name
            archive.write_bytes(f"verified bundle: {platform}".encode())
            bundle_hash = hashlib.sha256(archive.read_bytes()).hexdigest()
            provenance = "\n".join([
                f"source revision: {SOURCE_SHA}",
                f"platform: {workflow_platform}",
                "seed: wolf seed run 100 at prior-revision",
                f"generation B sha256: {'a' * 64}",
                f"generation C sha256: {'a' * 64}",
                f"candidate bundle sha256: {bundle_hash}",
                "Go-blocked fixture: passed (wolf-seed-ok)",
                "seed chain status: independently rebuilt from prior Wolf seed",
            ])
            (folder / "wolf-seed-provenance.txt").write_text(provenance, encoding="utf-8")

    def tearDown(self) -> None:
        self.temp.cleanup()

    def test_stages_both_verified_platforms_with_checksums_and_notes(self) -> None:
        staged = prepare_release(self.artifacts, self.output, "12345", SOURCE_SHA)
        self.assertEqual(len(staged), 6)
        self.assertTrue((self.output / "SHA256SUMS").is_file())
        notes = (self.output / "RELEASE-NOTES.md").read_text(encoding="utf-8")
        self.assertIn("Source revision", notes)
        self.assertIn("LLVM", notes)
        self.assertIn("Ubuntu 22.04", notes)

    def test_rejects_initial_seed_chain(self) -> None:
        path = self.artifacts / "linux" / "wolf-seed-provenance.txt"
        path.write_text(path.read_text(encoding="utf-8").replace(
            "independently rebuilt from prior Wolf seed", "initialized from Go recovery"), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "not independently rebuilt"):
            prepare_release(self.artifacts, self.output, "12345", SOURCE_SHA)

    def test_rejects_generation_mismatch(self) -> None:
        path = self.artifacts / "windows" / "wolf-seed-provenance.txt"
        path.write_text(path.read_text(encoding="utf-8").replace(f"generation C sha256: {'a' * 64}", f"generation C sha256: {'b' * 64}"), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "not byte-identical"):
            prepare_release(self.artifacts, self.output, "12345", SOURCE_SHA)

    def test_rejects_revision_mismatch(self) -> None:
        provenance = self.artifacts / "linux" / "wolf-seed-provenance.txt"
        provenance.write_text(provenance.read_text(encoding="utf-8").replace(SOURCE_SHA, "f" * 40), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "source revision"):
            prepare_release(self.artifacts, self.output, "12345", SOURCE_SHA)

    def test_rejects_archive_hash_mismatch(self) -> None:
        archive = self.artifacts / "windows" / PLATFORMS["windows"][0]
        archive.write_bytes(b"tampered after provenance")
        with self.assertRaisesRegex(ValueError, "bundle hash"):
            prepare_release(self.artifacts, self.output, "12345", SOURCE_SHA)


if __name__ == "__main__":
    unittest.main()
