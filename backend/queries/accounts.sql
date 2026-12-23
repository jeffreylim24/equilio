-- name: CreateAccount :one
INSERT INTO accounts (name, merchant_id)
VALUES (@name, @merchant_id::bigint)
RETURNING *;

-- name: GetAccountByID :one
SELECT * FROM accounts
WHERE id = $1;

-- name: GetAccountByIDForUpdate :one
SELECT * FROM accounts
WHERE id = $1
FOR UPDATE;

-- name: DeductAccountBalance :one
UPDATE accounts
SET balance = balance - @amount
WHERE id = @id
RETURNING *;

-- name: AddAccountBalance :one
UPDATE accounts
SET balance = balance + @amount
WHERE id = @id
RETURNING *;

-- name: GetFundingAccountID :one
SELECT id FROM accounts
WHERE is_funding;
