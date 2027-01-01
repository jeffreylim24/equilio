-- +goose Up
CREATE TABLE entries (
  id            BIGINT  GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  transfer_id   BIGINT  NOT NULL REFERENCES transfers(id),
  account_id    BIGINT  NOT NULL REFERENCES accounts(id),
  amount        BIGINT  NOT NULL, 
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT amount_nonzero             CHECK (amount <> 0),
  CONSTRAINT one_entry_per_transaction  UNIQUE (transfer_id, account_id)
);

-- One account's history, newest first, a page at a time.
CREATE INDEX entries_by_account ON entries (account_id, id);

CREATE TRIGGER entries_append_only
  BEFORE UPDATE OR DELETE ON entries
  FOR EACH STATEMENT
  EXECUTE FUNCTION forbid_update_delete();

-- +goose Down
DROP TABLE entries;
