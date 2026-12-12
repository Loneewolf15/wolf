# Run the single-file Ubuntu smoke app

Copy only `main.wolf` to a directory on Ubuntu. The file has no repository
imports, generated files, or `wolf.config` dependency. Ubuntu must already have
a Wolf compiler installed; the compiler and its runtime/toolchain are separate
from this source file.

## Run with the recovery CLI

If the Go-based Wolf CLI is installed as `wolf` on `PATH`, run this from the
directory containing `main.wolf`:

```sh
wolf run main.wolf
```

With no `wolf.config`, the recovery CLI detects `wolf_http_serve` and builds it
as an API application.

## Run with the installed Wolf-native compiler

If the Wolf-native compiler was installed under `~/.local/wolf`, run:

```sh
WOLF_PREFIX="${WOLF_PREFIX:-$HOME/.local/wolf}"
"$WOLF_PREFIX/bin/wolf" build --target api \
  --manifest "$WOLF_PREFIX/lib/wolf/selfhost-toolchain.json" \
  --project . \
  -o ./ubuntu-http-smoke \
  ./main.wolf
./ubuntu-http-smoke
```

For a different install prefix, set `WOLF_PREFIX` to that directory. If the
manifest reports that the API runtime is unavailable, save the diagnostic and
use the recovery CLI path above if it is installed. Do not copy the repository
to satisfy this smoke app.

## Check the endpoints

Keep the server running and use a second terminal in any directory:

```sh
curl -i http://127.0.0.1:18081/ready
curl -i http://127.0.0.1:18081/health
curl -i -X POST http://127.0.0.1:18081/echo --data 'hello from Ubuntu'
curl -i http://127.0.0.1:18081/no-such-route
```

Expected response bodies:

- `/ready`: `{"status":"ok","service":"wolf-ubuntu-smoke"}` from the
  Wolf handler.
- `/health`: runtime-owned status and metrics JSON; the HTTP engine reserves
  this route before dispatching to the Wolf handler.
- `POST /echo`: `method=POST body=hello from Ubuntu`
- Unknown route: `{"error":"not found"}` with HTTP 404

Stop the server with Ctrl-C. Please share the full compiler/server output and
all four `curl -i` responses. If a command fails, also share:

```sh
uname -a
command -v wolf
llvm-as --version
llc --version
clang --version || cc --version
```

For a native compiler installed outside `PATH`, include its path and the value
of `WOLF_PREFIX`. For the recovery CLI, include `go version` too. If `wolf` is
on `PATH`, include the output of `file "$(command -v wolf)"` so we can identify
which CLI was run.
