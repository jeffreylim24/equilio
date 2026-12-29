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

-- +goose Down
DROP TABLE events;
