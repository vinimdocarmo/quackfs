-- name: FindCheckpointUploadReservation :one
SELECT
    upload_id
FROM
    checkpoint_upload_reservations
WHERE
    file_id = $1 AND request_key = $2 AND candidate_sha256 = $3;

-- name: ReserveCheckpointUpload :exec
INSERT INTO
    checkpoint_upload_reservations (upload_id, file_id, request_key, candidate_sha256)
VALUES
    ($1, $2, $3, $4);

-- name: DeleteCheckpointUploadReservation :exec
DELETE FROM
    checkpoint_upload_reservations
WHERE
    upload_id = $1;
