-- +goose Up
-- One row per attempt whose result was recorded. An attempt has none if the server crashed, saving the
-- result failed, or the URL was switched off during the send, so the numbers can have gaps.
CREATE TABLE delivery_attempts (
  delivery_id   BIGINT NOT NULL REFERENCES deliveries(id),
  attempt       INT NOT NULL,
  finished_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- Null if there was no answer, or one that could not be read.
  http_status   INT,
  -- Null if the merchant accepted the delivery. Merchants can read it, so it is one of four fixed
  -- texts: the real error can name an address on our own network.
  error         TEXT,
  PRIMARY KEY (delivery_id, attempt),
  CONSTRAINT error_valid CHECK (error IN ('timeout', 'connection failed', 'address not allowed', 'bad status'))
);

-- +goose Down
DROP TABLE delivery_attempts;
