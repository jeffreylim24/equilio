-- name: ClaimIdempotencyKey :execrows
INSERT INTO idempotency_keys (merchant_id, idempotency_key, operation, request_body)
VALUES (@merchant_id, @idempotency_key, @operation, @request_body)
ON CONFLICT (merchant_id, idempotency_key) DO NOTHING;

-- name: GetStoredResponse :one
SELECT response_status, response_body, (request_body = @request_body AND operation = @operation)::boolean AS same_request
FROM idempotency_keys
WHERE merchant_id = @merchant_id AND idempotency_key = @idempotency_key;

-- name: SetResponse :exec
UPDATE idempotency_keys
SET response_status = @response_status, response_body = @response_body
WHERE merchant_id = @merchant_id AND idempotency_key = @idempotency_key;
