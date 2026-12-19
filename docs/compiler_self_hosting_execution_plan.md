# Wolf Compiler Self-Hosting Execution Plan

**Scope:** achieve a verified Wolf compiler bootstrap on Linux and Windows.
Only work that directly advances this endpoint is in scope until the exit
criteria are met. Go remains the documented stage-0 bootstrap input. Go
retirement, LLVM/C++ removal, C runtime replacement, AI/model work, hosting,
internationalization, and other product tracks are locked until this plan
passes.

**Status date:** 2026-12-08.

## Goal and endpoint

From a clean checkout on each supported host, a documented bootstrap compiler
builds Wolf compiler generation A. A builds generation B from the complete
Wolf compiler source project. B builds generation C. A, B, and C each pass the
same compiler conformance corpus, including expected diagnostics for rejected
programs, and each can compile and run the compiler's representative Wolf
fixture. The build records source revision, bootstrap/toolchain versions,
target, and A/B/C artifact hashes. Linux and Windows CI must pass this process
independently without reusing generated files from another host or workflow
run.

This is **compiler self-hosting**, not Go independence. The initial Go-built
stage 0 is allowed and retained as the documented recovery path. A/B/C must be
produced by Wolf generations after stage 0; later removal of Go is its own
unlock gate.

## Current evidence and gaps

- On 2026-12-07, a fresh-output Windows run passed
  `WOLF_SELFHOST_FRESH=1 go test -timeout 50m ./cmd/wolf -run
  '^TestSelfHostCompiler$' -count=1` in 994 seconds. It built stage-0 A, then
  A/B/C, assembled and verified compiler LLVM, and passed the included
  Go/A/B/C conformance fixtures. The exact LLVM output from A and B was
  byte-identical (SHA-256
  `39779D91D60BB8D7F43876A8B2A02C3594EA7CB78C3A93DACFB898F7B6C7C9D4`).
  This run used a unique empty output directory, but the source worktree was
  dirty, so it is not the clean-checkout CI proof required by Gate 5.
- The same run caught and fixed an undeclared `strval` call in the Wolf LLVM
  emitter. The new targeted regression checks the runtime declaration, typed
  argument, and `llvm-as` acceptance.
- The existing `build-and-test` workflow remains Ubuntu-only for the broad
  suite. The clean Linux/Windows self-host matrix is published. Its first Linux
  run exposed a workflow ordering bug: the clean-check ran after the job wrote
  its own provenance file. The check now runs before that file is created.
- The hosted Windows self-host job installed LLVM with MSYS2, but its UCRT64
  tools directory was not on PowerShell's PATH. CI now adds the action's
  reported MSYS2 location plus `ucrt64/bin` to the current and later steps.
- The next Windows run exposed a toolchain mix: a runner-wide Clang used its
  own headers with the MSYS2 Windows headers. Wolf now prefers UCRT GCC for
  C runtime compilation and linking on Windows, while retaining Clang-first
  behavior on Unix.
- The repository-wide formatting gate also caught older unformatted Go files.
  Those files were formatted before rerunning the workflow.
- The broad job's `ubuntu-latest` runner resolved to Ubuntu 26.04, where
  installing `libmysqlclient-dev` attempted to configure MySQL Server 8.4 and
  failed in its package setup. The job is now pinned to Ubuntu 24.04 to keep its
  tested dependency environment stable.
- The first public Linux seed was built on Ubuntu 24.04 and required
  `GLIBC_2.38`, so it cannot start on Ubuntu 23.04 (`GLIBC_2.37`). Compiler
  self-host, seed rebuild, and release smoke jobs now use Ubuntu 22.04 as the
  Linux artifact baseline and install LLVM 15, which is available for Jammy and
  supports the opaque-pointer IR Wolf emits. The first rebuild on that baseline may explicitly
  reinitialize from the attested Go-recovery bundle if its prior seed reports
  a missing `GLIBC_*` symbol version; provenance records that run as chain
  initialization, which the release promotion gate rejects. A later run must
  rebuild independently from the new compatible Wolf seed. The runtime's
  io_uring accept and completion-ring code also now supports liburing 2.3,
  falling back to re-armed single-shot accept if multishot accept is unavailable.
- The current roadmap defines full self-hosting as milestones 0–5 passing in
  CI. Its own status says compiler feature parity and cross-platform gates
  remain open.
- The current Windows worktree contains hundreds of modified/generated paths.
  Preserve them. Do not treat that state as a clean-checkout result or discard
  it to manufacture one.
