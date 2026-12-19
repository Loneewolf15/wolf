#!/usr/bin/env python3
"""Smoke-test a promoted Wolf seed bundle by rebuilding and running Wolf code."""

from __future__ import annotations

import argparse
import json
import os
import pathlib
import re
import sys
from pathlib import PurePosixPath, PureWindowsPath

from promote_wolf_seed_release import PLATFORMS, read_provenance, sha256
from verify_wolf_seed import extract_bundle, run


def run_smoke_command(
    args: list[str], env: dict[str, str], cwd: pathlib.Path | None = None
) -> str:
    try:
        return run(args, env=env, cwd=cwd)
    except RuntimeError as error:
        if os.name == "nt" and "(3221225781)" in str(error):
            raise RuntimeError(
                "Windows could not load the compiler because a required runtime DLL is missing or has an incompatible ABI. "
                "Put the matching MSYS2 UCRT64 bin directory on PATH, then retry. "
                f"Original process error: {error}"
            ) from error
        raise


def verify_release_checksums(release_dir: pathlib.Path) -> None:
    checksums: dict[str, str] = {}
    for line in (release_dir / "SHA256SUMS").read_text(encoding="utf-8").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  (wolf-seed-(?:linux|windows)-x64\.(?:tar\.gz|zip))", line)
        if not match:
            raise ValueError(f"invalid release checksum line: {line!r}")
        if match.group(2) in checksums:
            raise ValueError(f"duplicate checksum entry: {match.group(2)}")
        checksums[match.group(2)] = match.group(1)
    expected_names = {details[0] for details in PLATFORMS.values()}
    if checksums.keys() != expected_names:
        raise ValueError("SHA256SUMS must list exactly the Linux and Windows seed bundles")
    for name, expected_hash in checksums.items():
        archive = release_dir / name
        if not archive.is_file() or sha256(archive) != expected_hash:
            raise ValueError(f"release checksum mismatch: {name}")


def verify_portable_manifest(manifest_path: pathlib.Path) -> None:
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    linker = manifest.get("linker", "")
    if not linker or PurePosixPath(linker).name != linker or PureWindowsPath(linker).name != linker:
        raise ValueError("seed manifest linker must be a PATH-resolved executable name")
    for field in ("compiler", "runtime_object", "runtime_api_object", "runtime_cgi_object"):
        value = manifest.get(field)
        if value and (PurePosixPath(value).is_absolute() or PureWindowsPath(value).is_absolute()):
            raise ValueError(f"seed manifest {field} contains an absolute build-machine path")
    args = []
    for field in ("link_args", "link_prefix", "link_suffix"):
        values = manifest.get(field, [])
        if not isinstance(values, list) or any(not isinstance(item, str) for item in values):
            raise ValueError(f"seed manifest {field} must be a string array")
        args.extend(values)
    for index, arg in enumerate(args):
        path = None
        if arg == "-L" and index + 1 < len(args):
            path = args[index + 1]
        elif arg.startswith("-L") and len(arg) > 2:
            path = arg[2:]
        elif arg.startswith("-Wl,-rpath,"):
            path = arg.removeprefix("-Wl,-rpath,")
        if path and (PurePosixPath(path).is_absolute() or PureWindowsPath(path).is_absolute()):
            raise ValueError(f"seed manifest linker arguments contain absolute search path: {path}")
        if PurePosixPath(arg).is_absolute() or PureWindowsPath(arg).is_absolute():
            raise ValueError(f"seed manifest linker arguments contain an absolute build-machine path: {arg}")


