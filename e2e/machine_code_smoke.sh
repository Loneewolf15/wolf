#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
compiler="${WOLF_NATIVE_COMPILER:-$repo_root/wolf_out/main}"
tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

bash "$repo_root/install/linux/package-machine-compiler.sh" "$compiler" "$tmpdir/wolf-machine-linux-amd64"
mkdir -p "$tmpdir/extracted"
tar -xzf "$tmpdir/wolf-machine-linux-amd64.tar.gz" -C "$tmpdir/extracted"
(cd "$tmpdir/extracted/wolf-machine-linux-amd64" && sha256sum -c SHA256SUMS)
compiler="$tmpdir/extracted/wolf-machine-linux-amd64/bin/wolf"
minimal_path="$tmpdir/minimal-path"
mkdir -p "$minimal_path"
ln -s /usr/bin/env "$minimal_path/env"
ln -s /usr/bin/sh "$minimal_path/sh"
ln -s /usr/bin/dirname "$minimal_path/dirname"
run_wolf() { PATH="$minimal_path" "$compiler" "$@"; }

mkdir -p "$tmpdir/source-only"
cat > "$tmpdir/source-only/main.wolf" <<'WOLF'
print("only the Wolf source is needed")
WOLF
run_wolf "$tmpdir/source-only/main.wolf" --strict --emit-machine "$tmpdir/source-only/app"
test "$("$tmpdir/source-only/app")" = "only the Wolf source is needed"

printf 'old artifact\n' > "$tmpdir/hello"
run_wolf "$repo_root/e2e/testdata/machine_print.wolf" --strict --emit-machine "$tmpdir/hello"
test -x "$tmpdir/hello"
test "$("$tmpdir/hello")" = "Wolf machine code works"
readelf -h "$tmpdir/hello" | grep -q 'Advanced Micro Devices X86-64'
if readelf -l "$tmpdir/hello" | grep -q INTERP; then
    echo "machine-code smoke output unexpectedly depends on a dynamic loader" >&2
    exit 1
fi

run_wolf "$repo_root/e2e/testdata/machine_multi_print.wolf" --strict --emit-machine "$tmpdir/multi"
test -x "$tmpdir/multi"
test "$("$tmpdir/multi")" = "$(printf 'first line\nsecond line')"

run_wolf "$repo_root/e2e/testdata/machine_return_math.wolf" --strict --emit-machine "$tmpdir/math-folded"
set +e
"$tmpdir/math-folded"
math_status=$?
set -e
test "$math_status" -eq 5

run_wolf "$repo_root/e2e/testdata/machine_return_math.wolf" --strict --no-opt --emit-machine "$tmpdir/math-runtime"
set +e
"$tmpdir/math-runtime"
math_status=$?
set -e
test "$math_status" -eq 5

check_exit() {
    source="$1"
    expected="$2"
    output="$tmpdir/$(basename "$source" .wolf)"
    run_wolf "$repo_root/e2e/testdata/$source" --strict --emit-machine "$output"
    set +e
    "$output"
    actual=$?
    set -e
    if [[ "$actual" -ne "$expected" ]]; then
        echo "$source: expected exit $expected, got $actual" >&2
        exit 1
    fi
}

while IFS='|' read -r source expected; do
    [[ -z "$source" || "$source" == \#* ]] && continue
    check_exit "$source" "$expected"
done < "$repo_root/e2e/testdata/machine_scalar_matrix.tsv"

if run_wolf "$repo_root/e2e/testdata/machine_divide_by_zero.wolf" --strict --emit-machine "$tmpdir/divide-by-zero"; then
    echo "a literal divide-by-zero must be rejected during machine lowering" >&2
    exit 1
fi

printf 'preserve this file\n' > "$tmpdir/unsupported"
if run_wolf "$repo_root/e2e/testdata/machine_unsupported.wolf" --strict --emit-machine "$tmpdir/unsupported"; then
    echo "unsupported WIR must fail closed" >&2
    exit 1
fi
test "$(cat "$tmpdir/unsupported")" = 'preserve this file'

printf 'preserve function output\n' > "$tmpdir/wrong-arity"
if run_wolf "$repo_root/e2e/testdata/machine_function_wrong_arity.wolf" --strict --emit-machine "$tmpdir/wrong-arity"; then
    echo "wrong-arity function calls must fail during machine lowering" >&2
    exit 1
fi
test "$(cat "$tmpdir/wrong-arity")" = 'preserve function output'
echo "direct machine-code smoke passed"
