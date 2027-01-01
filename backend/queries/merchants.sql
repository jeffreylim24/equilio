-- name: GetMerchantIDByHash :one
SELECT id FROM merchants
WHERE api_key_hash = $1;

-- name: CreateMerchant :one
INSERT INTO merchants (name, api_key_hash)
VALUES (@name, @api_key_hash)
RETURNING id, name, created_at;

-- Makes a merchant's account creations and webhook URL registrations queue up. NO KEY UPDATE rather
-- than UPDATE: a transfer's foreign key checks take FOR KEY SHARE on the same row, which this lock
-- lets through.
-- name: LockMerchant :one
SELECT id FROM merchants
WHERE id = @id
FOR NO KEY UPDATE;
