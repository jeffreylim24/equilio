# Equilio

A small Stripe-style **payments ledger and webhook service**, written in Go on PostgreSQL.

Merchants hold accounts, move money between them through an API, and are told about each transfer
through signed webhooks. It has few features on purpose. The goal is that every one of them stays
correct when requests race each other, processes crash, and clients retry, and that tests prove it.

> **Status: work in progress.** The payments side works: accounts, transfers, a double-entry ledger,
> idempotency keys and API keys. Webhooks are next. See [Roadmap](#roadmap).

## What it guarantees

Each guarantee has a test on real Postgres that fails when the protection is removed.

| Guarantee | How | Proved by |
| --- | --- | --- |
| Concurrent transfers can't overdraw an account | The balance is checked while holding a row lock (`SELECT ... FOR UPDATE`) | 50 withdrawals of 10 at once from a balance of 100: exactly 10 succeed, 40 get `409` |
| Opposite transfers don't deadlock | Both accounts are locked, lowest ID first | 50 transfers at once, half A→B and half B→A: all succeed |
| A retry never pays twice | Idempotency keys, unique per merchant and saved in the same transaction as the transfer | The same request 50 times at once: one transfer, and all 50 get the same response |
| A failed transfer leaves nothing behind | Balances, transfer and ledger entries are written in one transaction | The last write is forced to fail: everything is rolled back |
| Money isn't created or lost unnoticed | Double-entry ledger in integer cents, append-only through database triggers, checked by a reconciler | Damage planted in the ledger is reported exactly |
| Merchants can only spend and see their own money | API keys, stored only as SHA-256 hashes, and an ownership check | Another merchant's account, or the internal funding account: `403` |

Planned with webhooks:

| Guarantee | How |
| --- | --- |
| No webhook is lost, even after a crash | Transactional outbox, plus a Postgres-backed job queue (`FOR UPDATE SKIP LOCKED`) |
| Receivers can trust webhooks | HMAC-SHA256 signatures over `timestamp.payload`, with retries, backoff and a dead-letter queue |

## Stack

- **Go**, standard library `net/http` routing
- **PostgreSQL 17** via [pgx](https://github.com/jackc/pgx), with
  [sqlc](https://sqlc.dev) generating type-safe Go from hand-written SQL (no ORM)
- [goose](https://github.com/pressly/goose) for migrations
- Tests run against real Postgres, with Go's race detector on
- Planned: Postgres as the job queue (no message broker), k6 load tests, a small React + TypeScript dashboard, Fly.io deploy, GitHub Actions CI

## Running locally

Requirements: Go, Docker, and the goose CLI:

```sh
go install github.com/pressly/goose/v3/cmd/goose@v3.30.1
```

```sh
# 1. Start Postgres
docker compose up -d

# 2. Configure the backend
cd backend
cp .env.example .env

# 3. Apply migrations (goose reads GOOSE_* from the environment)
set -a; source .env; set +a
goose up

# 4. Run the server (default port 8080)
go run .
```

## Tests

From `backend/`, with Postgres running and `.env` loaded:

```sh
go test -count=1 -race ./...
```

They use a separate database, `equilio_test`, which Docker Compose creates the first time it starts.

## API

Every request needs an API key: `Authorization: Bearer <key>`. A missing or unknown key gets `401`.

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `POST` | `/accounts` | `{"name": "..."}` | `201` with the account, owned by the caller | `400` invalid name |
| `GET` | `/accounts/{id}` | | `200` with the account | `400` bad ID, `403` not yours, `404` not found |
| `POST` | `/transfers` | `{"from_account_id": 2, "to_account_id": 3, "amount": 500}` | `201` with the transfer | `400` bad input, `403` not your `from` account or sending to the funding account, `404` account not found, `409` insufficient balance, `422` key reused with a different body |

`POST /transfers` also needs an `Idempotency-Key` header of up to 255 bytes. Sending the same key and body again returns the
original response without moving money again. You can send *to* any merchant's account, but only *from* your own.

Amounts are integer cents (SGD).

### Try it

There is no sign-up yet, so add a merchant by hand. Only the hash of its key is stored:

```sh
docker compose exec db psql -U equilio -c \
  "INSERT INTO merchants (name, api_key_hash) VALUES ('Alice', sha256('alice-dev-key'));"

curl -s -X POST localhost:8080/accounts \
  -H "Authorization: Bearer alice-dev-key" -d '{"name": "Savings"}'
# {"id":2,"name":"Savings","balance":0,"is_funding":false,"merchant_id":1}

curl -s localhost:8080/accounts/2 -H "Authorization: Bearer alice-dev-key"
```

Account 1 is the internal funding account, which stands for the outside world. Money enters only as a
transfer from it, through an internal function that no API route reaches. There is no command for that
yet, so new accounts stay at 0 outside the tests. Merchants can't send money to it either.

## Project layout

```
docker-compose.yml     Postgres 17 for local development and tests
backend/
  main.go              config, DB pool, server
  routes.go            every endpoint
  auth.go              API key check, account ownership
  handlers.go          HTTP handlers
  idempotency.go       claim a key, replay or save its response
  transfer.go          locking, moving money, internal deposits
  reconcile.go         ledger checks
  *_test.go            integration tests on real Postgres
  migrations/          goose SQL migrations (schema)
  queries/             hand-written SQL that sqlc compiles
  db/                  sqlc-generated code (do not edit; run `sqlc generate`)
```

## Roadmap

- [x] Accounts and transfers, with row locking
- [x] Double-entry, append-only ledger and a reconciler that checks it
- [x] Idempotency keys
- [x] Merchant API keys and account ownership
- [ ] Transactional outbox, relay and webhook delivery worker
- [ ] Fake merchant receiver with failure knobs, and crash tests
- [ ] Chaos run with measured results
- [ ] Dashboard, CI, deploy
