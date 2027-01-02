# Throwaway Quack mounted Publish probe

[Verify Publish after a Quack write to a Live Database File](https://github.com/vinimdocarmo/quackfs/issues/114)
checks whether a browser Quack client can Publish under the exact requested Version Tag.
See [local and hosted results](EVIDENCE.md).
This extends the earlier transport probe with a Blood FUSE mount. The scratch Container
runs PostgreSQL 15 and the Versity S3 gateway on loopback; the Worker's R2 binding
serves only the Wasm engine. Browser and native DuckDB are pinned to 2.0.1 (Quack v3).

## Run locally

From the repository root, build and stage the native Linux binaries:

```sh
TMPDIR="$(mktemp -d)" devcontainer up --workspace-folder .
devcontainer exec --workspace-folder . make build
probe=prototypes/quack-wasm
arch=$(devcontainer exec --workspace-folder . dpkg --print-architecture)
mkdir -p "$probe/stage/$arch"
cp op.exe quackfs.exe "$probe/stage/$arch/"
cp db/schema.sql "$probe/stage/"
cd "$probe"
npm ci
umask 077
(
  printf 'GATE_PASSWORD='; openssl rand -hex 16
  printf 'QUACK_TOKEN='; openssl rand -hex 16
) > .dev.vars
npm run dev
```

Use Node 22.19+ and a Docker setup where Miniflare can grant the required FUSE
privileges. On an ARM Mac, replace the last command with
`WRANGLER_DOCKER_BIN="$PWD/docker-local-arm64" npm run dev` to use the native image.
Open the displayed URL, sign in with `GATE_PASSWORD`, and click **Run mounted Publish probe**.
Run one probe at a time; it requires a quiescent Database File.

## Repeat on Cloudflare

Use `linux/amd64` Blood executables in `stage/amd64/`, built with Blood 0.0.30
and compatible with Debian bookworm. On an amd64 Dev Container, the same
staging steps above produce these binaries. On an ARM Dev Container, stage
`db/schema.sql` as above and cross-build from the repository root:

```sh
devcontainer exec --workspace-folder . bash -s <<'SH'
set -eu
sudo apt-get update -qq
sudo apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross
# Blood validates foreign C includes against trusted system include roots.
headers=/usr/include/quackfs-publish-x86_64
sudo install -d "$headers"
sudo cp -a /usr/x86_64-linux-gnu/include/. "$headers/"
compiler=$(mktemp)
trap 'rm -f "$compiler"' EXIT
cat > "$compiler" <<'CC'
#!/bin/sh
exec /usr/bin/clang-18 --ld-path=/usr/bin/x86_64-linux-gnu-ld \
    -nostdlibinc -isystem /usr/include/quackfs-publish-x86_64 "$@"
CC
chmod +x "$compiler"
mkdir -p prototypes/quack-wasm/stage/amd64
cd blood
export BLOOD_CC=$compiler BLOOD_CPU=generic BLOOD_JOBS=1 BLOOD_TOOLCHAIN_AUTO=1
blood build op.main --target x86_64-linux-gnu -o ../prototypes/quack-wasm/stage/amd64/op.exe
blood build quackfs.main --target x86_64-linux-gnu -o ../prototypes/quack-wasm/stage/amd64/quackfs.exe
SH
```

In the prototype directory, use a fresh `.dev.vars.hosted` with the
same two keys. `wrangler.jsonc` targets the separate scratch
`quackfs-publish-prototype` Worker and reads the Wasm engine already staged in
`quackfs-wasm-prototype/duckdb-base.wasm` by the earlier prototype.

```sh
npm run assets
npx wrangler deploy --secrets-file .dev.vars.hosted
```

## What the page records

- The FUSE filesystem and PostgreSQL address; Snapshot history before the write,
  after an ordinary no-op, after Quack `COMMIT`, and after `CHECKPOINT` from the
  serving DuckDB instance, with the physical WAL File size at each step.
- The new Snapshot Commit's generated tag, Layer ID, and chunks. `op clone`
  resolves that exact tag, then a separate read-only DuckDB process reads the
  clone on FUSE to verify the committed row.
- A named Checkpoint on the **mount's own Manager**. The scratch-only FUSE
  `fsync` hook forwards the requested tag without changing Snapshot Commit logic.
  The Worker discards the successful reply to simulate a lost response. Exact-tag
  lookup and another history read show whether recovery finds the same Snapshot
  without adding a Snapshot Commit.

Keep this branch and both Container backends disposable. The probe does not
provide a Publish API, concurrent-session coordination, or durable Container storage.
