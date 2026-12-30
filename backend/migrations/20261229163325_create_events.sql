-- +goose Up
CREATE TABLE events (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  transfer_id   BIGINT NOT NULL REFERENCES transfers(id),
  type          TEXT NOT NULL,
  payload       JSONB NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  processed_at  TIMESTAMPTZ,
  CONSTRAINT one_event_per_type UNIQUE (transfer_id, type)
);

-- Lists only the events the relay still has to handle. Without it, finding the next one means
-- reading past every event ever processed.
CREATE INDEX events_unprocessed ON events (id) WHERE processed_at IS NULL;

-- +goose Down
DROP TABLE events;
