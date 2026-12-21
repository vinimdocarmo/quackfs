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
WITH published AS (
    SELECT COALESCE(MAX(snapshot_layer_id), 0) AS latest_id
    FROM file_snapshot_layers
    WHERE file_id = sqlc.arg('file_id')::BIGINT
), allocated AS (
    SELECT
        CASE WHEN sqlc.arg('upload_id')::BIGINT > latest_id
            THEN sqlc.arg('upload_id')::BIGINT
            ELSE nextval(pg_get_serial_sequence('snapshot_layers', 'id'))
        END AS id,
        latest_id
    FROM published
)
INSERT INTO
    snapshot_layers (id, version_id, object_key)
SELECT
    id, sqlc.arg('version_id'), 'layers/' || sqlc.arg('upload_id')::BIGINT::TEXT
FROM allocated
WHERE id > latest_id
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

-- name: GetLayerIDByFileAndVersionID :one
SELECT
    snapshot_layers.id
FROM
    snapshot_layers
INNER JOIN
    file_snapshot_layers ON file_snapshot_layers.snapshot_layer_id = snapshot_layers.id
WHERE
    file_snapshot_layers.file_id = $1 AND snapshot_layers.version_id = $2;

-- name: CopyFileSnapshotLayers :exec
INSERT INTO
    file_snapshot_layers (file_id, snapshot_layer_id)
SELECT
    sqlc.arg('targetFileID')::BIGINT,
    fsl.snapshot_layer_id
FROM
    file_snapshot_layers fsl
WHERE
    fsl.file_id = sqlc.arg('sourceFileID')::BIGINT
    AND fsl.snapshot_layer_id <= sqlc.arg('upToLayerID')::BIGINT;