def smoke_bundle(release_dir: pathlib.Path, platform: str, source_sha: str, workdir: pathlib.Path) -> str:
    try:
        archive_name, workflow_platform = PLATFORMS[platform]
    except KeyError as error:
        raise ValueError(f"unsupported platform: {platform}") from error
    if not re.fullmatch(r"[0-9a-fA-F]{40}", source_sha):
        raise ValueError("source revision must be a 40-character Git commit SHA")
    verify_release_checksums(release_dir)

    archive = release_dir / archive_name
    provenance_path = release_dir / f"wolf-seed-{platform}-provenance.txt"
    if not provenance_path.is_file():
        raise ValueError(f"release omitted {provenance_path.name}")
    provenance = read_provenance(provenance_path)
    if provenance.get("source revision", "").lower() != source_sha.lower():
        raise ValueError("seed source revision does not match the selected workflow run")
    if provenance.get("platform") != workflow_platform:
        raise ValueError("seed provenance names an unexpected platform")
    if provenance.get("seed chain status") != "independently rebuilt from prior Wolf seed":
        raise ValueError("seed is not an independent Wolf-built seed")
    if provenance.get("go-blocked fixture") != "passed (wolf-seed-ok)":
        raise ValueError("seed workflow's Go-blocked fixture did not pass")
    compiler_hash = provenance.get("generation c sha256", "").lower()
    if not re.fullmatch(r"[0-9a-f]{64}", compiler_hash):
        raise ValueError("seed provenance has no valid compiler generation C hash")
    if provenance.get("generation b sha256", "").lower() != compiler_hash:
        raise ValueError("seed workflow generations B and C do not match")
    if provenance.get("candidate bundle sha256", "").lower() != sha256(archive):
        raise ValueError("seed archive hash does not match its provenance")

    windows = platform == "windows"
    compiler_name = "wolf.exe" if windows else "wolf"
    workdir.mkdir(parents=True, exist_ok=True)
    prefix = extract_bundle(archive, workdir / "prefix")
    manifest = prefix / "lib" / "wolf" / "selfhost-toolchain.json"
    verify_portable_manifest(manifest)
    compiler_a = prefix / "bin" / compiler_name
    if not compiler_a.is_file() or sha256(compiler_a) != compiler_hash:
        raise ValueError("released bundle does not contain the attested Wolf-built seed compiler")

    repository = pathlib.Path.cwd()
    compiler_source = repository / "src" / "compiler" / "main.wolf"
    compiler_project = repository / "src" / "compiler"
    generation_b = workdir / compiler_name
    generation_c = workdir / ("wolf-c.exe" if windows else "wolf-c")
    project_dir = workdir / "fixture-project"
    project_dir.mkdir()
    fixture_source = project_dir / "main.wolf"
    fixture_source.write_text('print("wolf-release-seed-ok")\n', encoding="utf-8")
    fixture_output = project_dir / ("fixture.exe" if windows else "fixture")

    guard_dir = workdir / "go-guard"
    guard_dir.mkdir()
    guard = guard_dir / ("go.cmd" if windows else "go")
    if windows:
        guard.write_text("@echo unexpected Go invocation 1>&2\r\n@exit /b 97\r\n", encoding="utf-8")
    else:
        guard.write_text("#!/bin/sh\necho 'unexpected Go invocation' >&2\nexit 97\n", encoding="utf-8")
        guard.chmod(0o700)
    env = os.environ.copy()
    env["PATH"] = str(guard_dir) + os.pathsep + env.get("PATH", "")
    args = ["build", "--manifest", str(manifest), "--project", str(compiler_project), "--strict", "--no-opt"]
    run_smoke_command([str(compiler_a), *args, "-o", str(generation_b), str(compiler_source)], env)
    run_smoke_command([str(generation_b), *args, "-o", str(generation_c), str(compiler_source)], env)
    hash_b, hash_c = sha256(generation_b), sha256(generation_c)
    if hash_b != hash_c or hash_c != compiler_hash:
        raise RuntimeError(f"released compiler rebuild mismatch: A={compiler_hash}, B={hash_b}, C={hash_c}")
    run_smoke_command([str(generation_c), "build", "--manifest", str(manifest), "--project", str(project_dir), "--strict", "-o", str(fixture_output), str(fixture_source)], env)
    output = run_smoke_command([str(fixture_output)], env)
    if output != "wolf-release-seed-ok":
        raise RuntimeError(f"released compiler fixture returned {output!r}")

    # Use a relative entry path while --project provides the absolute project
    # directory. Discovery must recognize both spellings as the same source,
    # otherwise the entry's top-level statements execute twice.
    relative_output = project_dir / ("fixture-relative.exe" if windows else "fixture-relative")
    relative_source = ".\\main.wolf" if windows else "./main.wolf"
    relative_args = [
        "build",
        "--manifest",
        str(manifest),
        "--project",
        str(project_dir),
        "--strict",
    ]
    run_smoke_command(
        [str(generation_c), *relative_args, "-o", str(relative_output), relative_source],
        env,
        cwd=project_dir,
    )
    relative_result = run_smoke_command([str(relative_output)], env, cwd=project_dir)
    if relative_result != "wolf-release-seed-ok":
        raise RuntimeError(f"relative-path fixture returned {relative_result!r}")

    return (
        f"{platform}: extracted seed rebuilt B=C=installed A ({hash_c}); "
        "Go-blocked fixture passed with absolute and relative source paths"
    )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--release-assets", type=pathlib.Path, required=True)
    parser.add_argument("--platform", choices=tuple(PLATFORMS), required=True)
    parser.add_argument("--source-sha", required=True)
    parser.add_argument("--workdir", type=pathlib.Path, required=True)
    args = parser.parse_args()
    try:
        print(smoke_bundle(args.release_assets, args.platform, args.source_sha, args.workdir))
    except (OSError, RuntimeError, ValueError) as error:
        print(f"Wolf seed bundle smoke failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
