-- +goose Up
CREATE TABLE webhook_endpoints (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  merchant_id   BIGINT NOT NULL REFERENCES merchants(id),
  url           TEXT NOT NULL,
  -- Plain text, not a hash: signing needs the secret itself.
  secret        TEXT NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- When the merchant switched the URL off. The row stays, because deliveries refer to it.
  disabled_at   TIMESTAMPTZ,
  -- Anyone could forge a signature made with an empty or guessable secret.
  CONSTRAINT secret_long_enough CHECK (length(secret) >= 32)
);

-- Only among active URLs, so that one switched off can be registered again.
CREATE UNIQUE INDEX no_duplicate_active_url ON webhook_endpoints (merchant_id, url) WHERE disabled_at IS NULL;

-- +goose Down
DROP TABLE webhook_endpoints;