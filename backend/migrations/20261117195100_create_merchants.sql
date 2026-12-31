-- +goose Up
CREATE TABLE merchants (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name          TEXT NOT NULL,
  api_key_hash  BYTEA NOT NULL UNIQUE,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT name_not_blank CHECK (name ~ '\S'),
  CONSTRAINT name_not_too_long CHECK (char_length(name) <= 200),
  CONSTRAINT hash_is_32_bytes CHECK (octet_length(api_key_hash) = 32)
);

-- +goose Down
DROP TABLE merchants;
