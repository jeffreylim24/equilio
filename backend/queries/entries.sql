-- name: CreateEntry :one
INSERT INTO entries (transfer_id, account_id, amount)
VALUES (@transfer_id, @account_id, @amount)
RETURNING *;

-- name: ListEntriesByAccount :many
-- Newest first. An ID is never reused and an account's entries get theirs one at a time, under its
-- row lock, so paging by ID neither skips nor repeats one.
SELECT
  e.id,
  e.transfer_id,
  t.type,
  e.amount,
  (CASE WHEN t.from_account_id = e.account_id THEN t.to_account_id ELSE t.from_account_id END)::bigint AS other_account_id,
  e.created_at
FROM entries e
JOIN transfers t ON t.id = e.transfer_id
WHERE e.account_id = @account_id AND e.id < @before
ORDER BY e.id DESC
LIMIT @max_rows;

-- name: ListEntriesByTransfer :many
-- The sending side first: its amount is the negative one.
SELECT account_id, amount FROM entries
WHERE transfer_id = @transfer_id
ORDER BY amount;
