-- name: CreateEvent :exec
INSERT INTO events (transfer_id, type, payload)
VALUES (@transfer_id, @type, @payload);

-- name: LockNextUnprocessedEvent :one
SELECT * FROM events
WHERE processed_at IS NULL
ORDER BY id
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- name: MarkEventProcessed :exec
UPDATE events
SET processed_at = now()
WHERE id = @id;
