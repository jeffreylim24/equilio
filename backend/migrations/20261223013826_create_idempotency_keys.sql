-- +goose Up
CREATE TABLE idempotency_keys (
  idempotency_key   TEXT PRIMARY KEY,
  request_body      JSONB NOT NULL,
  response_status   INT,
  response_body     JSONB,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE idempotency_keys;
