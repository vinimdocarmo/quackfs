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
WITH allocated AS (
    SELECT nextval(pg_get_serial_sequence('snapshot_layers', 'id')) AS id
)
INSERT INTO
    snapshot_layers (id, version_id, object_key)
SELECT
    allocated.id,
    $1,
    'layers/' || allocated.id::TEXT
FROM
    allocated
RETURNING id, object_key;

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

-- name: GetLayerIDByFileAndVersion :one
SELECT
    snapshot_layers.id
FROM
    snapshot_layers
INNER JOIN
    file_snapshot_layers ON file_snapshot_layers.snapshot_layer_id = snapshot_layers.id
WHERE
    file_snapshot_layers.file_id = $1 AND snapshot_layers.version_id = $2;
