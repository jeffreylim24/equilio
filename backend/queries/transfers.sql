-- name: CreateNewTransfer :one
INSERT INTO transfers (from_account_id, to_account_id, amount, type)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetTransferByID :one
SELECT * FROM transfers
WHERE id = @id;
