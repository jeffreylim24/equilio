-- name: GetMerchantIDByHash :one
SELECT id FROM merchants
WHERE api_key_hash = $1;
