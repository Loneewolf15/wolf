from __future__ import annotations

import hashlib
import json
import pathlib
import tempfile
import unittest
from unittest.mock import patch

from promote_wolf_seed_release import PLATFORMS
from smoke_wolf_seed_bundle import run_smoke_command, verify_portable_manifest, verify_release_checksums, smoke_bundle


SOURCE_SHA = "0123456789abcdef0123456789abcdef01234567"


class SmokeWolfSeedBundleTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.temp.name)
        self.release = self.root / "release-assets"
        self.release.mkdir()
        for platform, (archive_name, workflow_platform) in PLATFORMS.items():
            archive = self.release / archive_name
            archive.write_bytes(f"candidate: {platform}".encode())
            bundle_hash = hashlib.sha256(archive.read_bytes()).hexdigest()
            provenance = "\n".join([
                f"source revision: {SOURCE_SHA}",
                f"platform: {workflow_platform}",
                "seed chain status: independently rebuilt from prior Wolf seed",
                "Go-blocked fixture: passed (wolf-seed-ok)",
                f"generation B sha256: {'a' * 64}",
                f"generation C sha256: {'a' * 64}",
                f"candidate bundle sha256: {bundle_hash}",
            ])
            (self.release / f"wolf-seed-{platform}-provenance.txt").write_text(provenance, encoding="utf-8")
        sums = []
        for platform in PLATFORMS:
            name = PLATFORMS[platform][0]
            sums.append(f"{hashlib.sha256((self.release / name).read_bytes()).hexdigest()}  {name}")
        (self.release / "SHA256SUMS").write_text("\n".join(sums) + "\n", encoding="utf-8")

    def tearDown(self) -> None:
        self.temp.cleanup()

    def test_verifies_the_platform_checksums(self) -> None:
        verify_release_checksums(self.release)

    def test_rejects_tampered_archive(self) -> None:
        (self.release / PLATFORMS["linux"][0]).write_bytes(b"tampered")
        with self.assertRaisesRegex(ValueError, "checksum mismatch"):
            verify_release_checksums(self.release)

    def test_accepts_portable_manifest_linker_and_relative_runtime_paths(self) -> None:
        manifest = self.root / "manifest.json"
        manifest.write_text(json.dumps({
            "linker": "gcc.exe",
            "compiler": "../../bin/wolf.exe",
            "runtime_object": "wolf_runtime.o",
            "link_args": ["-o", "<output>", "<object>", "<runtime>", "-lsodium"],
            "link_prefix": [],
            "link_suffix": ["-lsodium"],
        }), encoding="utf-8")
        verify_portable_manifest(manifest)

    def test_rejects_runner_paths_in_manifest(self) -> None:
        manifest = self.root / "manifest.json"
        manifest.write_text(json.dumps({
            "linker": "gcc.exe",
            "compiler": "../../bin/wolf.exe",
            "runtime_object": "wolf_runtime.o",
            "link_args": ["-L", "D:/a/_temp/msys64/ucrt64/lib"],
            "link_prefix": [],
            "link_suffix": [],
        }), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "absolute search path"):
            verify_portable_manifest(manifest)

    def test_rejects_release_seed_with_wrong_source_or_chain_status(self) -> None:
        with self.assertRaisesRegex(ValueError, "source revision"):
            smoke_bundle(self.release, "linux", "f" * 40, self.root / "smoke")
        provenance = self.release / "wolf-seed-linux-provenance.txt"
        provenance.write_text(provenance.read_text(encoding="utf-8").replace(
            "independently rebuilt from prior Wolf seed", "initialized from Go recovery"), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "not an independent"):
            smoke_bundle(self.release, "linux", SOURCE_SHA, self.root / "smoke")

    @patch("smoke_wolf_seed_bundle.os.name", "nt")
    @patch("smoke_wolf_seed_bundle.run", side_effect=RuntimeError("command failed (3221225781): wolf.exe"))
    def test_explains_missing_windows_runtime_dll(self, _run) -> None:
        with self.assertRaisesRegex(RuntimeError, "UCRT64 bin directory on PATH"):
            run_smoke_command(["wolf.exe"], {})


if __name__ == "__main__":
    unittest.main()
