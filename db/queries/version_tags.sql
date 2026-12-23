-- name: InsertVersionTag :one
INSERT INTO version_tags (tag) VALUES ($1) RETURNING id;

-- name: GetVersionTagIDByDatabaseFileAndTag :one
SELECT
    version_tags.id
FROM
    version_tags
INNER JOIN
    snapshot_layers ON snapshot_layers.version_tag_id = version_tags.id
INNER JOIN
    layer_references ON layer_references.snapshot_layer_id = snapshot_layers.id
WHERE
    layer_references.database_file_id = $1 AND version_tags.tag = $2;

-- name: GetVersionTagsByDatabaseFileID :many
SELECT
    v.id,
    v.tag,
    v.created_at
FROM
    version_tags v
INNER JOIN
    snapshot_layers sl ON v.id = sl.version_tag_id
INNER JOIN
    layer_references lr ON lr.snapshot_layer_id = sl.id
WHERE
    lr.database_file_id = $1
ORDER BY
    sl.id DESC,
    v.id DESC;
