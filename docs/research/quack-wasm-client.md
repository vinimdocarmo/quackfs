# Audit: DuckDB-Wasm as a Quack client for the Cloudflare workspace

Research ticket: **Audit DuckDB-Wasm as a Quack client for the Cloudflare workspace** (QuackFS [#109](https://github.com/vinimdocarmo/quackfs/issues/109)).

- Baseline: QuackFS `origin/main` at `cbfee03` (`feat(blood): port QuackFS mount and op to Blood, remove Go`).
- Date: 2027-01-01.
- Scope: facts and sources only. This note does **not** choose an architecture and does **not** decide whether Quack belongs in the Cloudflare MVP.
- Domain terms follow [`GLOSSARY.md`](../../GLOSSARY.md): Database File, Live Database File, Snapshot, Head, Snapshot Commit, Version Tag, WAL File, Checkpoint, Active Snapshot Layer.
- Map context: [Does Quack belong in the Cloudflare MVP](https://github.com/vinimdocarmo/quackfs/issues/107). Spec owner remains [Personal QuackFS SQL Workspace on Cloudflare](https://github.com/vinimdocarmo/quackfs/issues/93). Settled runtime and session decisions are on [Choose the workspace runtime split across Blood, Workers, and DuckDB](https://github.com/vinimdocarmo/quackfs/issues/99) and [Choose the Cloudflare session and Container topology](https://github.com/vinimdocarmo/quackfs/issues/100).

Question: Can DuckDB-Wasm in the browser act as a Quack client for the personal Cloudflare workspace?

## 1. Official DuckDB-Wasm support for Quack

### 1.1 Documented client role

- DuckDB documents Quack as an HTTP remote protocol. DuckDB-Wasm can speak Quack because the protocol is HTTP-based ([Quack announcement, 2026-05-12](https://duckdb.org/2026/05/12/quack-remote-protocol)).
- The official Quack setup section lists a page titled **Using from Wasm**. The live page is [Quack on WebAssembly](https://duckdb.org/docs/2.0/quack/setup/quack_wasm). That page documents an AWS CloudFormation demo: a public Quack server behind nginx and Let's Encrypt, then a generated link that connects through DuckDB-Wasm. It does not document `LOAD`, `ATTACH`, `CONNECT`, or `quack_query` syntax for the browser.
- [Deploying Quack](https://duckdb.org/docs/2.0/quack/setup/deployment) says the CloudFormation `ConnectURL` opens a `shell.duckdb.org` session pre-wired to the new instance.
- DuckDB-Wasm on `main` is documented as based on DuckDB v2.0.1. The same README shows `INSTALL quack FROM 'https://community-extensions.duckdb.org'` then `LOAD quack` ([duckdb-wasm `main` README](https://github.com/duckdb/duckdb-wasm/blob/main/README.md)).
- Official Wasm docs say the latest stable DuckDB WebAssembly client is 2.0.1 ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)).
- Quack FAQ: Quack was introduced in DuckDB 1.5.3; DuckDB 2.0 ships a polished version; Quack is still beta and breaking changes are expected ([Quack FAQ](https://duckdb.org/quack/faq)).
- On the Wasm platform, `quack_serve` throws `NotImplementedException`: `"quack_serve is currently not implemented for the wasm platform, consider connecting to already available endpoint"` ([`quack_server_functions.cpp` on `duckdb-quack` `main`](https://github.com/duckdb/duckdb-quack/blob/main/src/server/quack_server_functions.cpp)). DuckDB-Wasm is documented as a client, not as a Quack server.

### 1.2 Client SQL surface

Official Quack client usage, documented for DuckDB clients in general ([Quack overview](https://duckdb.org/docs/2.0/quack/overview)):

1. `ATTACH 'quack:host' AS name` followed by `CONNECT name` routes the whole session to the remote. This is the recommended approach.
2. `ATTACH 'quack:host' AS name` attaches the remote as a catalog.
3. `quack_query(uri, query)` is stateless querying.

`CONNECT` and `DISCONNECT` were introduced in DuckDB 2.0. `CONNECT` routes subsequent unqualified queries to a remote that supports remote execution, including Quack ([CONNECT and DISCONNECT](https://duckdb.org/docs/2.0/sql/statements/connect)).

Issue [#389](https://github.com/duckdb/duckdb-quack/issues/389) reproduces `LOAD quack` and `ATTACH 'quack:localhost:9494'` from DuckDB-Wasm `@duckdb/duckdb-wasm@1.33.1-dev136.0` (DuckDB v2.0.1) in Chromium. That is a primary issue report, not an official Wasm tutorial.

Issue [#328](https://github.com/duckdb/duckdb-quack/issues/328) reports that `LOAD quack` succeeded on DuckDB-Wasm `wasm_eh` with DuckDB v2.0.0, while the first connection then failed because the heartbeat started a `std::thread`.

### 1.3 Version alignment with DuckDB 2.0 / 2.0.1

Observed on 2027-01-01:

| Artifact | Observed fact | Source |
| --- | --- | --- |
| Official Wasm docs | Latest stable WebAssembly client is 2.0.1 | [Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html) |
| duckdb-wasm `main` README | Based on DuckDB v2.0.1 | [README](https://github.com/duckdb/duckdb-wasm/blob/main/README.md) |
| duckdb-wasm `main` submodule `submodules/duckdb` | Commit `8d78114e90a53823803660bf821f6073ac87da8c` | GitHub contents API |
| DuckDB tag `v2.0.1` | Same commit `8d78114e90…`; release published 2026-11-20 | GitHub refs and releases API |
| npm `@duckdb/duckdb-wasm` `latest` | `1.33.1-dev57.0`, published 2026-06-22 | [npm registry](https://registry.npmjs.org/@duckdb/duckdb-wasm) |
| npm `@duckdb/duckdb-wasm` `next` | `1.33.1-dev136.0`, published 2026-12-14 | same |
| GitHub latest duckdb-wasm release | `v1.33.0`, published 2025-12-16 | GitHub releases API |
| duckdb-wasm `v1.33.0` README | Based on DuckDB v1.4.3; also shows `INSTALL quack FROM community` | [v1.33.0 README](https://github.com/duckdb/duckdb-wasm/blob/v1.33.0/README.md) |
| Issue 389 client | `@duckdb/duckdb-wasm@1.33.1-dev136.0`, DuckDB v2.0.1, source `8d78114e90` | [issue 389](https://github.com/duckdb/duckdb-quack/issues/389) |

The npm `latest` tag and the GitHub `v1.33.0` release do not match the docs claim that the latest stable Wasm client is 2.0.1. The `next` tag and `main` do match DuckDB 2.0.1. Which package a Cloudflare workspace would pin is unresolved here.

Published Quack Wasm extensions observed on 2027-01-01:

- `https://extensions.duckdb.org/v2.0.1/wasm_eh/quack.duckdb_extension.wasm` returned HTTP 200.
- `https://extensions.duckdb.org/v2.0.1/wasm_threads/quack.duckdb_extension.wasm` returned HTTP 200.
- `https://extensions.duckdb.org/v2.0.1/wasm_base/quack.duckdb_extension.wasm` returned HTTP 404.
- The documented path `extensions.duckdb.org/duckdb-wasm/$duckdb_version_hash/$duckdb_platform/$name.duckdb_extension.wasm` ([Wasm extensions](https://duckdb.org/docs/2.0/clients/wasm/extensions)) returned 404 for `v2.0.1` / `wasm_eh` / `quack`. The same documented `duckdb-wasm/` prefix also 404'd for `icu`. The live 200 URLs omitted the `duckdb-wasm/` prefix.
- `community-extensions.duckdb.org` returned 404 for the probed `v2.0.1` Quack Wasm paths.

Issue 328 records that `extensions.duckdb.org/v2.0.0/wasm_eh` served Quack for DuckDB 2.0.0, while `wasm_threads` loads failed in that reporter's setup.

Map 93 currently pins the Container SQL process to `libduckdb` 2.0.1 ([issue 99 resolution](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121)). A browser Quack client would still need a DuckDB-Wasm build whose Quack protocol version matches that server. The Quack client rejects a mismatched protocol version ([`quack_client.cpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/quack_client.cpp)).

## 2. Sessions, heartbeats, idle expiry, transactions, temporary tables, and cancel

### 2.1 Quack sessions

- `ATTACH` keeps a server-side connection. `quack_connection_id` is stable across requests in one `ATTACH` ([Quack reference](https://duckdb.org/docs/2.0/quack/reference)).
- [Deploying Quack](https://duckdb.org/docs/2.0/quack/setup/deployment) states that `ATTACH` keeps server-side state (temp tables, `SET` variables) across calls, which `quack_query` alone does not.
- Overview: once attached, `BEGIN; ...; COMMIT;` transactions are forwarded ([Quack overview](https://duckdb.org/docs/2.0/quack/overview)).
- `quack_query` opens a connection per call. Issue 330 and issue 389 both state that `quack_query` is unaffected by idle `ATTACH` expiry because it opens a new connection per call ([PR 330](https://github.com/duckdb/duckdb-quack/pull/330), [issue 389](https://github.com/duckdb/duckdb-quack/issues/389)).
- Authentication runs on `CONNECTION_REQUEST`. Authorization runs on each `PREPARE_REQUEST` ([Security](https://duckdb.org/docs/2.0/quack/security)).
- Default authorization is permissive: `quack_nop_authorization` returns the query unchanged ([Security](https://duckdb.org/docs/2.0/quack/security)). A Quack token therefore grants the SQL surface of the serving DuckDB session unless a custom authorization function is installed.

### 2.2 Heartbeats and idle expiry

- Default client heartbeat lease is `quack_default_heartbeat_timeout = 60` seconds. `ATTACH` option `HEARTBEAT_TIMEOUT` and `quack_query(..., heartbeat_timeout=...)` override it. Zero is rejected ([reference](https://duckdb.org/docs/2.0/quack/reference), [`heartbeat_config.test`](https://github.com/duckdb/duckdb-quack/blob/main/test/sql/heartbeat_config.test)).
- Native and threaded clients send a heartbeat about every `heartbeat_timeout / 3`, jittered by 0.8–1.2 ([`quack_client.cpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/quack_client.cpp)). For the 60 s default that is about every 20 s, matching the observation in issue 389.
- On single-threaded Emscripten (`__EMSCRIPTEN__` without `__EMSCRIPTEN_PTHREADS__`), `QuackPeriodicWorker::Start` starts no thread. The source comment is: "Single-threaded wasm cannot start a thread, so the tick never runs there" and a TODO remains to drive the tick from `emscripten_set_interval` ([`quack_periodic_worker.hpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/include/quack_periodic_worker.hpp)).
- [PR 330](https://github.com/duckdb/duckdb-quack/pull/330) made connections possible on `wasm_eh` by skipping that thread. The lease still renews on every valid message, including `FETCH`. An idle attached catalog then expires. The next statement fails with `Connection heartbeat lease expired`.
- [Issue 389](https://github.com/duckdb/duckdb-quack/issues/389) is still open as of 2027-01-01. Reproduction on `wasm_eh`: after 90 s idle, the next query returns `Connection heartbeat lease expired`, then later `Invalid connection id`. `DETACH` plus `ATTACH` recovers. `HEARTBEAT_TIMEOUT 600` survived 90 s idle. `wasm_threads` on a cross-origin isolated page sent a heartbeat about every 20 s and survived.
- DuckDB-Wasm default mode is single-threaded. The `threads` bundle is experimental and requires cross-origin isolation (`Cross-Origin-Opener-Policy: same-origin` and `Cross-Origin-Embedder-Policy: require-corp`). Most deployments fall back to `base` ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html), [Deploy](https://duckdb.org/docs/stable/clients/wasm/deploying_duckdb_wasm.html), [Instantiate](https://duckdb.org/docs/stable/clients/wasm/instantiation.html)). Issue 389 still uses the older `wasm_eh` name for the single-threaded build. Current docs call that baseline `base`, replacing `eh`.
- Server keep-alive timeout `quack_server_keep_alive_timeout` defaults to 300 seconds. That is HTTP keep-alive, not the heartbeat lease ([reference](https://duckdb.org/docs/2.0/quack/reference)).
- The reverse-proxy guide states that Quack relies on persistent connections to keep server-side `quack_connection_id` state alive ([Reverse proxy](https://duckdb.org/docs/2.0/quack/setup/reverse_proxy)).
- Issue 336 and issue 368 report that the server checks the lease only when a message from that session arrives. Abandoned sessions are not swept in the background. Issue 368 is still open ([issue 336](https://github.com/duckdb/duckdb-quack/issues/336), [issue 368](https://github.com/duckdb/duckdb-quack/issues/368)).
- Issue 330 states that a running query keeps its lease by its own `FETCH` traffic even without a heartbeat thread ([PR 330](https://github.com/duckdb/duckdb-quack/pull/330)).

These Quack leases are separate from the Cloudflare workspace session contract on issue 100: Close, tab close, or a 2-minute browser heartbeat timeout ends a SQL session; there is no 30-minute idle expiry ([issue 100 resolution](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).

### 2.3 Cancel

- Quack exposes `quack_cancel(catalog, connection_id)` to cancel the running query of a connection on the server ([reference](https://duckdb.org/docs/2.0/quack/reference)).
- DuckDB-Wasm `AsyncDuckDBConnection.cancelSent()` posts `CANCEL_PENDING_QUERY` to the local Wasm worker ([`async_connection.ts`](https://github.com/duckdb/duckdb-wasm/blob/main/packages/duckdb-wasm/src/parallel/async_connection.ts), [`async_bindings.ts`](https://github.com/duckdb/duckdb-wasm/blob/main/packages/duckdb-wasm/src/parallel/async_bindings.ts)). That API cancels the browser engine's pending query. It is not documented as sending Quack `CANCEL_REQUEST`.
- [Issue 283](https://github.com/duckdb/duckdb-quack/issues/283) is still open. A 2026-12-18 comment reports that on DuckDB 2.0.1, client `interrupt()` did not stop a remote query through `quack_query`, `remote.query()`, or `ATTACH` + `CONNECT`. From a second connection, `quack_cancel` ended the query.
- Issue 100 currently settles Cancel as interrupting only the active SQL statement on that tab's Container DuckDB connection ([issue 100 resolution](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)). Whether a browser DuckDB-Wasm Cancel would meet that contract is unresolved; the open Quack interrupt issue is evidence that client interrupt and server cancel are currently different operations.

### 2.4 Temporary tables and transactions from a browser client

- Official docs say attached Quack sessions keep temp tables and `SET` variables, and that transactions are forwarded. Those statements are written for DuckDB clients in general, not specifically for DuckDB-Wasm.
- Issue 389 shows that an idle `wasm_eh` `ATTACH` can lose the connection after the lease. A lost connection drops that server-side session state. Re-attach recovers a connection, not the previous temp tables or open transaction. That last sentence follows from the documented session model plus the issue 389 failure mode; no official Wasm page states the temp-table loss explicitly.
- `quack_query` does not keep temp tables or `SET` variables across calls ([Deploying Quack](https://duckdb.org/docs/2.0/quack/setup/deployment)).

## 3. CORS, HTTPS, tokens, and a Worker proxy

### 3.1 HTTPS and browser HTTP

- Quack clients use plain HTTP for local URIs (`localhost`, `127.0.0.1`, `::1`) and HTTPS otherwise. `DISABLE_SSL` overrides that ([Quack overview](https://duckdb.org/docs/2.0/quack/overview)).
- Non-local Quack servers default to HTTPS. Production guidance is to bind Quack to localhost and put a TLS-terminating reverse proxy in front ([Security](https://duckdb.org/docs/2.0/quack/security), [Reverse proxy](https://duckdb.org/docs/2.0/quack/setup/reverse_proxy)).
- DuckDB-Wasm HTTP requests are always upgraded to HTTPS and are subject to CORS ([Wasm extensions](https://duckdb.org/docs/2.0/clients/wasm/extensions), [Wasm Troubleshoot](https://duckdb.org/docs/2.0/clients/wasm/troubleshoot)). A local `http://` Quack URL from the browser can be rewritten incorrectly ([duckdb-wasm issue 2118](https://github.com/duckdb/duckdb-wasm/issues/2118), cited by the Troubleshoot page).
- Quack clients send HTTP through `httpfs` unless `SSL_FINGERPRINT` selects the pinned TLS transport ([`quack_client.cpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/quack_client.cpp)). DuckDB-Wasm's `LOAD httpfs` opts into a JavaScript HTTP reimplementation ([Wasm extensions](https://duckdb.org/docs/2.0/clients/wasm/extensions)).

### 3.2 CORS

- Current `duckdb-quack` `main` `HttpQuackServer` answers `OPTIONS /quack` with `Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, POST, OPTIONS`, `Access-Control-Allow-Headers: *`, status 204. `POST /quack` also sets `Access-Control-Allow-Origin: *`. The source comment says the policy is liberal and relevant only inside a Web browser ([`quack_http_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/quack_http_server.cpp)).
- Requests are `POST`s to `/quack` ([reference](https://duckdb.org/docs/2.0/quack/reference)). Overview text says `application/duckdb` serialization. Current server source sets response `Content-Type` to `application/vnd.duckdb`.
- A browser page talking to a different origin needs those CORS headers, or a same-origin endpoint. A Worker that serves the workspace UI and also accepts `/quack` on that same origin would be same-origin; CORS would then be a Worker response-header question, not a cross-origin Quack-server question.
- `extensions.duckdb.org` returned `access-control-allow-origin: *` on the probed Quack Wasm extension GET.

### 3.3 Tokens in the browser

- The Quack server requires a token on every connection. Clients pass it as a `quack` secret or as `TOKEN` on `ATTACH` / `quack_query` ([Security](https://duckdb.org/docs/2.0/quack/security)).
- Default authorization allows every query the serving session can see. The serving session's full SQL surface is reachable over the protocol ([Quack overview](https://duckdb.org/docs/2.0/quack/overview), [Security](https://duckdb.org/docs/2.0/quack/security)).
- A token placed in browser JavaScript is readable by that page. Official Quack docs do not describe a browser-only token class, cookie session, or short-lived browser credential.
- DuckDB-Wasm deploy docs warn that whoever has access to SQL can access the data DuckDB-Wasm can access ([Deploy](https://duckdb.org/docs/stable/clients/wasm/deploying_duckdb_wasm.html)).

### 3.4 Worker as Quack HTTP proxy and access gate

Facts that bear on whether the Worker can proxy Quack HTTP while remaining the access gate:

- Cloudflare Containers are not exposed directly to end users. Inbound HTTP reaches a Container through the Worker, then a Durable Object, then `getTcpPort(port).fetch(...)` ([Container fundamentals](https://developers.cloudflare.com/containers/concepts/), [Containers overview](https://developers.cloudflare.com/containers/)).
- A Worker can receive `POST /quack` on its hostname and forward the request. Workers HTTP duration has no hard limit while the client remains connected; waiting on `fetch()` does not count as CPU time ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)).
- Incoming request body size is 100 MB on Free and Pro Cloudflare plans, 200 MB on Business ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)). Quack reverse-proxy recipes raise body limits to 256 MB because `PREPARE` and `APPEND` bodies can be large ([Reverse proxy](https://duckdb.org/docs/2.0/quack/setup/reverse_proxy)).
- Current Quack URIs accept host and port only. [`uri.test`](https://github.com/duckdb/duckdb-quack/blob/main/test/sql/uri.test) rejects `quack:localhost/x` and `quack:localhost:9494/x`. The client posts to `/quack` on that host and port.
- Path-prefix support is not shipped. [Issue 119](https://github.com/duckdb/duckdb-quack/issues/119) is open. [PR 138](https://github.com/duckdb/duckdb-quack/pull/138) is closed unmerged. [PR 399](https://github.com/duckdb/duckdb-quack/pull/399) is an open WIP as of 2026-12-31.
- Because the client always posts to `/quack` on the URI host, a Worker can remain the public access gate if that hostname is the Worker and the Worker handles `/quack`. A path such as `/api/sql` cannot be named in a current `quack:` URI.
- The Worker can inspect the personal access gate on those `/quack` requests before forwarding. Official Quack docs do not describe cookie or Access-header authentication; they describe a Quack token. How a Worker would combine the existing single-user gate with the Quack token is unresolved.
- If the browser DuckDB-Wasm client opened Quack HTTP to a public Container hostname, that traffic would not go through the Worker. Cloudflare's documented Container inbound path does not give the browser a Container hostname of its own.
- Map 93 deploys behind a single-user access gate ([map 93](https://github.com/vinimdocarmo/quackfs/issues/93)). Map 107 notes that a Worker access gate stays unless a later decision says otherwise ([map 107](https://github.com/vinimdocarmo/quackfs/issues/107)).

## 4. Result types, streaming, and the current HTML/JS preview

### 4.1 Quack results

- After the handshake, a query needs one request-response pair. Large results stream back in chunks via follow-up `FETCH` requests ([Quack overview](https://duckdb.org/docs/2.0/quack/overview)).
- `quack_prepare_inline_rows` defaults to 24576 rows returned inline in the `PREPARE` response before the remainder is left to `FETCH` ([reference](https://duckdb.org/docs/2.0/quack/reference)).
- `quack_target_batch_bytes` defaults to 32 MiB. `quack_server_stream_buffer_bytes` defaults to 256 MiB ([reference](https://duckdb.org/docs/2.0/quack/reference)).
- Reverse-proxy recipes disable response buffering so streamed `FETCH` responses pass through ([Reverse proxy](https://duckdb.org/docs/2.0/quack/setup/reverse_proxy)).
- Serialization uses DuckDB internal primitives so nested types, decimals, and intervals stay lossless on the wire ([Quack overview](https://duckdb.org/docs/2.0/quack/overview)).

### 4.2 DuckDB-Wasm results

- DuckDB-Wasm query results are Apache Arrow tables. `query()` materializes the whole result. `send()` iterates Arrow record batches ([Run queries](https://duckdb.org/docs/stable/clients/wasm/query.html)).
- Arrow-to-JavaScript conversion can cast `BIGINT` and `DECIMAL` to JavaScript numbers, with precision loss, unless configured otherwise ([Instantiate](https://duckdb.org/docs/stable/clients/wasm/instantiation.html)).
- A browser Quack client would therefore receive Quack wire results into DuckDB-Wasm, then expose Arrow to JavaScript. That is a different result path from a JSON or HTML preview assembled by the Worker.

### 4.3 Current Cloudflare preview contract

Issue 100 settles: Run SQL is request/response with a bounded preview. Session identity lives in Durable Object SQLite and in the tab; the live DuckDB connection lives in the Container. History, Head, clone metadata, and Database File listing stay on the Durable Object ([issue 100 resolution](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).

A DuckDB-Wasm Quack client would stream or materialize Arrow results in the browser. That is not the settled request/response bounded preview. This note records the difference; it does not choose a replacement.

## 5. Asset hosting versus Workers Static Assets limits

Workers Static Assets cap an individual file at 25 MiB on Free and Paid ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/), [Static Assets](https://developers.cloudflare.com/workers/static-assets/)).

Measured DuckDB-Wasm engine binaries from jsDelivr on 2027-01-01:

| Package | Artifact | Bytes | Over 25 MiB? |
| --- | --- | --- | --- |
| `@duckdb/duckdb-wasm@1.33.1-dev57.0` (`latest`) | `dist/duckdb-eh.wasm` | 35,913,747 | yes |
| same | `dist/duckdb-mvp.wasm` | 41,325,187 | yes |
| same | `dist/duckdb-coi.wasm` | 35,644,774 | yes |
| `@duckdb/duckdb-wasm@1.33.1-dev136.0` (`next`) | `dist/duckdb-base.wasm` | 33,728,679 | yes |
| same | `dist/duckdb-threads.wasm` | 33,742,724 | yes |

Worker JavaScript files measured the same day are under 1 MiB (`duckdb-browser-base.worker.js` 796,726 bytes on `next`; `duckdb-browser-eh.worker.js` 773,223 bytes on `latest`).

Quack extension sizes on 2027-01-01, `curl` download of the published `.wasm` files:

| URL | Transfer bytes | `--compressed` bytes |
| --- | --- | --- |
| `https://extensions.duckdb.org/v2.0.1/wasm_eh/quack.duckdb_extension.wasm` | 1,450,857 | 357,044 |
| `https://extensions.duckdb.org/v2.0.1/wasm_threads/quack.duckdb_extension.wasm` | 1,453,590 | 357,125 |
| `https://extensions.duckdb.org/v2.0.0/wasm_eh/quack.duckdb_extension.wasm` | 1,446,620 | 355,592 |
| `https://extensions.duckdb.org/v2.0.0/wasm_threads/quack.duckdb_extension.wasm` | 1,268,649 | 315,885 |

The Quack extension files are under the 25 MiB Static Assets cap. The DuckDB-Wasm engine binaries are not. Official Wasm docs say a deployment may host the engine on the same origin or another reachable host, and may load extensions from `extensions.duckdb.org` or a custom repository ([Deploy](https://duckdb.org/docs/stable/clients/wasm/deploying_duckdb_wasm.html), [Wasm extensions](https://duckdb.org/docs/2.0/clients/wasm/extensions)). R2 object size limit is 5 TiB; `r2.dev` public access is documented as not for production ([R2 limits](https://developers.cloudflare.com/r2/platform/limits/)).

DuckDB-Wasm `INSTALL` does not durably install; `LOAD` fetches a signed `.wasm` extension ([Wasm extensions](https://duckdb.org/docs/2.0/clients/wasm/extensions)). Map 107 notes that explicit `LOAD quack` is allowed if Quack is chosen, and autoinstall of other extensions stays off ([map 107](https://github.com/vinimdocarmo/quackfs/issues/107)). DuckDB-Wasm enables autoloading by default ([Wasm extensions](https://duckdb.org/docs/2.0/clients/wasm/extensions)).

## 6. Known Wasm limitations

- Default DuckDB-Wasm mode is single-threaded. Multithreading is experimental and needs `SharedArrayBuffer` plus cross-origin isolation ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)).
- Single-threaded Quack clients send no heartbeats. Idle `ATTACH` expires after the lease, default 60 s ([PR 330](https://github.com/duckdb/duckdb-quack/pull/330), [issue 389](https://github.com/duckdb/duckdb-quack/issues/389), [`quack_periodic_worker.hpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/include/quack_periodic_worker.hpp)).
- `quack_serve` is not implemented on Wasm ([`quack_server_functions.cpp`](https://github.com/duckdb/duckdb-quack/blob/main/src/server/quack_server_functions.cpp)).
- WebAssembly memory is limited to 4 GB; browsers may impose stricter limits ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)).
- Official browser instantiation uses a Web Worker and `AsyncDuckDB` ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)).
- DuckDB-Wasm HTTP is CORS-bound and HTTPS-upgraded ([Wasm Troubleshoot](https://duckdb.org/docs/2.0/clients/wasm/troubleshoot)).
- Quack remains beta ([Quack FAQ](https://duckdb.org/quack/faq)).
- Community repository [phola/quack-browser-client](https://github.com/phola/quack-browser-client) describes itself as an experimental browser-native Quack client using DuckDB-Wasm. Its architecture note says browser Quack support is experimental and not production-ready ([architecture.md](https://github.com/phola/quack-browser-client/blob/main/docs/architecture.md)). That repository is not an official DuckDB client.
- Issue 328 reported `wasm_threads` extension load failures on one DuckDB 2.0.0 / duckdb-wasm `main` combination. Issue 389 later observed heartbeats working on `wasm_threads` with `@duckdb/duckdb-wasm@1.33.1-dev136.0`. Threaded-bundle fitness is therefore version-sensitive and not fully settled by one report.
- `ATTACH` binds remote table definitions on the client; one unbound definition fails the whole attachment. `quack_query` avoids that catalog import ([Troubleshooting Quack](https://duckdb.org/docs/2.0/quack/troubleshooting)).

## 7. What this path would reopen on the Cloudflare map

This section lists settled decisions that a browser DuckDB-Wasm Quack client would collide with. It does not decide to reopen them.

From [issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121):

- The browser UI is HTML/JS.
- The browser talks only to the Worker.
- The Container SQL process loads `libduckdb` 2.0.1 through the stable C API and opens mounted Database Files as a FUSE client.
- External access and extension autoinstall stay off.

From [issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411):

- Run SQL is request/response with a bounded preview.
- Each browser tab gets its own DuckDB connection per Live Database File.
- Temporary tables, session settings, and an explicit transaction stay on that tab's connection.
- Refresh reattaches to the same connection.
- Close, tab close, or a 2-minute heartbeat timeout ends a SQL session.
- Cancel interrupts only the active SQL statement.
- SQL, Cancel, Publish, and mount control go from the Durable Object to one Container over HTTP.

From [map 93](https://github.com/vinimdocarmo/quackfs/issues/93):

- Destination includes the Blood FUSE mount plus DuckDB running natively in a Cloudflare Container.
- One personal user behind a single-user access gate.

From [map 107](https://github.com/vinimdocarmo/quackfs/issues/107):

- This map may reopen issue 99, including "browser talks only to the Worker" and the Blood SQL process on `libduckdb` 2.0.1.
- Blood stays on the FUSE mount either way.
- A Worker access gate stays unless a later decision says otherwise.
- Placements in play include DuckDB-Wasm in the browser as a Quack client.

A browser DuckDB-Wasm Quack client would put a second SQL engine in the tab, speak Quack HTTP rather than the HTML/JS request/response preview, and need a host for 32–36 MiB engine binaries. If that client posted Quack HTTP to the Worker origin, the browser could still talk only to the Worker, while the UI would no longer be HTML/JS alone. If that client posted Quack HTTP to a different origin, "browser talks only to the Worker" would not hold. Session, Cancel, heartbeat, Publish, and Checkpoint contracts on issues 99 and 100 are written for a Container DuckDB connection, not for a Quack lease.

History, Head, clone metadata, and Database File listing currently come from the Durable Object without waking DuckDB ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121)). A Quack client does not by itself replace that metadata path.

## 8. Unresolved questions

These are facts gaps, not decisions:

- Which DuckDB-Wasm package pin matches DuckDB 2.0.1 in production: npm `latest`, npm `next`, GitHub `main`, or a future tagged Wasm release.
- Whether `LOAD quack` on a 2.0.1 Wasm build should use the core repository or the community URL still shown in the duckdb-wasm README.
- Whether the live extension URL omits the documented `duckdb-wasm/` path prefix for current releases.
- Whether a Worker can proxy `POST /quack` for long `FETCH` streams, keep-alive, and Quack body sizes above the zone upload limit, without breaking the heartbeat lease.
- How the personal access gate and the Quack token would combine if the browser holds DuckDB-Wasm.
- Whether `wasm_threads` is acceptable for a personal workspace that would otherwise stay on the default single-threaded bundle.
- Whether browser Cancel can meet the issue 100 "interrupt only the active SQL statement" contract, given open issue 283.
- Whether path-prefix PR 399 will ship; until it does, a Worker proxy must own the hostname and `/quack`.
- How Quack sessions interact with WAL File mutation, Snapshot Commit, and Container sleep. Map 107 lists that as not yet specified.

## 9. Short answer

DuckDB documents DuckDB-Wasm as able to speak Quack over HTTP, and a DuckDB 2.0.1 Wasm build can `LOAD quack` and `ATTACH` to a Quack server. That client path is real, beta, and constrained: npm `latest` is not the documented 2.0.1 engine; the default single-threaded bundle sends no heartbeats, so an idle `ATTACH` expires after 60 seconds; `quack_serve` is unavailable in Wasm; current Quack URIs have no path prefix; the Wasm engine binaries exceed the 25 MiB Workers Static Assets cap; browser tokens and CORS/HTTPS rules apply; and the settled Cloudflare contracts that the browser talks only to the Worker through an HTML/JS request/response preview are written for a different client. This note does not choose whether that path belongs in the MVP.
