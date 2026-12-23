-- name: FindReservation :one
SELECT
    reservation_id
FROM
    reservations
WHERE
    database_file_id = $1 AND request_key = $2 AND candidate_sha256 = $3;

-- name: Reserve :exec
INSERT INTO
    reservations (reservation_id, database_file_id, request_key, candidate_sha256)
VALUES
    ($1, $2, $3, $4);

-- name: DeleteReservation :exec
DELETE FROM
    reservations
WHERE
    reservation_id = $1;