- Local WSL returns `Wsl/E_ACCESSDENIED`; direct Linux-host verification needs
  a hosted Linux runner or the user's Ubuntu machine.
- The Windows compiler self-host test skips the POSIX-only API/CGI runtime
  variants. That does not invalidate the compiler A/B/C result; those runtime
  variants remain outside this compiler-only endpoint.

## Gates

### Gate 0 — Freeze the evidence boundary

1. Preserve the current worktree and record its revision and dirty state.
2. Identify the compiler source/test inputs for the gate; exclude generated
   output, unrelated benchmarks, AI experiments, and runtime product tests.
3. Run only in a fresh, unique build directory. Never reuse A/B/C outputs from
   another run or OS.
4. Record `go version`, LLVM tools, C compiler/linker versions, OS/architecture,
   compiler flags, and hashes for source inputs and generated A/B/C binaries.

**Pass:** an auditable run can be attributed to exact inputs and tools, and
does not consume stale artifacts.

### Gate 1 — Stage-0 bootstrap builds A

1. Start from a clean checkout and an empty build-output directory.
2. Invoke the documented recovery bootstrap once to build compiler A and its
   host runtime/manifest.
3. Assert all expected outputs exist, target metadata matches the host, and
   diagnostics report any unavailable optional target runtime.
4. Run A on a small compiler fixture and verify the emitted WIR/LLVM.

**Pass:** A was created from current Wolf sources and the declared stage-0
bootstrap; no old binary or cached LLVM file can satisfy the test.

### Gate 2 — A builds B from the complete compiler project

1. Have A compile the entire `src/compiler` project in strict mode.
2. Verify the LLVM module, link B, and capture the complete logs and hashes.
3. Run B on compiler fixtures and confirm its diagnostics and results.
4. Prove the step did not invoke the Go compiler or Go CLI.

**Pass:** B is built from current Wolf compiler sources by A and passes the
shared compiler corpus.

### Gate 3 — B builds C and reaches a fixed point

1. Have B compile the complete compiler project in strict mode.
2. Verify the output, link C, and record its inputs and hash.
3. Run C on the same compiler corpus and representative Wolf program.
4. Compare normalized compiler outputs across A/B/C. Require exact binary
   equality only if the build is designed to be reproducible; otherwise record
   and explain remaining binary differences while requiring semantic parity.

**Pass:** B builds C without Go participating, and A/B/C behave equivalently
over the declared corpus.

### Gate 4 — Complete compiler conformance

1. Build a source-feature inventory from Wolf compiler source and the Go
   compiler's accepted parser/type-checker behavior.
2. Map each supported construct and diagnostic contract to at least one test.
3. Run valid and invalid fixtures through Go stage 0 and A/B/C; compare
   observable behavior, generated module validity, and expected diagnostics.
4. Add regression cases for every gap found. Unsupported constructs must fail
   explicitly; silent acceptance or dropped AST operations fail the gate.
5. Include optimized and unoptimized compiler builds and prove output
   equivalence for the compiler corpus.

**Pass:** every construct used by the compiler project is covered; all
documented compiler CLI paths in scope behave consistently across generations.

### Gate 5 — Clean Linux and Windows CI

1. Run the same bootstrap and compiler conformance command on separate clean
   Linux and Windows hosted runners.
2. Pin the runner OS families and Go bootstrap version; verify/log LLVM and C
   tool versions on each run.
3. Use OS-specific prerequisite setup, but the same Wolf fixtures and pass/fail
   assertions.
4. Upload a small provenance artifact containing revision, OS/architecture,
   tool versions, A/B/C hashes, test result, and relevant failure logs.
5. Require both host jobs to pass before merging changes that affect compiler
   bootstrap or semantics.

The workflow checks that LLVM and a native C linker are present, verifies that
the runner starts from a clean checkout, and saves the full self-host test log
alongside generated compiler hashes even when a test step fails. This makes a
red CI result diagnosable from its artifact instead of relying only on the
short summary shown by the runner.

**Pass:** both operating systems independently build and test A/B/C from clean
source; no Linux claim rests only on Windows cross-compilation or local notes.

#### Manual reproduction commands

Run these from the repository root. The fresh flag makes each attempt use a
new output directory. Go is the declared stage-0 bootstrap; LLVM and a native
C linker are required by the current bootstrap path.

On Ubuntu, install the same host packages as CI, then run the bootstrap test:

```sh
sudo apt-get update
sudo apt-get install -y clang llvm liburing-dev libcurl4-openssl-dev \
  libsodium-dev libssl-dev libhiredis-dev libmariadb-dev pkg-config
WOLF_SELFHOST_FRESH=1 go test -timeout 50m ./cmd/wolf \
  -run '^TestSelfHostCompiler$' -count=1
```

