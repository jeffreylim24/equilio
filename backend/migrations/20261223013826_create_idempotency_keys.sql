-- +goose Up
CREATE TABLE idempotency_keys (
  merchant_id       BIGINT NOT NULL REFERENCES merchants(id),
  idempotency_key   TEXT NOT NULL,
  request_body      JSONB NOT NULL,
  response_status   INT,
  response_body     JSONB,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (merchant_id, idempotency_key)
);

-- +goose Down
DROP TABLE idempotency_keys;
