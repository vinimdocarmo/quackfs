-- name: GetSnapshotLayersByDatabaseFileID :many
SELECT
    snapshot_layers.id,
    layer_references.database_file_id,
    snapshot_layers.version_tag_id,
    version_tags.tag,
    snapshot_layers.object_key
FROM
    snapshot_layers
INNER JOIN
    layer_references ON layer_references.snapshot_layer_id = snapshot_layers.id
INNER JOIN
    version_tags ON snapshot_layers.version_tag_id = version_tags.id
WHERE
    layer_references.database_file_id = $1
ORDER BY
    snapshot_layers.id ASC;

-- name: InsertSnapshotLayer :one
INSERT INTO
    snapshot_layers (version_tag_id, object_key)
VALUES
    ($1, $2)
RETURNING id;

-- name: AddLayerReference :exec
INSERT INTO
    layer_references (database_file_id, snapshot_layer_id)
VALUES
    ($1, $2);

-- name: GetObjectKey :one
SELECT
    object_key
FROM
    snapshot_layers
WHERE
    id = $1;

-- name: GetSnapshotLayerIDByDatabaseFileAndVersionTagID :one
SELECT
    snapshot_layers.id
FROM
    snapshot_layers
INNER JOIN
    layer_references ON layer_references.snapshot_layer_id = snapshot_layers.id
WHERE
    layer_references.database_file_id = $1 AND snapshot_layers.version_tag_id = $2;

-- name: CopyLayerReferences :exec
INSERT INTO
    layer_references (database_file_id, snapshot_layer_id)
SELECT
    sqlc.arg('targetDatabaseFileID')::BIGINT,
    lr.snapshot_layer_id
FROM
    layer_references lr
WHERE
    lr.database_file_id = sqlc.arg('sourceDatabaseFileID')::BIGINT
    AND lr.snapshot_layer_id <= sqlc.arg('upToSnapshotLayerID')::BIGINT;
