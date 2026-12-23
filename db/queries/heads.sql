-- name: SetHead :exec
INSERT INTO heads (database_file_id, version_tag_id)
VALUES ($1, $2)
ON CONFLICT (database_file_id)
DO UPDATE SET version_tag_id = $2, created_at = CURRENT_TIMESTAMP;

-- name: GetHeadVersionTag :one
SELECT v.id as version_tag_id, v.tag as tag
FROM heads h
JOIN version_tags v ON h.version_tag_id = v.id
WHERE h.database_file_id = $1;

-- name: DeleteHead :exec
DELETE FROM heads
WHERE database_file_id = $1;

-- name: GetAllHeads :many
SELECT h.database_file_id, df.name as database_file_name, v.id as version_tag_id, v.tag as tag
FROM heads h
JOIN database_files df ON h.database_file_id = df.id
JOIN version_tags v ON h.version_tag_id = v.id;
