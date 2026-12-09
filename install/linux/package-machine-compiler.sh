#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != Linux || "$(uname -m)" != x86_64 ]]; then
    echo "package-machine-compiler: packaging currently supports Linux x86_64 only" >&2
    exit 2
fi
if [[ $# -lt 2 || $# -gt 3 ]]; then
    echo "usage: package-machine-compiler.sh <native-wolf-compiler> <bundle-directory> [archive-path]" >&2
    exit 2
fi

compiler="$(realpath "$1")"
bundle_dir="$(realpath -m "$2")"
archive="${3:-${bundle_dir}.tar.gz}"
archive_parent="$(dirname "$archive")"
mkdir -p "$archive_parent" "$(dirname "$bundle_dir")"
archive="$(realpath -m "$archive")"
if [[ -e "$bundle_dir" || -e "$archive" ]]; then
    echo "package-machine-compiler: output already exists; choose a fresh path" >&2
    exit 1
fi
if [[ ! -x "$compiler" ]]; then
    echo "package-machine-compiler: compiler is missing or not executable: $compiler" >&2
    exit 1
fi

tmp_parent="$(dirname "$bundle_dir")"
tmp_root="$(mktemp -d "$tmp_parent/.wolf-machine-package.XXXXXX")"
trap 'rm -rf "$tmp_root"' EXIT
package="$tmp_root/wolf-machine-linux-amd64"
mkdir -p "$package/bin" "$package/lib" "$package/libexec"
install -m 0755 "$compiler" "$package/libexec/wolf-native"
builder_glibc="$(getconf GNU_LIBC_VERSION | awk '{print $2}')"

deps="$(ldd "$package/libexec/wolf-native")"
if grep -q 'not found' <<< "$deps"; then
    echo "package-machine-compiler: compiler has unresolved shared libraries:" >&2
    grep 'not found' <<< "$deps" >&2
    exit 1
fi
while IFS=$'\t' read -r soname library_path; do
    [[ -n "$soname" && -n "$library_path" ]] || continue
    case "$soname" in
        libc.so.*|libm.so.*|libpthread.so.*|librt.so.*|libdl.so.*|libresolv.so.*|ld-linux*.so.*|linux-vdso.so.*)
            continue
            ;;
    esac
    install -m 0644 "$library_path" "$package/lib/$soname"
done < <(awk '$2 == "=>" && $3 ~ /^\// { print $1 "\t" $3 }' <<< "$deps")

cat > "$package/bin/wolf" <<'WRAPPER'
#!/usr/bin/env sh
set -eu
bundle_root="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
if [ -n "${LD_LIBRARY_PATH:-}" ]; then
    LD_LIBRARY_PATH="$bundle_root/lib:$LD_LIBRARY_PATH"
else
    LD_LIBRARY_PATH="$bundle_root/lib"
fi
export LD_LIBRARY_PATH
exec "$bundle_root/libexec/wolf-native" "$@"
WRAPPER
chmod 0755 "$package/bin/wolf"

cat > "$package/README.txt" <<README
Wolf direct machine-code preview bundle (Linux x86_64)

The compiler and its non-glibc shared libraries are bundled here. For this
direct backend, no Go, Clang, LLVM, linker, libsodium, OpenSSL, or liburing
installation is needed on the target machine.

Supported Wolf programs: ASCII literal print statements and a scalar integer
subset with stack-backed locals, +, -, *, /, %, signed comparisons, if/else,
and loops. Scalar functions support up to 64 integer arguments, direct calls
within the same module, integer returns, and multi-block control flow with
comparisons and loops. Six arguments use registers; additional arguments are
passed on an aligned stack. Recursive scalar calls are supported. Runtime
calls, dynamic string output, aggregate values, closures, and other unsupported WIR forms fail
with a diagnostic. For example:

  ./bin/wolf ./main.wolf --strict --emit-machine ./main
  ./main

Host requirements: Linux x86_64, glibc $builder_glibc or newer, and a Linux kernel that
supports x86_64 ELF executables and the write/exit syscalls. The generated
program itself has no dynamic loader or shared-library dependency.

This preview is not a general replacement for the LLVM compiler path.
README

runtime_deps="$(LD_LIBRARY_PATH="$package/lib" ldd "$package/libexec/wolf-native")"
if grep -q 'not found' <<< "$runtime_deps"; then
    echo "package-machine-compiler: bundled compiler still has missing dependencies:" >&2
    grep 'not found' <<< "$runtime_deps" >&2
    exit 1
fi
while IFS=$'\t' read -r soname resolved; do
    case "$soname" in
        libc.so.*|libm.so.*|libpthread.so.*|librt.so.*|libdl.so.*|libresolv.so.*|ld-linux*.so.*|linux-vdso.so.*)
            continue
            ;;
    esac
    if [[ "$resolved" != "$package/lib/"* ]]; then
        echo "package-machine-compiler: $soname did not resolve from the bundle: $resolved" >&2
        exit 1
    fi
done < <(awk '$2 == "=>" && $3 ~ /^\// { print $1 "\t" $3 }' <<< "$runtime_deps")

(cd "$package" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS)
mv "$package" "$bundle_dir"
tar -C "$(dirname "$bundle_dir")" -czf "$archive" "$(basename "$bundle_dir")"
echo "wolf: packaged direct machine-code compiler -> $archive"
