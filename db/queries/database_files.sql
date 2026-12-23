-- name: GetDatabaseFileIDByName :one
SELECT id FROM database_files WHERE name = $1;

-- name: InsertDatabaseFile :one
INSERT INTO database_files (name) VALUES ($1) RETURNING id;

-- name: GetAllDatabaseFiles :many
SELECT id, name FROM database_files;

-- name: LockDatabaseFileForCheckpoint :exec
SELECT pg_advisory_xact_lock(sqlc.arg('databaseFileID')::BIGINT);
