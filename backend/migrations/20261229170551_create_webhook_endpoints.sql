-- +goose Up
CREATE TABLE webhook_endpoints (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  merchant_id   BIGINT NOT NULL REFERENCES merchants(id),
  url           TEXT NOT NULL,
  -- Plain text, not a hash: signing needs the secret itself.
  secret        TEXT NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- Anyone could forge a signature made with an empty or guessable secret.
  CONSTRAINT secret_long_enough CHECK (length(secret) >= 32),
  CONSTRAINT no_duplicate_url_per_merchant UNIQUE (merchant_id, url)
);

-- +goose Down
DROP TABLE webhook_endpoints;