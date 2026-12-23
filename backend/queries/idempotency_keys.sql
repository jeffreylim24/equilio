-- name: ClaimIdempotencyKey :execrows
INSERT INTO idempotency_keys (idempotency_key, request_body)
VALUES (@idempotency_key, @request_body)
ON CONFLICT (idempotency_key) DO NOTHING;

-- name: GetStoredResponse :one
SELECT response_status, response_body, (request_body = @request_body)::boolean AS same_body
FROM idempotency_keys
WHERE idempotency_key = @idempotency_key;

-- name: SetResponse :exec
UPDATE idempotency_keys
SET response_status = @response_status, response_body = @response_body
WHERE idempotency_key = @idempotency_key;
