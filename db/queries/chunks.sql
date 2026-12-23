-- name: CalcDatabaseFileSize :one
SELECT
    UPPER(c.database_file_range)::BIGINT as database_file_size
FROM
    chunks c
INNER JOIN
    layer_references lr ON c.snapshot_layer_id = lr.snapshot_layer_id
WHERE
    -- if upToSnapshotLayerID is 0, then we don't filter by Snapshot Layer ID
    (sqlc.arg('upToSnapshotLayerID')::BIGINT = 0 OR c.snapshot_layer_id <= sqlc.arg('upToSnapshotLayerID')::BIGINT) AND
    lr.database_file_id = sqlc.arg('databaseFileID') AND
    NOT isempty(c.database_file_range)
ORDER BY
    UPPER(c.database_file_range) DESC
LIMIT 1;

-- name: InsertChunk :exec
INSERT INTO
    chunks (snapshot_layer_id, snapshot_layer_range, database_file_range)
VALUES
    ($1, $2, $3);

-- name: GetCommittedChunksInRange :many
SELECT
    c.snapshot_layer_id,
    c.snapshot_layer_range,
    c.database_file_range
FROM
    chunks c
INNER JOIN
    layer_references lr ON c.snapshot_layer_id = lr.snapshot_layer_id
WHERE
    -- if upToSnapshotLayerID is 0, then we don't filter by Snapshot Layer ID
    (sqlc.arg('upToSnapshotLayerID')::BIGINT = 0 OR c.snapshot_layer_id <= sqlc.arg('upToSnapshotLayerID')::BIGINT) AND
    lr.database_file_id = sqlc.arg('databaseFileID') AND c.database_file_range && sqlc.arg('range')::INT8RANGE
ORDER BY
    c.snapshot_layer_id ASC, c.id ASC;
