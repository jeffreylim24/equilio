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

-- Claims a delivery that is due, or whose worker let its lease run out, and returns everything
-- needed to send it. The lease ID is new for each claim. The attempt is counted here and not when
-- it fails, so that one ended by a crash counts too.
--
-- URLs take turns: of those with something to send, the one tried longest ago goes next, with its
-- oldest delivery. So a URL waits for its turn at most, and not for the whole backlog of the others.
-- A URL that is already being sent to is skipped, so a slow one holds up one worker and not all of them.
--
-- With as many slow URLs as workers, a turn can still take a while to come. So some workers set skip_slow,
-- and some skip_new too, because replacing a URL again and again would otherwise always give a clean one.
-- A URL that starts to hang, at any age, still holds such a worker for one send, and only then counts as slow.
--
-- The URL is locked before the delivery, the same order as when switching one off, so the two can't
-- deadlock. It also means that only one worker at a time picks from a URL.
-- name: ClaimNextDelivery :one
WITH turn AS (
  SELECT endpoint.id FROM webhook_endpoints AS endpoint
  WHERE endpoint.disabled_at IS NULL
    AND (NOT @skip_new::bool OR endpoint.created_at <= now() - interval '10 minutes')
    AND (NOT @skip_slow::bool OR endpoint.slow_until <= now())
    AND EXISTS (
      SELECT 1 FROM deliveries AS due
      WHERE due.webhook_endpoint_id = endpoint.id
        AND ((due.status = 'pending' AND due.next_attempt_at <= now())
          OR (due.status = 'processing' AND due.locked_until < now()))
    )
    AND NOT EXISTS (
      SELECT 1 FROM deliveries AS sending
      WHERE sending.webhook_endpoint_id = endpoint.id
        AND sending.status = 'processing' AND sending.locked_until >= now()
    )
    -- Looks always true, but isn't when another worker took this URL after this query began.
    -- Postgres then checks the new version of the row, while subqueries still read the old one. The
    -- times differ, so this worker moves on to the next URL instead of trying the same one.
    AND endpoint.last_attempt_at = (
      SELECT seen.last_attempt_at FROM webhook_endpoints AS seen WHERE seen.id = endpoint.id
    )
  ORDER BY endpoint.last_attempt_at, endpoint.id
  LIMIT 1
  FOR NO KEY UPDATE SKIP LOCKED
), candidate AS (
  -- Written without joins, so that Postgres reads the URL's deliveries in the order of
  -- deliveries_unfinished and stops at the first. With a join it can read the whole table.
  SELECT delivery.id FROM deliveries AS delivery
  WHERE delivery.webhook_endpoint_id = (SELECT id FROM turn)
    AND ((delivery.status = 'processing' AND delivery.locked_until < now())
      OR (delivery.status = 'pending' AND delivery.next_attempt_at <= now()
        -- A send that a crash cut short comes back before anything else for its URL. Otherwise
        -- one_send_per_endpoint would refuse every other delivery, forever.
        AND NOT EXISTS (
          SELECT 1 FROM deliveries AS crashed
          WHERE crashed.webhook_endpoint_id = delivery.webhook_endpoint_id
            AND crashed.status = 'processing'
        )))
  ORDER BY delivery.id
  LIMIT 1
  FOR UPDATE SKIP LOCKED
), took_turn AS (
  -- The turn is also used up if there is no candidate after all, because a worker whose lease ran
  -- out is recording its result right now. That is rare, and the delivery isn't lost.
  UPDATE webhook_endpoints SET last_attempt_at = now()
  FROM turn WHERE webhook_endpoints.id = turn.id
)
UPDATE deliveries
SET status = 'processing',
    attempts = attempts + 1,
    locked_until = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    lease_id = gen_random_uuid()
FROM events, webhook_endpoints
WHERE deliveries.id = (SELECT id FROM candidate)
  AND events.id = deliveries.event_id
  AND webhook_endpoints.id = deliveries.webhook_endpoint_id
RETURNING deliveries.id, deliveries.lease_id, deliveries.attempts, deliveries.webhook_endpoint_id,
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

-- Makes a delivery due now. attempts stays, so one that had failed for good gets a single try more.
-- Changes nothing (0 rows) if the delivery is being sent, or has reached its end some other way.
-- name: ResendDelivery :execrows
UPDATE deliveries
SET status = 'pending', next_attempt_at = now()
WHERE id = @id AND status IN ('failed', 'pending');

-- name: CreateDeliveryAttempt :exec
INSERT INTO delivery_attempts (delivery_id, attempt, http_status, error)
VALUES (@delivery_id, @attempt, @http_status, @error);

-- name: ListDeliveryAttempts :many
SELECT attempt, finished_at, http_status, error FROM delivery_attempts
WHERE delivery_id = @delivery_id
ORDER BY attempt;

-- Newest first, for all of a merchant's URLs, also those switched off. Paging by ID skips none as long
-- as one relay runs: deliveries then appear in the order of their IDs. With two, a lower ID could
-- appear after a page has gone past it.
--
-- Takes up to a page from each URL and merges them, so that Postgres stops early in
-- deliveries_by_endpoint. With a plain join it can read every merchant's deliveries to find a few.
-- name: ListDeliveries :many
SELECT recent.id, recent.event_id, events.type AS event_type, recent.webhook_endpoint_id, endpoint.url,
  recent.status, recent.attempts,
  (CASE WHEN recent.status = 'pending' THEN recent.next_attempt_at END)::timestamptz AS next_attempt_at,
  recent.created_at
FROM webhook_endpoints AS endpoint
CROSS JOIN LATERAL (
  SELECT * FROM deliveries
  WHERE deliveries.webhook_endpoint_id = endpoint.id
    AND deliveries.id < @before
    AND (sqlc.narg(status)::text IS NULL OR deliveries.status = sqlc.narg(status))
  ORDER BY deliveries.id DESC
  LIMIT @max_rows
) AS recent
JOIN events ON events.id = recent.event_id
WHERE endpoint.merchant_id = @merchant_id
ORDER BY recent.id DESC
LIMIT @max_rows;

-- merchant_id is the owner: a delivery belongs to the merchant whose URL it goes to.
-- name: GetDelivery :one
SELECT delivery.id, delivery.event_id, events.type AS event_type, delivery.webhook_endpoint_id, endpoint.url,
  delivery.status, delivery.attempts,
  (CASE WHEN delivery.status = 'pending' THEN delivery.next_attempt_at END)::timestamptz AS next_attempt_at,
  delivery.created_at,
  endpoint.merchant_id, events.payload
FROM deliveries AS delivery
JOIN webhook_endpoints AS endpoint ON endpoint.id = delivery.webhook_endpoint_id
JOIN events ON events.id = delivery.event_id
WHERE delivery.id = @id;
