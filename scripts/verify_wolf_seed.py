#!/usr/bin/env python3
"""Rebuild the Wolf compiler from an attested previous Wolf seed."""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import shutil
import stat
import subprocess
import sys
import tarfile
import zipfile
from pathlib import PurePosixPath, PureWindowsPath


REPOSITORY = "Loneewolf15/wolf"


def run(args: list[str], *, env: dict[str, str] | None = None, cwd: pathlib.Path | None = None) -> str:
    result = subprocess.run(args, cwd=cwd, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    if result.returncode:
        raise RuntimeError(f"command failed ({result.returncode}): {args!r}\n{result.stdout}")
    return result.stdout.strip()


def sha256(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def is_glibc_compatibility_error(error: RuntimeError) -> bool:
    message = str(error)
    return "GLIBC_" in message and "not found" in message.lower()


def is_missing_platform_seed_artifact(error: RuntimeError) -> bool:
    """Identify prior workflow runs that predate the current platform artifact name."""
    message = str(error).lower()
    return "no artifact matches any of the names or patterns provided" in message


def seed_reinitialization_reason(error: RuntimeError, platform: str) -> str | None:
    """Return a narrowly recognized reason an older seed cannot build current sources."""
    message = str(error).lower()
    if "use of undefined value '@wolf_path_canonicalize'" in message:
        return "prior seed predates runtime API wolf_path_canonicalize"
    if platform == "ubuntu-22.04" and is_glibc_compatibility_error(error):
        return "prior seed requires newer glibc"
    return None


def provenance_value(path: pathlib.Path, field: str) -> str:
    prefix = f"{field}:"
    for line in path.read_text(encoding="utf-8").splitlines():
        if line.startswith(prefix):
            return line.partition(":")[2].strip().lower()
    raise RuntimeError(f"provenance is missing {field!r}: {path}")


def download(run_id: int, artifact: str, destination: pathlib.Path) -> None:
    destination.mkdir(parents=True, exist_ok=True)
    run(["gh", "run", "download", str(run_id), "--repo", REPOSITORY, "--name", artifact, "--dir", str(destination)])


def verify_attestation(path: pathlib.Path, workflow: str) -> None:
    run([
        "gh", "attestation", "verify", str(path), "--repo", REPOSITORY,
        "--signer-workflow", f"{REPOSITORY}/.github/workflows/{workflow}",
        "--source-ref", "refs/heads/main",
    ])


def prior_seed_run(current_sha: str) -> tuple[int, str] | None:
    response = json.loads(run([
        "gh", "api", f"repos/{REPOSITORY}/actions/workflows/wolf-seed.yml/runs?branch=main&status=success&per_page=100",
    ]))
    for row in response.get("workflow_runs", []):
        candidate_sha = row["head_sha"]
        comparison = json.loads(run([
            "gh", "api", f"repos/{REPOSITORY}/compare/{candidate_sha}...{current_sha}",
        ]))
        if comparison.get("status") in ("ahead", "identical"):
            return int(row["id"]), candidate_sha
    return None


def extract_bundle(archive: pathlib.Path, destination: pathlib.Path) -> pathlib.Path:
    destination.mkdir(parents=True, exist_ok=True)
    if archive.suffix == ".zip":
        with zipfile.ZipFile(archive) as bundle:
            root = destination.resolve()
            for member in bundle.infolist():
                if "\\" in member.filename or PurePosixPath(member.filename).is_absolute() or PureWindowsPath(member.filename).is_absolute() or ".." in PurePosixPath(member.filename).parts:
                    raise RuntimeError(f"bundle contains an unsafe path: {member.filename}")
                mode = member.external_attr >> 16
                if stat.S_ISLNK(mode):
                    raise RuntimeError(f"bundle contains an unsupported symbolic link: {member.filename}")
                target = (destination / member.filename).resolve()
                if target != root and root not in target.parents:
                    raise RuntimeError(f"bundle contains an unsafe path: {member.filename}")
            bundle.extractall(destination)
    else:
        with tarfile.open(archive, "r:gz") as bundle:
            root = destination.resolve()
            for member in bundle.getmembers():
                if member.issym() or member.islnk() or not (member.isfile() or member.isdir()):
                    raise RuntimeError(f"bundle contains an unsupported archive entry: {member.name}")
                target = (destination / member.name).resolve()
                if target != root and root not in target.parents:
                    raise RuntimeError(f"bundle contains an unsafe path: {member.name}")
            bundle.extractall(destination)
    prefix = destination / "prefix"
    if not (prefix / "lib" / "wolf" / "selfhost-toolchain.json").is_file():
        # CI packages the prefix contents at the archive root.
        prefix = destination
    if not (prefix / "lib" / "wolf" / "selfhost-toolchain.json").is_file():
        raise RuntimeError(f"bundle has no self-host manifest: {archive}")
    return prefix


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--upstream-run", type=int, required=True)
    parser.add_argument("--source-sha", required=True)
    parser.add_argument("--platform", choices=("ubuntu-22.04", "windows-2025"), required=True)
    parser.add_argument("--workdir", type=pathlib.Path, required=True)
    args = parser.parse_args()

    windows = args.platform == "windows-2025"
    compiler_name = "wolf.exe" if windows else "wolf"
    bundle_name = "wolf-toolchain-windows-x64.zip" if windows else "wolf-toolchain-linux-x64.tar.gz"
    seed_name = "wolf-seed-windows-x64.zip" if windows else "wolf-seed-linux-x64.tar.gz"
    args.workdir.mkdir(parents=True, exist_ok=True)
    current_dir = args.workdir / "current"
    current_provenance_dir = args.workdir / "current-provenance"
    download(args.upstream_run, f"wolf-toolchain-{args.platform}", current_dir)
    download(args.upstream_run, f"compiler-self-host-{args.platform}", current_provenance_dir)
    current_archive = current_dir / bundle_name
    current_provenance = current_provenance_dir / "compiler-bootstrap-provenance.txt"
    if not current_archive.is_file() or not current_provenance.is_file():
        raise RuntimeError("upstream CI did not provide the expected compiler bundle and provenance")
    verify_attestation(current_archive, "ci.yml")
    verify_attestation(current_provenance, "ci.yml")
    if provenance_value(current_provenance, "revision") != args.source_sha.lower():
        raise RuntimeError("current compiler provenance revision does not match the triggering Wolf CI source")
    if provenance_value(current_provenance, "bundle sha256") != sha256(current_archive):
        raise RuntimeError("current compiler bundle hash does not match its attested provenance")

    selected_seed = prior_seed_run(args.source_sha)
    chain_init_reason = "no prior Wolf seed"
    if selected_seed:
        seed_run, seed_sha = selected_seed
        seed_dir = args.workdir / "prior-seed"
        try:
            download(seed_run, f"wolf-seed-{args.platform}", seed_dir)
        except RuntimeError as error:
            if windows or not is_missing_platform_seed_artifact(error):
                raise
            # Historical seed runs used ubuntu-24.04 artifact names. The
            # current Linux lane is ubuntu-22.04, so the old run has no
            # compatible Linux seed artifact. Initialize this platform's
            # chain once from its attested current CI bundle instead.
            selected_seed = None
            chain_init_reason = "no compatible prior Linux artifact"
    if selected_seed:
        seed_archive = seed_dir / seed_name
        seed_provenance = seed_dir / "wolf-seed-provenance.txt"
        if not seed_archive.is_file() or not seed_provenance.is_file():
            raise RuntimeError("prior Wolf seed run omitted its compiler bundle or provenance")
        verify_attestation(seed_archive, "wolf-seed.yml")
        verify_attestation(seed_provenance, "wolf-seed.yml")
        if provenance_value(seed_provenance, "source revision") != seed_sha.lower():
            raise RuntimeError("prior Wolf seed provenance revision does not match its workflow run")
        if provenance_value(seed_provenance, "candidate bundle sha256") != sha256(seed_archive):
            raise RuntimeError("prior Wolf seed bundle hash does not match its attested provenance")
        seed_origin = f"wolf seed run {seed_run} at {seed_sha}"
        seed_workflow = "wolf-seed.yml"
    else:
        # This initializes the chain only. It is the Go-recovery seed supplied
        # by Wolf CI, not an independent Wolf-built seed.
        seed_run = args.upstream_run
        seed_sha = args.source_sha
        seed_archive = current_archive
        seed_origin = f"Go-recovery seed from Wolf CI run {seed_run} at {seed_sha} (chain initialization: {chain_init_reason})"
        seed_workflow = "ci.yml"

    verify_attestation(seed_archive, seed_workflow)
    current_prefix = extract_bundle(current_archive, args.workdir / "current-prefix")
    seed_prefix = extract_bundle(seed_archive, args.workdir / "seed-prefix")
    expected_b = None
    for line in current_provenance.read_text(encoding="utf-8").splitlines():
        if line.startswith("generation B sha256:"):
            expected_b = line.partition(":")[2].strip().lower()
            break
    if not expected_b or len(expected_b) != 64:
        raise RuntimeError("attested CI provenance has no generation B SHA-256")

    seed_compiler = seed_prefix / "bin" / compiler_name
    current_manifest = current_prefix / "lib" / "wolf" / "selfhost-toolchain.json"
    compiler_source = pathlib.Path("src/compiler/main.wolf").resolve()
    compiler_project = pathlib.Path("src/compiler").resolve()
    output_dir = args.workdir / "rebuild"
    output_dir.mkdir(parents=True, exist_ok=True)
    generation_b = output_dir / compiler_name
    generation_c = output_dir / ("wolf-selfhost-c.exe" if windows else "wolf-selfhost-c")
    fixture_source = output_dir / "main.wolf"
    fixture_source.write_text('print("wolf-seed-ok")\n', encoding="utf-8")
    fixture_output = output_dir / ("seed-fixture.exe" if windows else "seed-fixture")

    guard_dir = output_dir / "go-guard"
    guard_dir.mkdir()
    guard = guard_dir / ("go.cmd" if windows else "go")
    if windows:
        guard.write_text("@echo unexpected Go invocation 1>&2\r\n@exit /b 97\r\n", encoding="utf-8")
    else:
        guard.write_text("#!/bin/sh\necho 'unexpected Go invocation' >&2\nexit 97\n", encoding="utf-8")
        guard.chmod(0o700)
    env = os.environ.copy()
    env["PATH"] = str(guard_dir) + os.pathsep + env.get("PATH", "")

    base_args = ["build", "--manifest", str(current_manifest), "--project", str(compiler_project), "--strict", "--no-opt"]
    try:
        run([str(seed_compiler), *base_args, "-o", str(generation_b), str(compiler_source)], env=env)
    except RuntimeError as error:
        reason = seed_reinitialization_reason(error, args.platform)
        if not selected_seed or reason is None:
            raise
        # A compiler source/runtime ABI change can make the previous Wolf seed
        # too old to compile the current compiler. Reinitialize only for known,
        # explicit compatibility errors, using the attested current CI compiler.
        # Provenance marks this run as chain initialization; the following run
        # must rebuild independently from this new Wolf-built seed.
        selected_seed = None
        chain_init_reason = reason
        seed_archive = current_archive
        seed_compiler = current_prefix / "bin" / compiler_name
        seed_origin = (
            f"Go-recovery seed from Wolf CI run {args.upstream_run} at {args.source_sha} "
            f"(chain initialization: {reason})"
        )
        seed_workflow = "ci.yml"
        run([str(seed_compiler), *base_args, "-o", str(generation_b), str(compiler_source)], env=env)
    run([str(generation_b), *base_args, "-o", str(generation_c), str(compiler_source)], env=env)
    hash_b, hash_c = sha256(generation_b), sha256(generation_c)
    if hash_b != hash_c:
        raise RuntimeError(f"Wolf-seed B/C mismatch: B={hash_b}, C={hash_c}")
    if hash_b != expected_b:
        raise RuntimeError(f"Wolf-seed output differs from current CI B: seed={hash_b}, CI={expected_b}")
    run([str(generation_c), "build", "--manifest", str(current_manifest), "--project", str(output_dir), "--strict", "-o", str(fixture_output), str(fixture_source)], env=env)
    fixture_output_text = run([str(fixture_output)], env=env)
    if fixture_output_text != "wolf-seed-ok":
        raise RuntimeError(f"Go-blocked Wolf-seed fixture returned {fixture_output_text!r}")

    shutil.copy2(generation_c, current_prefix / "bin" / compiler_name)
    package_info = current_prefix / "PACKAGE-INFO.txt"
    with package_info.open("a", encoding="utf-8") as stream:
        stream.write(f"\ncompiler seed: {seed_origin}\n")
        stream.write("compiler generation: rebuilt by Wolf with Go blocked\n")
        stream.write(f"compiler sha256: {hash_c}\n")
    candidate = args.workdir / seed_name
    if windows:
        with zipfile.ZipFile(candidate, "w", zipfile.ZIP_DEFLATED) as bundle:
            for path in current_prefix.rglob("*"):
                if path.is_file():
                    bundle.write(path, path.relative_to(current_prefix).as_posix())
    else:
        with tarfile.open(candidate, "w:gz") as bundle:
            for path in current_prefix.rglob("*"):
                if path.is_file():
                    bundle.add(path, arcname=path.relative_to(current_prefix).as_posix())

    provenance = args.workdir / "wolf-seed-provenance.txt"
    provenance.write_text(
        "\n".join([
            f"source revision: {args.source_sha}",
            f"platform: {args.platform}",
            f"seed: {seed_origin}",
            f"seed bundle sha256: {sha256(seed_archive)}",
            f"current Go-recovery bundle sha256: {sha256(current_archive)}",
            f"generation B sha256: {hash_b}",
            f"generation C sha256: {hash_c}",
            f"candidate bundle sha256: {sha256(candidate)}",
            f"Go-blocked fixture: passed ({fixture_output_text})",
            "seed chain status: initialized from Go recovery" if not selected_seed else "seed chain status: independently rebuilt from prior Wolf seed",
            "",
        ]),
        encoding="utf-8",
    )
    print(provenance.read_text(encoding="utf-8"))
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, RuntimeError, ValueError, json.JSONDecodeError) as error:
        print(f"Wolf seed verification failed: {error}", file=sys.stderr)
        raise SystemExit(1)
