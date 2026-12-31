-- name: GetMerchantIDByHash :one
SELECT id FROM merchants
WHERE api_key_hash = $1;

-- name: CreateMerchant :one
INSERT INTO merchants (name, api_key_hash)
VALUES (@name, @api_key_hash)
RETURNING id, name, created_at;
