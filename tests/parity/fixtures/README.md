# Neutral parity fixtures

`parity.py` verifies `read-mount/manifest.json` before each run. The manifests,
schema baseline, SQL metadata rows and raw S3 Snapshot Layer objects are checked in
with SHA-256 hashes. They are neutral data: no Go or Blood storage code is called.

The two real DuckDB files (`real_v1.duckdb`, `real_v2.duckdb`) are deterministically
generated at parity time with pinned DuckDB v1.2.1 from the SQL recorded in the
manifest, and their SHA-256/size must match the manifest exactly. `seed.sql` inserts
the fixed metadata rows (including explicit IDs); `parity.py` inserts the chunk rows
for the generated real DuckDB layers after verifying the file hashes.
