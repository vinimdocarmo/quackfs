# Mounted Publish probe results

**Exact-tag Publish did not pass.** DuckDB made the committed browser row
durable in a Snapshot, but that Snapshot was only reachable by the generated
Version Tag. The named Checkpoint returned successfully and left history
unchanged. Dropping its reply and looking up the exact requested tag returned
`Version Tag … not found`.

## Hosted Cloudflare Worker and Container

The [scratch Worker](https://quackfs-publish-prototype.vinimdocarmo.workers.dev)
routed Chrome 159 to a `linux/amd64` Container. The browser contacted only the
Worker origin. Both engines reported `v2.0.1`; the Container reported Blood
`fuse` and PostgreSQL `quackfs_probe@127.0.0.1`. Unauthenticated requests to the
Quack and probe routes returned 403. The first connection returned 503 during
Container provisioning; the next run reached the mounted file.

Requested Version Tag and inserted row ID:
`publish-59b76065-5d50-45cf-8519-b809c0136020`.

| Step | WAL File | Snapshot history of the source file |
| --- | --- | --- |
| After initialization | Absent | Layer 1, baseline |
| After an ordinary no-op named Checkpoint | Absent | Still layer 1 |
| After the browser's explicit `COMMIT` | 198 bytes | Still layer 1 |
| After DuckDB `CHECKPOINT` from the serving instance | Absent | Layer 2, ten chunks, generated tag `24e298fa-ffd8-4fb4-b7cd-c0ba1f21f7ae` |
| After the named Checkpoint and simulated lost reply | Absent | Still layers 1 and 2, with no requested tag |
| After the exact-tag recovery lookup | Absent | Still layers 1 and 2; lookup failed |

`op clone` resolved the generated tag, and a fresh DuckDB process read the
inserted ID from the clone on FUSE. There was no second Snapshot Commit and no
way to recover the existing commit by the requested tag.

## Local Worker and Docker-backed Container

Chrome spoke Quack v3 to the same-origin Worker only. Both engines reported
`v2.0.1`. The Database File was on Blood `fuse`; the metadata connection was
`quackfs_probe@127.0.0.1`, inside the Container.

Requested Version Tag and inserted row ID:
`publish-75d86a8a-9878-4a8c-9ca5-4f3ebcf0e6b2`.

| Step | WAL File | Snapshot history of the source file |
| --- | --- | --- |
| After initialization | Absent | Layer 1, baseline |
| After an ordinary no-op named Checkpoint | Absent | Still layer 1 |
| After the browser's explicit `COMMIT` | 203 bytes | Still layer 1 |
| After DuckDB `CHECKPOINT` from the serving instance | Absent | Layer 2, seven chunks, generated tag `c07ffe7f-f3cb-4130-96e1-cc0aa5c89e09` |
| After the named Checkpoint and simulated lost reply | Absent | Still layers 1 and 2, with no requested tag |
| After the exact-tag recovery lookup | Absent | Still layers 1 and 2; lookup failed |

`op clone` resolved the generated tag, and a fresh read-only DuckDB process read
the committed row from that clone on FUSE. The Worker returned a synthetic 504
only after receiving the successful response from the mount Manager. Exact-tag
lookup was then attempted via `op clone` independently of that response.
