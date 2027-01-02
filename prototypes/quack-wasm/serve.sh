#!/bin/sh
set -eu
case "${QUACK_TOKEN:-}" in
    *[!0-9a-f]*|'') exit 1 ;;
esac
[ "${#QUACK_TOKEN}" -eq 32 ]
token=$QUACK_TOKEN
unset QUACK_TOKEN

# Pipe startup SQL into the CLI and keep its stdin open for the life of the Container.
{
    cat <<SQL
SET autoinstall_known_extensions=false;
SET autoload_known_extensions=false;
LOAD httpfs;
LOAD quack;
SET GLOBAL quack_target_batch_bytes=65536;
SET GLOBAL quack_prepare_inline_rows=1;
CREATE TABLE IF NOT EXISTS sample AS SELECT i FROM range(10) AS t(i);
CHECKPOINT;
SET VARIABLE listening = (SELECT listen_url FROM quack_serve('quack:0.0.0.0:9494', token => '$token', disable_ssl => true, allow_other_hostname => true));
SET enable_external_access=false;
SELECT version(), getvariable('listening');
SQL
    exec sleep infinity
} | duckdb -batch -bail prototype-wipe-me.duckdb
