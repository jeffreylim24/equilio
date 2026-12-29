-- +goose Up
CREATE TABLE deliveries (
  id                    BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id              BIGINT NOT NULL REFERENCES events(id),
  webhook_endpoint_id   BIGINT NOT NULL REFERENCES webhook_endpoints(id),
  status                TEXT NOT NULL DEFAULT 'pending',
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT status_valid                CHECK (status IN ('pending', 'delivered')),
  CONSTRAINT one_delivery_per_endpoint   UNIQUE (event_id, webhook_endpoint_id)
);

-- +goose Down
DROP TABLE deliveries;
