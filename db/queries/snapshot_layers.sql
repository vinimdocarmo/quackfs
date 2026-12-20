-- name: GetLayersByFileID :many
SELECT
    snapshot_layers.id,
    file_snapshot_layers.file_id,
    snapshot_layers.version_id,
    versions.tag,
    snapshot_layers.object_key
FROM
    snapshot_layers
INNER JOIN
    file_snapshot_layers ON file_snapshot_layers.snapshot_layer_id = snapshot_layers.id
INNER JOIN
    versions ON snapshot_layers.version_id = versions.id
WHERE
    file_snapshot_layers.file_id = $1
ORDER BY
    snapshot_layers.id ASC;

-- name: InsertLayer :one
INSERT INTO
    snapshot_layers (version_id, object_key)
VALUES
    ($1, $2)
RETURNING id;

-- name: UpdateLayerObjectKey :exec
UPDATE
    snapshot_layers
SET
    object_key = $2
WHERE
    id = $1;

-- name: AttachLayerToFile :exec
INSERT INTO
    file_snapshot_layers (file_id, snapshot_layer_id)
VALUES
    ($1, $2);

-- name: GetObjectKey :one
SELECT
    object_key
FROM
    snapshot_layers
WHERE
    id = $1;

-- name: GetLayerByVersion :one
SELECT
    snapshot_layers.id,
    file_snapshot_layers.file_id,
    snapshot_layers.version_id,
    versions.tag,
    snapshot_layers.object_key
FROM
    snapshot_layers
INNER JOIN
    file_snapshot_layers ON file_snapshot_layers.snapshot_layer_id = snapshot_layers.id
INNER JOIN
    versions ON versions.id = snapshot_layers.version_id
WHERE
    file_snapshot_layers.file_id = $1 AND versions.tag = $2;
