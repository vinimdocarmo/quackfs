-- name: FindWALGeneration :one
SELECT
    wg.wal_sha256,
    wg.candidate_sha256,
    wg.snapshot_layer_id,
    wg.version_tag_id,
    vt.tag
FROM
    wal_generations wg
INNER JOIN
    version_tags vt ON vt.id = wg.version_tag_id
WHERE
    wg.database_file_id = $1;

-- name: RecordWALGeneration :exec
INSERT INTO
    wal_generations (database_file_id, wal_sha256, candidate_sha256, snapshot_layer_id, version_tag_id)
VALUES
    ($1, NULLIF(sqlc.arg('walSha256')::BYTEA, ''::BYTEA), $2, $3, $4)
ON CONFLICT (database_file_id)
DO UPDATE SET
    wal_sha256 = EXCLUDED.wal_sha256,
    candidate_sha256 = EXCLUDED.candidate_sha256,
    snapshot_layer_id = EXCLUDED.snapshot_layer_id,
    version_tag_id = EXCLUDED.version_tag_id;

-- name: DeleteWALGeneration :exec
DELETE FROM
    wal_generations
WHERE
    database_file_id = $1;
