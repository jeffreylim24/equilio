-- +goose Up
CREATE TABLE accounts (
  id          BIGINT  GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name        TEXT    NOT NULL,
  balance     BIGINT  NOT NULL DEFAULT 0,
  is_funding  BOOLEAN NOT NULL DEFAULT false,
  CONSTRAINT name_not_blank       CHECK (name ~ '\S'),
  CONSTRAINT balance_nonnegative  CHECK (balance >= 0 OR is_funding)
);

CREATE UNIQUE INDEX one_funding_account
ON accounts (is_funding)
WHERE is_funding;

-- +goose Down
DROP TABLE accounts;