On Windows PowerShell, install Go and use an MSYS2 UCRT64 environment with
GCC, LLVM, libsodium, OpenSSL, MariaDB client libraries, and pkgconf available
on `PATH`, then run:

```powershell
$env:WOLF_SELFHOST_FRESH = "1"
go test -timeout 50m ./cmd/wolf -run '^TestSelfHostCompiler$' -count=1
```

#### Local Linux and Windows results (2026-12-08)

WSL2 Ubuntu is available and the fresh Linux self-host test was run from the
mounted repository (`/mnt/c/Users/USER/Pictures/wolf-lang`). The host reported
Linux x86_64, Go 1.26.8, LLVM/Clang 21.1.8, and the required native libraries.
This Go version differs from the repository's pinned bootstrap version, so this
run is useful local evidence but is not a replacement for pinned CI.

The first fresh run produced A, B, and C with identical LLVM output hashes
for all 15 compiler fixtures, but the CGI smoke crashed when a handler set a
response header. The cause was that the CGI context has no per-request arena,
while `wolf_http_res_header` assumed one existed. It now falls back to the
initialized request allocator, as response-body writing already does.

After that fix, the same fresh command passed on WSL Ubuntu:
`ok wolf/cmd/wolf 190.789s`. This includes the A/B/C build, conformance,
installation checks, API smoke, and CGI smoke. The fresh outputs are in
`.wolf-cache/runs/selfhost-994381040`.

A final hardening pass made CGI response-header storage reject incomplete
header pairs if either allocation fails, setting the response status to 500.
The fresh Linux gate passed again with that guard:
`ok wolf/cmd/wolf 264.268s`.

A fresh Windows candidate based on the published `main` snapshot passed after
including the watcher fallback, native launcher, and calculator fixture:
`ok wolf/cmd/wolf 956.178s`. It built compiler A/B/C, completed the compiler
conformance and install checks, and verified the optimized calculator build
and execution. It skipped the POSIX-only API/CGI runtime test as configured.
Windows used Go 1.27.3 and Linux used Go 1.26.8; both differ from the Go 1.22
CI pin in `go.mod`.

#### Hosted Linux and Windows results (2026-12-08)

