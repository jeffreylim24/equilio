-- +goose Up
CREATE TABLE deliveries (
  id                    BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id              BIGINT NOT NULL REFERENCES events(id),
  webhook_endpoint_id   BIGINT NOT NULL REFERENCES webhook_endpoints(id),
  status                TEXT NOT NULL DEFAULT 'pending',
  attempts              INT NOT NULL DEFAULT 0,
  next_attempt_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  locked_until          TIMESTAMPTZ,
  lease_id              UUID,
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT status_valid                CHECK (status IN ('pending', 'processing', 'delivered', 'failed', 'canceled')),
  -- Without an end time, a crashed worker's delivery would stay claimed forever.
  CONSTRAINT processing_has_lease        CHECK (status <> 'processing' OR (locked_until IS NOT NULL AND lease_id IS NOT NULL)),
  CONSTRAINT one_delivery_per_endpoint   UNIQUE (event_id, webhook_endpoint_id)
);

-- At most one delivery is being sent to an endpoint, so a slow one holds up one worker and not all.
CREATE UNIQUE INDEX one_send_per_endpoint ON deliveries (webhook_endpoint_id) WHERE status = 'processing';

-- Lists, for each URL, only the deliveries that a worker may still have to send. Without it, finding
-- the next one means reading past every delivery ever finished.
CREATE INDEX deliveries_unfinished ON deliveries (webhook_endpoint_id, id) WHERE status IN ('pending', 'processing');

-- For a merchant's list, which also shows the finished ones.
CREATE INDEX deliveries_by_endpoint ON deliveries (webhook_endpoint_id, id);

-- +goose Down
DROP TABLE deliveries;
