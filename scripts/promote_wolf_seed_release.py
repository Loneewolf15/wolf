#!/usr/bin/env python3
"""Validate and stage artifacts from a verified Wolf seed workflow for release."""

from __future__ import annotations

import argparse
import hashlib
import pathlib
import re
import shutil
import sys


PLATFORMS = {
    "linux": ("wolf-seed-linux-x64.tar.gz", "ubuntu-22.04"),
    "windows": ("wolf-seed-windows-x64.zip", "windows-2025"),
}
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")


def sha256(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def read_provenance(path: pathlib.Path) -> dict[str, str]:
    result: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        if ":" not in line:
            continue
        key, value = line.split(":", 1)
        result[key.strip().lower()] = value.strip()
    return result


def require_hash(provenance: dict[str, str], key: str) -> str:
    value = provenance.get(key.lower(), "").lower()
    if not SHA256_RE.fullmatch(value):
        raise ValueError(f"provenance field {key!r} must be a 64-character SHA-256")
    return value


def prepare_release(artifacts: pathlib.Path, output: pathlib.Path, run_id: str, source_sha: str) -> list[pathlib.Path]:
    if not re.fullmatch(r"[0-9a-fA-F]{40}", source_sha):
        raise ValueError("source revision must be a 40-character Git commit SHA")
    output.mkdir(parents=True, exist_ok=True)
    staged: list[pathlib.Path] = []
    source_sha = source_sha.lower()

    for platform, (archive_name, expected_platform) in PLATFORMS.items():
        folder = artifacts / platform
        archive = folder / archive_name
        provenance_file = folder / "wolf-seed-provenance.txt"
        if not archive.is_file() or not provenance_file.is_file():
            raise ValueError(f"{platform} artifact must contain {archive_name} and wolf-seed-provenance.txt")

        provenance = read_provenance(provenance_file)
        if provenance.get("source revision", "").lower() != source_sha:
            raise ValueError(f"{platform} seed source revision does not match the selected workflow run")
        if provenance.get("platform") != expected_platform:
            raise ValueError(f"{platform} provenance names an unexpected platform")
        if provenance.get("seed chain status") != "independently rebuilt from prior Wolf seed":
            raise ValueError(f"{platform} seed was not independently rebuilt from a prior Wolf seed")
        if require_hash(provenance, "generation B sha256") != require_hash(provenance, "generation C sha256"):
            raise ValueError(f"{platform} generation B and C are not byte-identical")
        if provenance.get("go-blocked fixture") != "passed (wolf-seed-ok)":
            raise ValueError(f"{platform} Go-blocked compiler fixture did not pass")
        if require_hash(provenance, "candidate bundle sha256") != sha256(archive):
            raise ValueError(f"{platform} bundle hash does not match its recorded provenance")

        release_archive = output / archive_name
        release_provenance = output / f"wolf-seed-{platform}-provenance.txt"
        shutil.copyfile(archive, release_archive)
        shutil.copyfile(provenance_file, release_provenance)
        staged.extend((release_archive, release_provenance))

    checksum_file = output / "SHA256SUMS"
    checksum_file.write_text(
        "".join(f"{sha256(path)}  {path.name}\n" for path in staged if path.suffix != ".txt"),
        encoding="utf-8",
    )
    staged.append(checksum_file)

    notes = output / "RELEASE-NOTES.md"
    notes.write_text(
        "\n".join([
            "# Wolf compiler bootstrap seed (draft)",
            "",
            f"- Wolf Seed Rebuild run: {run_id}",
            f"- Source revision: `{source_sha}`",
            "- Both platform bundles were independently rebuilt from a prior Wolf seed.",
            "- The Go-blocked compiler fixture passed on Linux and Windows.",
            "- The Linux compiler bundle was built and smoke-tested on Ubuntu 22.04 (glibc 2.35 baseline).",
            "- Verify package hashes with `SHA256SUMS` and verify attestations before installation.",
            "- Go is not required to rebuild the compiler once a seed bundle is installed.",
            "- LLVM assembler/optimizer/code generator, a native linker, and listed system libraries remain required to build applications.",
            "- This compiler seed is a bootstrap package, not a claim that Go, LLVM, or the C runtime have been removed from the repository.",
            "",
        ]),
        encoding="utf-8",
    )
    staged.append(notes)
    return staged


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--artifacts", type=pathlib.Path, required=True, help="directory containing linux/ and windows/ artifact folders")
    parser.add_argument("--output", type=pathlib.Path, required=True, help="directory for verified release assets")
    parser.add_argument("--run-id", required=True, help="successful Wolf Seed Rebuild workflow run ID")
    parser.add_argument("--source-sha", required=True, help="source revision associated with that run")
    args = parser.parse_args()
    try:
        assets = prepare_release(args.artifacts, args.output, args.run_id, args.source_sha)
    except (OSError, ValueError) as error:
        print(f"Wolf seed release validation failed: {error}", file=sys.stderr)
        return 1
    print("Validated and staged draft release assets:")
    for asset in assets:
        print(asset)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
