-- name: CalcFileSize :one
SELECT 
    UPPER(e.file_range)::BIGINT as file_size
FROM 
    chunks e
INNER JOIN 
    file_snapshot_layers fsl ON e.snapshot_layer_id = fsl.snapshot_layer_id
WHERE 
    -- if versionedLayerID is 0, then we don't filter by layer ID
    (sqlc.arg('versionedLayerID')::BIGINT = 0 OR e.snapshot_layer_id <= sqlc.arg('versionedLayerID')::BIGINT) AND
    fsl.file_id = sqlc.arg('fileID') AND
    NOT isempty(e.file_range)
ORDER BY 
    UPPER(e.file_range) DESC
LIMIT 1;

-- name: InsertChunk :exec
INSERT INTO 
    chunks (snapshot_layer_id, layer_range, file_range) 
VALUES 
    ($1, $2, $3);

-- name: GetLayerChunks :many
SELECT 
    layer_range, 
    file_range
FROM 
    chunks
WHERE 
    snapshot_layer_id = $1
ORDER BY 
    id ASC;

-- name: GetOverlappingChunksWithVersion :many
SELECT 
    c.snapshot_layer_id, 
    c.layer_range, 
    c.file_range
FROM 
    chunks c
INNER JOIN 
    file_snapshot_layers fsl ON c.snapshot_layer_id = fsl.snapshot_layer_id
WHERE
    -- if versionedLayerID is 0, then we don't filter by layer ID
    (sqlc.arg('versionedLayerID')::BIGINT = 0 OR c.snapshot_layer_id <= sqlc.arg('versionedLayerID')::BIGINT) AND
    fsl.file_id = sqlc.arg('fileID') AND c.file_range && sqlc.arg('range')::INT8RANGE
ORDER BY 
    c.snapshot_layer_id ASC, c.id ASC;
