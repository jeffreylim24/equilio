-- name: ListUnbalancedTransfers :many
SELECT transfer_id, SUM(amount)::bigint AS total
FROM entries
GROUP BY transfer_id
HAVING SUM(amount) <> 0
ORDER BY transfer_id;

-- name: ListBalanceMismatches :many
SELECT a.id AS account_id, a.balance, COALESCE(SUM(e.amount), 0)::bigint AS entries_total
FROM accounts a
LEFT JOIN entries e ON e.account_id = a.id
GROUP BY a.id
HAVING a.balance <> COALESCE(SUM(e.amount), 0)
ORDER BY a.id;

-- name: GetLedgerTotal :one
SELECT COALESCE(SUM(amount), 0)::bigint AS total
FROM entries;

-- name: ListTransfersWithoutEntries :many
SELECT t.id AS transfer_id
FROM transfers t
LEFT JOIN entries e ON e.transfer_id = t.id
WHERE e.id IS NULL
ORDER BY t.id;
