-- name: CreateEntry :one
INSERT INTO entries (transfer_id, account_id, amount)
VALUES (@transfer_id, @account_id, @amount)
RETURNING *;
