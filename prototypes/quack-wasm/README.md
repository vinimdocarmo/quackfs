# Throwaway Quack browser-to-Container prototype

This probe asks whether a single-threaded DuckDB-Wasm client can query a local DuckDB file through a Cloudflare Worker and its Durable Object-backed Container. See [Prototype DuckDB-Wasm as a Quack client to a Container Quack server](https://github.com/vinimdocarmo/quackfs/issues/111).

## Run locally

Requires Node 22.19+ and a running Docker engine. From this directory:

```sh
npm ci
umask 077
{
  printf 'GATE_PASSWORD='; openssl rand -hex 16
  printf 'QUACK_TOKEN='; openssl rand -hex 16
} > .dev.vars
npm run dev
```

If DuckDB's amd64 CLI fails with `Illegal instruction` in emulation on an ARM Docker host, use `WRANGLER_DOCKER_BIN="$PWD/docker-local-arm64" npm run dev` for a native local image.

Open the Wrangler URL, sign in with `GATE_PASSWORD`, and click **Run connection and lease probe**. Wait 70 seconds for the comparison, then click **Start Cancel probe** and **Cancel pending Wasm query** while it runs. The page prints results and the Worker logs Quack request types (1 = handshake, 3 = PREPARE, 7 = FETCH, 12 = CANCEL, 16 = heartbeat).

## Repeat on Cloudflare

Use an authenticated Cloudflare account with R2 enabled, the Workers Paid plan for Containers, and Docker with `linux/amd64` build support. The image build downloads the pinned amd64 CLI and extensions without running the CLI under emulation. Use fresh scratch secrets in `.dev.vars` for the deployment. If needed, choose an unused Worker and R2 bucket name in `wrangler.jsonc`; use that same bucket name in the commands below.

```sh
npm run assets
npx wrangler r2 bucket create quackfs-wasm-prototype
npx wrangler r2 object put quackfs-wasm-prototype/duckdb-base.wasm --remote \
  --file node_modules/@duckdb/duckdb-wasm/dist/duckdb-base.wasm --content-type application/wasm
npx wrangler deploy --secrets-file .dev.vars
```

Run the same probes at the deployed HTTPS URL. The browser only requests the Worker origin, which serves the engine from a private R2 binding and mirrors the signed extensions as static assets. The Container creates `prototype-wipe-me.duckdb` on its own disk.

Quack places its token in the connection request body. This Worker recognizes the v3 handshake and replaces a public 32-byte placeholder with its same-length secret. The front-door cookie is a separate credential and only the Quack request reaches the Container. The parser and access gate are specific to this scratch probe; request bodies are buffered for inspection, and response bodies are passed through to the browser. The browser uses package `@duckdb/duckdb-wasm@1.33.1-dev136.0` and the single-threaded base bundle (extension platform `wasm_eh`), identified at runtime as DuckDB 2.0.1. The native CLI and signed extensions also target 2.0.1.
