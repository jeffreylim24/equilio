-- name: CreateEvent :exec
INSERT INTO events (transfer_id, type, payload)
VALUES (@transfer_id, @type, @payload);