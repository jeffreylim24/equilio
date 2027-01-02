-- Active means not switched off.
-- name: CountActiveWebhookEndpoints :one
SELECT count(*) FROM webhook_endpoints
WHERE merchant_id = @merchant_id AND disabled_at IS NULL;

-- The columns are named, here and below, so that the secret is only ever returned on purpose.
-- name: CreateWebhookEndpoint :one
INSERT INTO webhook_endpoints (merchant_id, url, secret)
VALUES (@merchant_id, @url, @secret)
RETURNING id, url, secret, created_at;

-- name: ListActiveWebhookEndpoints :many
SELECT id, url, created_at FROM webhook_endpoints
WHERE merchant_id = @merchant_id AND disabled_at IS NULL
ORDER BY id;

-- name: GetWebhookEndpointOwner :one
SELECT merchant_id FROM webhook_endpoints
WHERE id = @id;

-- Changes nothing if the URL is already off, so the first time stays.
-- name: DisableWebhookEndpoint :exec
UPDATE webhook_endpoints
SET disabled_at = now()
WHERE id = @id AND disabled_at IS NULL;

-- For a URL that was slow to answer. Until the 10 minutes are over, a quick answer changes nothing: a URL
-- that hangs every other time would otherwise keep coming back to the workers that skip slow ones.
-- name: MarkWebhookEndpointSlow :exec
UPDATE webhook_endpoints
SET slow_until = now() + interval '10 minutes'
WHERE id = @id;

-- FOR SHARE keeps the URL from being switched off, and workers from claiming its deliveries, until
-- the transaction ends. If the URL is being switched off already, this waits, and then returns the
-- new disabled_at.
-- name: LockWebhookEndpoint :one
SELECT disabled_at FROM webhook_endpoints
WHERE id = @id
FOR SHARE;
