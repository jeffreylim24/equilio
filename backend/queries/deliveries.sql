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
