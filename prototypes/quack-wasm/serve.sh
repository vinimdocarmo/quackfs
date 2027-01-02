#!/bin/sh
set -eu
case "${QUACK_TOKEN:-}" in
    *[!0-9a-f]*|'') exit 1 ;;
esac
[ "${#QUACK_TOKEN}" -eq 32 ]
token=$QUACK_TOKEN
unset QUACK_TOKEN

export POSTGRES_HOST=127.0.0.1 POSTGRES_USER=postgres POSTGRES_DB=quackfs_probe
export PGHOST=$POSTGRES_HOST PGUSER=$POSTGRES_USER PGDATABASE=$POSTGRES_DB
export AWS_ENDPOINT_URL=http://127.0.0.1:4566 AWS_REGION=us-east-1
export AWS_ACCESS_KEY_ID=scratch-access AWS_SECRET_ACCESS_KEY=scratch-secret AWS_SESSION_TOKEN=
export S3_BUCKET_NAME=publish-probe
export QUACKFS_WORKERS=4
scratch=$(mktemp -d)
chown postgres:postgres "$scratch"
chmod 755 "$scratch"
pg=/usr/lib/postgresql/15/bin
(
    cd "$scratch"
    runuser -u postgres -- "$pg/initdb" -D "$scratch/pg" --auth=trust >/dev/null
    runuser -u postgres -- "$pg/pg_ctl" -D "$scratch/pg" \
        -o "-h 127.0.0.1 -k $scratch -c shared_buffers=16MB" -w start >/dev/null
)
createdb "$POSTGRES_DB"
psql -X -v ON_ERROR_STOP=1 -f /opt/probe/schema.sql >/dev/null

mkdir -p "$scratch/objects" /mnt/probe "$scratch/wal"
export ROOT_ACCESS_KEY=$AWS_ACCESS_KEY_ID ROOT_SECRET_KEY=$AWS_SECRET_ACCESS_KEY
versitygw --port 127.0.0.1:4566 posix "$scratch/objects" &
wait_for() {
    for attempt in $(seq 1 50); do
        if "$@"; then return; fi
        sleep .2
    done
    return 1
}
wait_for curl -s -o /dev/null "$AWS_ENDPOINT_URL"
empty_payload=$(sha256sum /dev/null | cut -d ' ' -f1)
curl -sS --fail-with-body --aws-sigv4 "aws:amz:$AWS_REGION:s3" \
    --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" \
    --header "x-amz-content-sha256: $empty_payload" --data-binary '' \
    -X PUT "$AWS_ENDPOINT_URL/$S3_BUCKET_NAME"
export PROBE_WAL_DIR="$scratch/wal"
quackfs.exe -mount /mnt/probe -wal-path "$PROBE_WAL_DIR" &
wait_for mountpoint -q /mnt/probe
python3 /opt/probe/observe.py &

# Pipe startup SQL into the CLI and keep its stdin open for the life of the Container.
{
    cat <<SQL
SET autoinstall_known_extensions=false;
SET autoload_known_extensions=false;
LOAD httpfs;
LOAD quack;
SET GLOBAL quack_target_batch_bytes=65536;
SET GLOBAL quack_prepare_inline_rows=1;
CREATE TABLE IF NOT EXISTS sample (id VARCHAR PRIMARY KEY);
CHECKPOINT;
SET checkpoint_threshold='1GB';
PRAGMA disable_checkpoint_on_shutdown;
SET VARIABLE listening = (SELECT listen_url FROM quack_serve('quack:0.0.0.0:9494', token => '$token', disable_ssl => true, allow_other_hostname => true));
SET enable_external_access=false;
SELECT version(), getvariable('listening');
SQL
    exec sleep infinity
} | duckdb -batch -bail /mnt/probe/prototype-wipe-me.duckdb
