-- +goose Up
CREATE TABLE transfers (
  id                BIGINT  GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  from_account_id  BIGINT  NOT NULL REFERENCES accounts(id),
  to_account_id     BIGINT  NOT NULL REFERENCES accounts(id),
  amount            BIGINT  NOT NULL, 
  type              TEXT    NOT NULL,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT amount_positive      CHECK (amount > 0),
  CONSTRAINT accounts_different   CHECK (from_account_id <> to_account_id),
  CONSTRAINT type_known           CHECK (type IN ('transfer', 'deposit', 'withdrawal'))
);

-- +goose StatementBegin
CREATE FUNCTION forbid_update_delete() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% is append-only', TG_TABLE_NAME
    USING HINT = 'Post a reversal instead.';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER transfers_append_only
  BEFORE UPDATE OR DELETE ON transfers
  FOR EACH STATEMENT
  EXECUTE FUNCTION forbid_update_delete();

-- +goose Down
DROP TABLE transfers;
DROP FUNCTION forbid_update_delete();
