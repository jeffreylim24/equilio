-- +goose Up
CREATE TABLE accounts (
  id          BIGINT  GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name        TEXT    NOT NULL,
  balance     BIGINT  NOT NULL DEFAULT 0,
  is_funding  BOOLEAN NOT NULL DEFAULT false,
  merchant_id BIGINT  REFERENCES merchants(id),
  CONSTRAINT name_not_blank       CHECK (name ~ '\S'),
  CONSTRAINT name_not_too_long    CHECK (char_length(name) <= 200),
  CONSTRAINT balance_nonnegative  CHECK (balance >= 0 OR is_funding),
  CONSTRAINT owner_unless_funding CHECK (is_funding = (merchant_id IS NULL))
);

CREATE UNIQUE INDEX one_funding_account
ON accounts (is_funding)
WHERE is_funding;

-- Serves a merchant's account count and their list, which is ordered by id.
CREATE INDEX accounts_by_merchant ON accounts (merchant_id, id);

-- The one account money enters through; deposits fail without it.
INSERT INTO accounts (name, is_funding) VALUES ('Funding', true);

-- +goose Down
DROP TABLE accounts;