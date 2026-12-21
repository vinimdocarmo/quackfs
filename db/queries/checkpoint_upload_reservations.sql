-- name: FindCheckpointUploadReservation :one
SELECT
    upload_id
FROM
    checkpoint_upload_reservations
WHERE
    file_id = $1 AND candidate_sha256 = $2;

-- name: ReserveCheckpointUpload :exec
INSERT INTO
    checkpoint_upload_reservations (upload_id, file_id, candidate_sha256)
VALUES
    (nextval(pg_get_serial_sequence('snapshot_layers', 'id')), $1, $2);

-- name: DeleteCheckpointUploadReservation :exec
DELETE FROM
    checkpoint_upload_reservations
WHERE
    upload_id = $1;