Workflow run [92](https://github.com/Loneewolf15/wolf/actions/runs/48207630607)
passed all three jobs from clean checkouts: broad build and test, Linux A/B/C
self-host, and Windows A/B/C self-host. Both self-host jobs saved provenance
artifacts with compiler hashes and test logs:
[Linux artifact](https://github.com/Loneewolf15/wolf/actions/runs/48207630607/artifacts/16239102281),
[Windows artifact](https://github.com/Loneewolf15/wolf/actions/runs/48207630607/artifacts/16240460181).
The same run passed the direct machine-code bundle smoke check. This closes
Gate 5's hosted cross-platform verification requirement.

Earlier hosted runs caught and fixed three issues: a provenance file was
created before checking checkout cleanliness; the broad job selected a newer
Ubuntu image with incompatible system package behavior; and Windows mixed
runner-wide Clang headers with MSYS2 headers. The final run also confirmed all
required fixture and packaging files are included in the source snapshot.

### Gate 6 — Publish the self-hosting endpoint

1. Document the stage-0 recovery command and the clean A/B/C verification
   command in the README and this plan.
2. Record the passing Linux and Windows CI run and their provenance artifacts.
3. Keep the Go stage-0 recovery path explicit; it is not Go independence.

**Endpoint:** a contributor can start from source on Linux or Windows, follow
the bootstrap instructions, obtain equivalent A/B/C compilers, and verify the
full compiler conformance suite. Only then may the next independent track,
Go-independent compilation, unlock.

**Status:** Gates 0–6 are documented and the compiler self-host endpoint is
verified. Hosted workflow run [92](https://github.com/Loneewolf15/wolf/actions/runs/48207630607)
passed the Linux and Windows clean A/B/C jobs and the broad build/machine-code
smoke job. The README now describes the current capability and recovery path
without claiming Go or LLVM independence.

## Next gate: Go-independent compiler rebuild

Compiler self-hosting is now proven, but the current bootstrap still starts
with the Go recovery CLI. The next gate keeps that recovery path available and
proves the installed Wolf compiler can rebuild later compiler generations
without Go.

The staged approach follows the bootstrap pattern used by established
compilers: a known stage-0 tool builds the first native compiler, then that
compiler builds the next stage, and a later stage checks the same source again.
The Rust Compiler Development Guide describes stage 0 as prebuilt, stage 1 as
built from source by stage 0, stage 2 as rebuilt by stage 1, and stage 3 as a
same-result check ([bootstrap stages](https://rustc-dev-guide.rust-lang.org/building/bootstrapping/what-bootstrapping-does.html)).
For Wolf, the corresponding test starts with the already-supported Go
bootstrap to create A, then blocks Go from PATH while A emits B and B emits C.
The test also installs A and verifies it can build an application under the
same Go-blocked environment.

1. Add a cross-platform test that creates a failing `go` command early in
   PATH, then runs installed compiler A on `src/compiler/main.wolf` with
   `--emit-llvm --no-opt` to produce generation B's LLVM.
2. Use B under the same Go-blocked environment to emit generation C's LLVM.
   Keep the existing native linker and runtime manifest for turning those
   modules into executables; neither the compiler generations nor the fixture
   compilation may invoke Go.
3. Run C on a known fixture and check its output. Keep the existing A/B/C
   conformance checks and Linux/Windows clean hosted jobs.
4. Record the exact command, result, host, and output hashes. Retain Go stage 0
   as recovery until a Wolf-built bootstrap bundle is released and reproducibly
   rebuilds itself on both systems.

**Pass:** clean Linux and Windows jobs start from the current recovery path,
then block Go while A emits B, B emits C, and C compiles a fixture that runs
with the expected result. LLVM tools, native linker, and runtime bundle remain
dependencies at this gate.

**Status: complete.** The complete `TestSelfHostCompiler` test passed locally
on Windows with `WOLF_SELFHOST_FRESH=1`. GitHub Actions workflow run
[95](https://github.com/Loneewolf15/wolf/actions/runs/48238920226) passed the
clean Linux and Windows self-host jobs and the full build/test job. The test
also confirmed invalid syntax and unresolved names are rejected by all three
compiler generations.

Hosted provenance artifacts:

- [Linux compiler self-host](https://github.com/Loneewolf15/wolf/actions/runs/48238920226/artifacts/16253034675), SHA-256 `5564b8e93c3a96b368c9d9d77cf2adf11089ed308cb014d41f412272fc6267a2`
- [Windows compiler self-host](https://github.com/Loneewolf15/wolf/actions/runs/48238920226/artifacts/16254495859), SHA-256 `c67e8e1cbdea07252c391b7837d639b92010ff33527aea41611cb2d366ca135e`

This gate proves the compiler-generation steps can proceed without Go once A
exists. It does not remove Go from the initial stage-0 bootstrap or optional
Go plugins, and LLVM, a native linker, and the bundled C runtime remain build
dependencies.
This gate closes Go independence for the compiler-generation steps, not for
every Wolf subsystem or optional Go plugin.

## Locked roadmap after the self-host endpoint

These are ordering notes only. They are not active until Gates 0–6 above pass.

1. **Go-independent release path:** build and publish platform-specific Wolf
   bootstrap bundles that can create A without Go, then prove each bundle
   rebuilds B and C on Linux and Windows. Retain a documented recovery artifact
   until those bootstraps are reproducible.
2. **LLVM-independent backend:** grow the existing Wolf-owned machine backend
   until it covers the supported language and runtime ABI, then compare its
   behavior against LLVM on the full compiler conformance corpus before
   changing the default.
3. **C/C++-independent runtime and linking:** replace each remaining C runtime
   or native-toolchain dependency behind tests and publish an inventory first.
   The current compiler path has a C runtime; do not claim a C++ dependency
   unless the inventory finds one.
4. **Linux and Windows product support:** keep the self-host bootstrap green
   on both hosts, then expand the user-facing build, install, runtime, and
   failure-path matrix beyond the compiler gate.
5. **Safe-by-default language rules:** document memory and control-flow
   guarantees, add positive and negative compiler tests, and define what
   explicit unsafe code permits.
6. **Unsafe and hardened execution controls:** add explicit opt-in boundaries
   and enforceable runtime policies; test hostile inputs and isolation before
   calling the AI/model execution path hardened.
7. **Internationalization:** establish UTF-8 source, diagnostics, and CLI
   behavior, then add locale-aware messaging without changing stable error
   identifiers relied on by tools and agents.

## Next implementation gate: relocatable compiler installation

The current `wolf install` copies the compiler and runtime, but writes absolute
paths into the installed manifest. That ties the toolchain to the directory
where it was first installed and prevents distributing a portable bundle.
Rustup provides a useful packaging lesson: compiler components are host-target
specific, and cross-compilation still requires the matching external linker
and related tools ([components](https://rust-lang.github.io/rustup/concepts/components.html),
[cross-compilation](https://rust-lang.github.io/rustup/cross-compilation.html)).
Wolf should make its own compiler and runtime relocatable while accurately
listing LLVM, linker, and system-library dependencies that remain external.

1. Keep accepting existing absolute bootstrap-manifest paths.
2. Write installed compiler and runtime paths relative to the installed
   manifest, then resolve those paths relative to the manifest directory when
   building or installing again.
3. Extend the install regression to move the whole prefix, hide the original
   bootstrap runtime, and compile and run a Wolf fixture from outside the
   repository with Go blocked.
4. After the moved-prefix test passes, package per-host bundles and record
   the LLVM, native linker, and system-library requirements for each host.

**Pass:** a Wolf-installed toolchain works after its directory is moved on both
hosts, with no Go invocation. This proves compiler/runtime relocation; it does
not yet bundle LLVM, the native linker, or third-party system libraries.

**Status: complete.** The complete `TestSelfHostCompiler` test passed locally
on Windows with a fresh cache in 832.530 seconds, including prefix relocation,
build and run from outside the checkout, hidden bootstrap runtime, and the Go
invocation guard. GitHub Actions run [97](https://github.com/Loneewolf15/wolf/actions/runs/48242948998)
passed the clean Linux and Windows self-host jobs and the full build/test job.

- [Linux compiler self-host artifact](https://github.com/Loneewolf15/wolf/actions/runs/48242948998/artifacts/16254129662), SHA-256 `51d528e245e724f9da4f58ea85d701492ae62cf1d22046362956c3866af4a02a`
- [Windows compiler self-host artifact](https://github.com/Loneewolf15/wolf/actions/runs/48242948998/artifacts/16255244214), SHA-256 `97ad279df56fb5dbe0c2bb5ba54b1caec53c1405fc6c0e97c2477dfb7aa3baa7`

The next packaging gate creates per-host compiler bundles from the verified
relocated install prefix. The bundle must include the compiler, runtime, and
manifest, plus a plain-text inventory of external tools and system-library
requirements. It is not a claim that these dependencies have been removed.

## Host-specific compiler bundle

1. Have clean Linux and Windows self-host jobs package only the installed
   `relocated-prefix` produced by the passing relocation test.
2. Include the compiler, runtime object, relative-path manifest, and package
   note with the source revision and external LLVM/linker/system-library
   requirements.
3. Publish CI artifacts with platform names and checksums. Keep these as
   verification artifacts until extraction and a Go-blocked compile/run smoke
   test succeeds on each host.

**Status: complete.** GitHub Actions run
[99](https://github.com/Loneewolf15/wolf/actions/runs/48487010701) passed all
three jobs. Each host job archived its relocated install prefix, extracted the
archive, put a failing Go sentinel first on PATH, and built and ran the
`wolf-bundle-ok` fixture before uploading that exact archive:

- [Linux x64 toolchain](https://github.com/Loneewolf15/wolf/actions/runs/48487010701/artifacts/16373740138), SHA-256 `348d744f0ee86f882c42483df4c2aba3668f1e01dfdb6851aca76bfa8c0ed2cd`
- [Windows x64 toolchain](https://github.com/Loneewolf15/wolf/actions/runs/48487010701/artifacts/16372699330), SHA-256 `5e1c764ff1fb210d82b694fb5266d6d8d60ca72ad522c26be1bee2bc1eb97c5a`

These are CI verification artifacts, not release packages. They still require
the host LLVM tools, linker, and listed system libraries to compile applications.

## Rebuild from the published Wolf seed

A compiler cannot be built from its own source with no compiler binary at all:
bootstrapping needs a seed executable. The practical Go-independence milestone
is to publish the verified A bundle as that seed, so Wolf developers do not
need Go installed to rebuild the compiler. CI may still use the Go recovery
compiler to create release seed A until another trusted seed-generation path
is established.

1. On each clean host, extract the exact A bundle and block Go from PATH.
2. Use A's `wolf build --no-opt` to compile `src/compiler/main.wolf` into B;
   use B to build C from the same Wolf sources.
3. Use C to build and run a Wolf fixture. Keep LLVM, the native linker, and
   system libraries explicit as host prerequisites.
4. Record archive hashes and smoke output. Keep the Go recovery path for
   release engineering until a separate seed-generation path is established.

**Status: complete.** GitHub Actions run
[48614298063](https://github.com/Loneewolf15/wolf/actions/runs/48614298063)
passed the full build/test job and the clean Linux and Windows self-host jobs.
Each host extracted its exact archive, put a failing Go sentinel first on PATH,
then built B from A, C from B, and a runnable fixture from C. Both reported
`wolf-bundle-ok`.

The bundle test exposed a runtime bug: JSON object values kept nested arrays in
a tagged wrapper, while `wolf_index_get` checked the wrapper as if it were the
array. Indexing values such as linker flags therefore returned null in compiler
B. `wolf_index_get` and `wolf_index_set` now unwrap tagged arrays and maps, and
the A/B/C conformance suite includes a nested JSON array regression.

- [Linux compiler bundle](https://github.com/Loneewolf15/wolf/actions/runs/48614298063/artifacts/16438131023), SHA-256 `ea8d3163dc76a0b108af65da4d2f97cc250c34fe2678560c5403684e56c3bad2`
- [Windows compiler bundle](https://github.com/Loneewolf15/wolf/actions/runs/48614298063/artifacts/16437549223), SHA-256 `a90331bb7b5b29d818e3988c0357e88ea785b54ed124e146a9f2b06e3c4ad88c`

This proves that developers can rebuild B and C and build a fixture from the
verified seed bundles without Go installed. The seed A in CI is still created
by the Go recovery path, and the bundles still need LLVM, a native linker, and
the listed system libraries. These CI artifacts are verification outputs, not
official release packages.

## Next implementation gate: Stage 2 compiler reproducibility

The no-Go A/B/C smoke proves each compiler generation can build the next and
that C can build an application. It does not yet prove the compiler output has
converged to identical bits. The next check compares B and C directly.

1. Hash each generated compiler immediately after the extracted bundle builds
   B and B builds C.
2. Require the hashes to match on Linux and Windows.
3. Store both hashes in the bootstrap provenance alongside the seed archive
   hash and the fixture output.
4. If they differ, compare the compiler-generated LLVM, linker arguments, and
   build inputs before accepting the gate; do not mask the mismatch.

The first Windows run exposed a real platform difference: B and C emitted
identical LLVM, but their PE executable hashes differed. A local MinGW probe
confirmed the GNU linker inserts the current time into PE output by default;
linking the same source twice produced different hashes, while
`-Wl,--no-insert-timestamp` made them match. The Windows compiler link now adds
that deterministic-link flag, and a focused unit test checks Windows-only
insertion and avoids duplicates.

**Gate result:** passed on both platforms in [CI run 48626783865](https://github.com/Loneewolf15/wolf/actions/runs/48626783865). That run tested the pull-request merge tree at `f2ab7179c22933d3ba31901d2d1e91778eaf91ae`, containing branch commit `13c2e5e97242c71de20015be791134fc6ff34847`.

| Platform | B = C SHA-256 | Seed bundle SHA-256 | Go-blocked fixture |
| --- | --- | --- | --- |
| Linux x64 | `80a883e827adf2b1d800162214779f922f37a2148fd515084b1fa2c926d08552` | `07b4d10ac33d135bf3c5fe5672fa0cea933c52e50ba3d5d40242b098d139157d` | passed (`wolf-bundle-ok`) |
| Windows x64 | `fe58265ddd4b8b44d16ad6dcc7162411d8e1152621f9b378e1db78220ce75f74` | `654167266a92a38c1dfea3e1e1886fc601d7aad79df91af21dcd54d78f7794c0` | passed (`wolf-bundle-ok`) |

The output hashes are platform-specific, as expected; B and C match exactly
within each platform. The packages remain verification artifacts, not public
release bundles, and still need LLVM, a native linker, and system libraries.

**Pass:** B and C are byte-identical on both hosts, and C still builds and runs
the Go-blocked fixture.

## Completed gate: independent seed rebuild

The user-facing compiler rebuild is now Go-free once a seed bundle exists. The
remaining Go dependency is how the first seed A is created and verified.

1. Define a documented seed trust process: source revision, build inputs,
   compiler/runtime hashes, and reproducible CI provenance.
2. Use a previously verified Wolf seed to produce the next seed candidate on
   each host, then compare its behavior and generated compiler hashes with the
   Go-recovery seed.
3. Keep the Go recovery build as a documented fallback for initializing a
   compiler seed chain from scratch.

**Pass:** a later `main` build starts from the prior Wolf-produced seed and
passes the Go-blocked rebuild on Linux and Windows. This gate is now closed;
packaging and publishing a user-facing release remains a separate task.

### Seed workflow implementation plan

Use a two-run chain rather than treating the current run's Go-built compiler as
an independent seed:

1. On successful pushes to `main`, attest each platform bundle with GitHub's
artifact-attestation service. Verify the signer workflow, source repository,
and `refs/heads/main` before consuming a bundle.
2. After a successful Wolf CI run on `main`, select the newest earlier
successful run that has both platform bundles. Prefer a bundle produced by a
prior Wolf-seed rebuild; use the Go-recovery bundle only to start the chain.
3. Download the current run's bundle as the runtime/linker reference and the
prior run's bundle as the compiler seed. Verify both attestations and their
recorded archive hashes before extraction.
4. With a Go sentinel first in `PATH`, use the prior Wolf compiler to build the
current `src/compiler/main.wolf`, then have that output rebuild itself. Require
the first output to match the current CI reference compiler byte-for-byte and
the two Wolf-built generations to match each other. Build and run the fixture.
5. Put the Wolf-built compiler into a candidate bundle with the current
runtime/manifest, record source and toolchain hashes, and attest the candidate.
Never publish it as a release until the candidate verifies on both hosts.

The first eligible push may have no prior CI bundle. In that case, report that
the Wolf-seed chain is initialized but do not call that run independent; the
next successful push can use its verified bundle. Artifacts with expired or
missing provenance must fail closed and require a new seed.

### Implemented seed rebuild automation

The `Wolf Seed Rebuild` workflow runs only after a successful `Wolf CI` push to
`main`. It verifies the current bundle and its bootstrap provenance, then
looks for the newest successful earlier Wolf-seed run whose source commit is
an ancestor of the current revision. Both the prior Wolf-built seed and the
current Go-recovery reference must carry valid GitHub attestations for the
expected workflow and `refs/heads/main`.

If no prior Wolf-seed artifact exists, the workflow uses the attested current
Go-recovery bundle solely to initialize the chain and labels the result that
way. It does not report that run as independent. For each platform it blocks
Go, rebuilds the compiler twice with Wolf, requires B and C to match and B to
match the current CI reference hash, builds and runs a fixture, then packages
C with the current runtime manifest as the next Wolf seed. The output bundle
and provenance are uploaded and attested for the next successful main run.

The first main-branch run initialized the seed chain successfully:
[Wolf Seed Rebuild run 48939877122](https://github.com/Loneewolf15/wolf/actions/runs/48939877122).
It initialized the chain from the attested Go-recovery bundles, then blocked
Go while rebuilding B and C with Wolf on both platforms. On each platform,
B and C were byte-identical, B matched that platform's current CI compiler,
and the compiled `wolf-seed-ok` fixture ran successfully. Both candidate
bundles and provenance files were attested for the next run.

The follow-on main build and seed run passed:
[Wolf CI run 49019505414](https://github.com/Loneewolf15/wolf/actions/runs/49019505414)
and [Wolf Seed Rebuild run 49021126019](https://github.com/Loneewolf15/wolf/actions/runs/49021126019).
Both platform provenance files identify run 48939877122 as the Wolf seed,
report `B = C`, match B to that revision's CI compiler, and report a passing
Go-blocked fixture. The chain status is `independently rebuilt from prior
Wolf seed` on Linux and Windows.

This closes the independent-seed rebuild gate: with a verified Wolf seed
installed, CI can rebuild the compiler on both platforms without invoking Go.
Go remains in the repository's recovery path for initializing a fresh seed
chain. This milestone does not remove Go from the repository, implement all
runtime/compiler services in Wolf, or remove LLVM, native linker, and system
library prerequisites. A packaged release with installation, upgrade,
recovery, and end-user verification is still a separate gate.

### Seed chain reinitialized for the path canonicalization runtime API

The relative-entry-path fix added the runtime symbol
`wolf_path_canonicalize`. The previously published seed predates that symbol,
so it could not declare the call while compiling the updated compiler. Both
platform seed jobs correctly rejected the old seed with an undefined LLVM
symbol error; no independent-rebuild claim was made for that attempt.

The verifier now recognizes this exact compatibility error and initializes
the chain from the attested current CI compiler. It still blocks Go while Wolf
builds B and C, compares B and C, builds and runs the fixture, and labels
provenance as initialized from Go recovery. Unrelated errors do not trigger
this fallback.

This transition passed in [Wolf Seed Rebuild run
50429944620](https://github.com/Loneewolf15/wolf/actions/runs/50429944620):

- Linux x64: B = C SHA-256
  `3e6589180cca8bb8b54b59d5219472aba5f0b23fc5f0f4c15a5959eb979bff13`;
  Go-blocked fixture passed.
- Windows x64: B = C SHA-256
  `d4b5393726b9fef29a2d3a02e5f8f80e0c79123d2d0130df103d8ae807156bdd`;
  Go-blocked fixture passed.
- Both platform provenance files say `seed chain status: initialized from Go recovery`.

**Next gate:** a later successful main-branch CI run must select this newly
Wolf-built seed and rebuild B/C independently on Linux and Windows. Only that
follow-up can restore the independent seed-chain status and unlock promotion
of a release candidate.

## Next gate: promote verified Wolf seeds as a draft release

The seed workflow currently produces short-lived CI artifacts. A manual
`Draft Wolf Compiler Seed Release` workflow now stages those artifacts for
review as a GitHub draft release. It accepts only a successful main-branch
Wolf Seed Rebuild run, verifies both platform attestations, and checks that
both provenance files identify the selected source revision, an independent
prior-Wolf seed, matching B/C hashes, passing Go-blocked fixtures, and archive
hashes that match the recorded values. It includes a checksum file and states
the remaining LLVM, linker, and system-library prerequisites.

The workflow creates a **draft** only. A human must review and publish it.
Before creating the draft, the workflow now downloads the exact candidate
assets into clean Linux and Windows jobs, rechecks their attestations and
checksums, and uses each extracted seed to rebuild A-to-B-to-C with Go blocked.
The manifest records the linker executable name rather than the bootstrap
runner's absolute path, so the installed compiler resolves it through `PATH`.
The smoke jobs install the documented host dependencies and add the Windows
UCRT64 runtime DLL directory to `PATH`. The final Wolf-built compiler must
match the installed seed, then build and run a fixture. The draft is created
only after both host jobs pass.

Reviewing the exact bundles from PR CI run
[49067024653](https://github.com/Loneewolf15/wolf/actions/runs/49067024653)
found another relocation leak: the Windows manifest still contained absolute
MSYS2 `-L` library paths under the runner's temporary directory. CI's earlier
archive smoke passed because it ran on the same runner installation, so it did
not prove that this path was portable. The manifest writer now removes
standard linker-installation and system-library search/rpath entries, stores
only placeholder paths for per-build output/object/runtime values, and fails
with a clear error if a custom absolute library path cannot be made portable.
The release smoke also rejects absolute build-machine paths in the extracted
manifest. The first Linux run caught a consumer that still required a literal
`main.o`; `wolf-native` now expands the explicit placeholders and resolves
relative compiler/runtime paths from the manifest directory, while retaining
compatibility with older manifests. Focused Go tests and the Python regression
suite pass locally. The updated Windows/Linux hosted run and the manual
main-branch release workflow have not yet verified the complete package.

This gate is complete only after an eligible independent seed run exercises
the workflow successfully and the resulting draft is reviewed. The workflow
does not bundle LLVM, the linker, or third-party system libraries, and it does
not retire Go from recovery or remove the C runtime.

## Execution order and stop rules

Work strictly in gate order. Gate 0 is first because the current worktree is
dirty; it must be preserved while clean-run inputs are isolated. Gate 1 is the
first implementation check. Do not advance when a gate has a failing test,
unexplained artifact drift, missing logs, or reused output. Fix the cause and
rerun the gate before continuing. Keep unrelated failures visible, but do not
fold unrelated runtime/product work into the compiler-self-hosting change.

## Research basis

- Rust Compiler Development Guide, [bootstrap stages](https://rustc-dev-guide.rust-lang.org/building/bootstrapping/what-bootstrapping-does.html): stage 0 is the prebuilt compiler, stage 1 is built from current source, stage 2 is rebuilt by the new compiler, and stage 3 can check the same-result property.
- Go, [installing from source](https://go.dev/doc/install/source): a self-hosting toolchain documents the bootstrap compiler and its minimum version instead of hiding that input.
- GitHub Docs, [OS matrix jobs](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/run-job-variations): one workflow can run the same job independently across operating systems.
- GitHub Docs, [secure use of Actions](https://docs.github.com/en/actions/reference/security/secure-use): immutable full commit SHAs are the strongest pin for workflow actions; existing repository action references should be audited when hardening CI.
- Reproducible Builds, [timestamps and inputs](https://reproducible-builds.org/docs/timestamps/): record source and build environment rather than using timestamps as a proxy for inputs; avoid timestamps and paths that make outputs drift.
- GitHub Docs, [artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations): bind generated artifacts to their workflow and source provenance, then verify the signer before use.
