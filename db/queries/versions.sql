-- name: InsertVersion :one
INSERT INTO versions (tag) VALUES ($1) RETURNING id;

-- name: GetVersionIDByFileAndTag :one
SELECT
    versions.id
FROM
    versions
INNER JOIN
    snapshot_layers ON snapshot_layers.version_id = versions.id
INNER JOIN
    file_snapshot_layers ON file_snapshot_layers.snapshot_layer_id = snapshot_layers.id
WHERE
    file_snapshot_layers.file_id = $1 AND versions.tag = $2;

-- name: GetFileVersions :many
SELECT
    v.id,
    v.tag,
    v.created_at
FROM
    versions v
INNER JOIN
    snapshot_layers sl ON v.id = sl.version_id
INNER JOIN
    file_snapshot_layers fsl ON fsl.snapshot_layer_id = sl.id
WHERE
    fsl.file_id = $1
ORDER BY
    sl.id DESC,
    v.id DESC;
