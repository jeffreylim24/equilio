-- One pending delivery for each URL of the merchants on either side of the event's transfer.
-- IN lists each endpoint once, even when both accounts belong to the same merchant.
-- name: CreateDeliveries :exec
INSERT INTO deliveries (event_id, webhook_endpoint_id)
SELECT @event_id, webhook_endpoints.id
FROM webhook_endpoints
WHERE webhook_endpoints.merchant_id IN (
  SELECT accounts.merchant_id
  FROM events
  JOIN transfers ON transfers.id = events.transfer_id
  JOIN accounts ON accounts.id IN (transfers.from_account_id, transfers.to_account_id)
  WHERE events.id = @event_id
);

-- Claims the oldest delivery that is waiting, or whose worker let its lease run out, and returns
-- everything needed to send it. The lease ID is new for each claim.
-- name: ClaimNextDelivery :one
UPDATE deliveries
SET status = 'processing',
    locked_until = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    lease_id = gen_random_uuid()
FROM events, webhook_endpoints
WHERE deliveries.id = (
    SELECT id FROM deliveries
    WHERE status = 'pending' OR (status = 'processing' AND locked_until < now())
    ORDER BY id
    LIMIT 1
    FOR UPDATE SKIP LOCKED
  )
  AND events.id = deliveries.event_id
  AND webhook_endpoints.id = deliveries.webhook_endpoint_id
RETURNING deliveries.id, deliveries.lease_id, webhook_endpoints.url,
  events.id AS event_id, events.type AS event_type, events.payload;

-- Changes nothing (0 rows) if another worker has claimed the delivery since.
-- name: MarkDelivered :execrows
UPDATE deliveries
SET status = 'delivered'
WHERE id = @id AND lease_id = @lease_id;
