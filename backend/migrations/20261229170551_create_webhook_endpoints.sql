-- +goose Up
CREATE TABLE webhook_endpoints (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  merchant_id   BIGINT NOT NULL REFERENCES merchants(id),
  url           TEXT NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT no_duplicate_url_per_merchant UNIQUE (merchant_id, url)
);

-- +goose Down
DROP TABLE webhook_endpoints;