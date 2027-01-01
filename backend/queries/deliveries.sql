-- One pending delivery for each active URL of the merchants on either side of the event's transfer.
-- IN lists each endpoint once, even when both accounts belong to the same merchant.
--
-- FOR SHARE keeps a URL from being switched off until the deliveries are committed, where its
-- cancel can see them. If the URL is being switched off already, this waits, and then checks
-- disabled_at again on the new version of the row. The foreign key's own lock does neither.
-- ORDER BY makes every relay lock the URLs in the same order.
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
)
  AND webhook_endpoints.disabled_at IS NULL
ORDER BY webhook_endpoints.id
FOR SHARE OF webhook_endpoints;

-- Claims the oldest delivery that is due, or whose worker let its lease run out, and returns
-- everything needed to send it. The lease ID is new for each claim. The attempt is counted here
-- and not when it fails, so that one ended by a crash counts too.
--
-- Endpoints that are already being sent to are skipped, so a slow one holds up one worker and not
-- all of them. Claims at the same instant can't see each other; then the one_send_per_endpoint
-- index lets one through and fails the rest.
-- name: ClaimNextDelivery :one
UPDATE deliveries
SET status = 'processing',
    attempts = attempts + 1,
    locked_until = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    lease_id = gen_random_uuid()
FROM events, webhook_endpoints
WHERE deliveries.id = (
    SELECT candidate.id FROM deliveries AS candidate
    WHERE ((candidate.status = 'pending' AND candidate.next_attempt_at <= now())
        OR (candidate.status = 'processing' AND candidate.locked_until < now()))
      AND NOT EXISTS (
        SELECT 1 FROM deliveries AS other
        WHERE other.webhook_endpoint_id = candidate.webhook_endpoint_id
          AND other.status = 'processing' AND other.id <> candidate.id
      )
    ORDER BY candidate.id
    LIMIT 1
    FOR UPDATE SKIP LOCKED
  )
  AND events.id = deliveries.event_id
  AND webhook_endpoints.id = deliveries.webhook_endpoint_id
RETURNING deliveries.id, deliveries.lease_id, deliveries.attempts,
  webhook_endpoints.url, webhook_endpoints.secret,
  events.id AS event_id, events.type AS event_type, events.payload;

-- This query and the two below change nothing (0 rows) if the delivery has lost this lease since:
-- another worker has claimed it, or its URL has been switched off.
-- name: MarkDelivered :execrows
UPDATE deliveries
SET status = 'delivered'
WHERE id = @id AND lease_id = @lease_id;

-- name: ScheduleRetry :execrows
UPDATE deliveries
SET status = 'pending', next_attempt_at = now() + make_interval(secs => sqlc.arg(wait_seconds)::float8)
WHERE id = @id AND lease_id = @lease_id;

-- name: MarkFailed :execrows
UPDATE deliveries
SET status = 'failed'
WHERE id = @id AND lease_id = @lease_id;

-- For a URL being switched off. Without its lease, a send that is under way can't record a result.
-- name: CancelDeliveries :exec
UPDATE deliveries
SET status = 'canceled', lease_id = NULL, locked_until = NULL
WHERE webhook_endpoint_id = @webhook_endpoint_id AND status IN ('pending', 'processing');
