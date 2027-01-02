# Equilio

[![CI](https://github.com/jeffreylim24/equilio/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/jeffreylim24/equilio/actions/workflows/ci.yml)

A small Stripe-style **payments ledger and webhook service**, written in Go on PostgreSQL.

Merchants hold accounts, move money through an API, and are told about each movement through signed
webhooks. The money is simulated: no bank or card network is involved. The service has few features on
purpose. The goal is that every one of them stays correct when requests race each other, processes crash,
and clients retry, and that tests prove it.

> **Status: work in progress.** Payments and webhooks work and are tested, also under load. A dashboard and
> deployment are next. See [Roadmap](#roadmap).

## What it guarantees

Each guarantee has a test that fails when the protection is removed. The tests run on real Postgres wherever the
database is involved.

| Guarantee | How | Proved by |
| --- | --- | --- |
| Concurrent transfers and withdrawals can't overdraw an account | The balance is checked while holding a row lock (`SELECT ... FOR UPDATE`) | 50 withdrawals of 10 at once from a balance of 100: exactly 10 succeed, 40 get `409` |
| Money moving in opposite directions doesn't deadlock | Both accounts are locked, lowest ID first | Deposits, withdrawals and transfers both ways, 80 at once: all succeed |
| A retry never pays twice | Idempotency keys, unique per merchant and saved in the same transaction as the transfer | The same request 50 times at once: one transfer, and all 50 get the same response |
| A key can't pass one kind of request off as another | The key is saved with its operation: transfer, deposit or withdrawal | A deposit's key and body sent as a withdrawal, and the other way round: `422`, and nothing moves |
| A failed transfer, deposit or withdrawal leaves nothing behind | Balances, transfer and ledger entries are written in one transaction | The last write is forced to fail: everything is rolled back |
| Money isn't created or lost unnoticed | Double-entry ledger in integer cents, append-only through database triggers, checked by a reconciler when the server starts and every hour | Damage planted in the ledger is reported exactly |
| Merchants can only spend and see their own money | API keys, stored only as SHA-256 hashes, and an ownership check | Another merchant's account, its history, a webhook to their URL, a transfer between two other merchants, or the internal funding account: `403` |
| New payments don't shift the pages of a history or of a list of deliveries | Each page starts below an ID, not after a count of rows | A deposit made between two pages: the next one neither repeats nor skips anything |
| A merchant can't have more than 100 accounts, however fast they ask | The merchant's row is locked while the accounts are counted and the new one is inserted | 50 requests at once with room for one more: one succeeds, 49 get `409` |
| No webhook is lost when the server crashes | Transactional outbox: the event is saved in the same transaction as the money. Unfinished deliveries are picked up again when their lease runs out | The real server is ended with `kill -9` five times while 200 payments come in: the merchant ends up with exactly those 200 |
| No webhook is lost when the merchant is down | Up to 23 attempts over about 3 days, with exponential backoff and jitter | The merchant is down for 60 seconds, then fails 30% of requests: every payment arrives |
| A slow merchant doesn't hold up the others | One send at a time per URL, and no database connection held while waiting for an answer | A merchant that never answers has more deliveries queued than there are workers: the next merchant still gets theirs |
| However many URLs are slow, every other one gets its turn | The URL tried longest ago goes next, and a new one starts at the back | 12 URLs that never answer, more than there are workers, have 360 deliveries queued: the next merchant gets theirs without waiting for those |
| URLs known to be slow keep at most 3 of the 10 workers busy | A URL that took over a second to answer counts as slow for 10 minutes, and 7 workers skip it. 4 of those also skip URLs registered in the last 10 minutes | 12 URLs that never answer count as slow and have deliveries queued: 50 webhooks to another URL, or 20 to a new one, all arrive within 5 seconds |
| A URL that is switched off gets nothing new | The URL's row is locked while its deliveries are made, claimed or canceled | Switched off while the relay is making a delivery, in both orders, and while a webhook is being sent: nothing is left to send |
| The history of a webhook agrees with its status | An attempt and what it did to the delivery are written in one transaction | Each of the two writes is forced to fail: the other one isn't kept either |
| Resending a webhook that is being sent doesn't send it twice | One `UPDATE` checks the status and changes it, and skips a delivery that is being sent | Resent at the same moment as a worker takes it, 20 times with different timing: the merchant gets it once each time |
| A webhook can't be resent to a URL that is switched off | The URL's row is locked while it is checked and the delivery is changed | Resent while the URL is being switched off, in both orders: nothing is left to send |
| A merchant can't have more than 3 webhook URLs, however fast they ask | The merchant's row is locked while the URLs are counted and the new one is inserted | 50 requests at once with room for one more: one succeeds, 49 get `409` |
| Webhooks can't be used to reach a private network | The IP address is checked on every connection, after the name is looked up. Redirects are not followed | A hostname that points to this machine, and a redirect to a server on it: neither server gets a request |
| Requests at the same moment can't get past the [limits](#limits) per address, per merchant and per day | Each is counted in memory, behind a lock | The counters themselves, without requests or a database, are asked 2,200 times at once for two clients: exactly 40 each pass the limit per address, and 1,000 each the daily one |
| Stopping the server doesn't cut a payment short | On `SIGTERM` or Ctrl+C it accepts nothing new and finishes the open requests, for up to 35 seconds | Stopped in the middle of a transfer: the client still gets its `201`, and the money has moved |
| Merchants can tell our webhooks from forged ones | HMAC-SHA256 signature over the time and the body, with one secret per URL | Forged, altered and old messages are refused by a merchant that checks them independently |

Webhooks are delivered **at least once**, not exactly once: if a merchant's answer is lost, there is no
way to know whether the message arrived, so it is sent again. Every copy has the same event `id`, so
merchants can ignore repeats.

## Chaos run

One test does everything at once, through the public API. It signs up 10 merchants, each with an account, a
webhook URL and a deposit. Then, for two and a half minutes, 20 clients make payments as fast as they get
answers: 9 in 10 are transfers between two random merchants, and 1 in 10 is a withdrawal. Meanwhile:

- the server is ended with `kill -9` and restarted, three times
- every merchant goes down for 60 seconds, and then fails 30% of requests for another 60
- clients lose 1 answer in 100 and retry with the same idempotency key

Once every webhook has been dealt with, three separate records have to agree: what the clients were told, what
the database holds, and what the merchants saved. The balances have to be what the clients' payments add up to,
and the reconciler has to be clean too.

| Result | |
| --- | --- |
| Payments made | 130,031 |
| Payments lost, wrong, or unknown to the client | 0 |
| Retries of a payment that had already been made | 1,035, none paid twice |
| Webhooks saved by merchants | 243,923 of 243,923, with 5,239 repeats ignored |
| Slowest webhook | 4 min 15 s after the payment, because of the outage and the waits between retries |

| Speed | Calm (first 30 s) | Chaos (next 2 min) |
| --- | --- | --- |
| Payments per second | 864 | 868 |
| p95 response time of `POST /transfers` | 33.1 ms | 27.1 ms |

Measured on an Apple M5 laptop (10 cores, 24 GB) that ran the clients, the server, the merchants and
Postgres 17 in Docker. Requests that got no answer are left out of the response times.

The run differs from production. The server has `DEV_MODE=true`, because the merchants' webhook URLs are `http` on
the same machine. That also switches the [limits](#limits) on requests off: with them, all the clients together
would get 20 requests a second, because they share one address. And the webhook URLs are made to look 10 minutes
old, because 4 of the 10 workers skip newer ones.

The test was checked by breaking the code on purpose: without idempotency keys, or with a worker that
marks failed webhooks as delivered, it fails. To run it yourself, see [Tests](#tests).

## Stack

- **Go**, standard library `net/http` routing
- [golang.org/x/time/rate](https://pkg.go.dev/golang.org/x/time/rate) for the limits on requests
- **PostgreSQL 17** via [pgx](https://github.com/jackc/pgx), with
  [sqlc](https://sqlc.dev) generating type-safe Go from hand-written SQL (no ORM)
- [goose](https://github.com/pressly/goose) for migrations
- Tests run against real Postgres, with Go's race detector on
- Postgres is also the job queue, so there is no message broker
- GitHub Actions runs formatting, `go vet`, `sqlc diff` and the tests on every push
- Planned: a small React + TypeScript dashboard, Fly.io deploy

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

The server reads these from its environment:

| Variable | |
| --- | --- |
| `DATABASE_URL` | Required |
| `PORT` | 8080 if it isn't set |
| `DEV_MODE` | `true` for local development only, see below |
| `CLIENT_IP_HEADER` | The header in which a proxy in front of the server puts the client's address, such as `Fly-Client-IP`. The [limits](#limits) per address need it |

`.env` sets `DEV_MODE=true`. It lets webhook URLs use `http`, any port and private addresses, so that a
merchant's server can run on your own machine. It also switches the limits on requests off. Production must
leave it out: with it, merchants could make the server send requests into its private network. Any value other
than `true` stops the server from starting. If your `.env` is older than this setting, add the line yourself.

Set `CLIENT_IP_HEADER` only behind a proxy that overwrites what the client sent in that header, and puts one address
in it. Otherwise anyone could pretend to be someone else. Behind a proxy without it, all clients share the proxy's
address, and so one limit.

Ctrl+C or `SIGTERM` stops the server. It accepts nothing new, finishes the open requests and exits, after 35
seconds at most, so a hosting platform should wait longer than that before it kills the process. A second signal
ends it at once. A webhook that was being sent is sent again after the next start, like after a crash.

The server checks the ledger when it starts and then every hour, and logs `ledger clean`, or `LEDGER PROBLEM:` with
what is wrong, or `ledger not checked:` with the error. Nothing but the log reports it.

## Tests

From `backend/`, with Postgres running and `.env` loaded:

```sh
go test -count=1 -race ./...
```

They use a separate database, `equilio_test`, which Docker Compose creates the first time it starts.

Three tests are skipped by default because they are slow. The [chaos run](#chaos-run), which logs its
numbers:

```sh
CHAOS=1 go test -count=1 -timeout 20m -v -run TestChaos .
```

One that keeps a merchant down for 60 real seconds and waits out the real retry schedule:

```sh
SLOW_TESTS=1 go test -count=1 -timeout 60m -v -run TestOutage_RealTime .
```

And one that stops the server while a request never finishes, which takes 35 seconds:

```sh
SLOW_TESTS=1 go test -count=1 -v -run TestShutdown_GivesUp .
```

## API

Every request except sign-up and `GET /healthz` needs an API key: `Authorization: Bearer <key>`. A missing or
unknown key gets `401`. Any request but `GET /healthz` can also be refused by one of the [limits](#limits).

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `GET` | `/healthz` | | `200` with `{"status":"ok"}`, for a hosting platform | `503` the database doesn't answer within 2 seconds |
| `POST` | `/merchants` | `{"name": "..."}` | `201` with the merchant and its `api_key` | `400` invalid name |
| `POST` | `/accounts` | `{"name": "..."}` | `201` with the account, owned by the caller | `400` invalid name, `409` you already have 100 accounts |
| `GET` | `/accounts` | | `200` with `{"data": [...]}`: all your accounts, lowest ID first | |
| `GET` | `/accounts/{id}` | | `200` with the account | `400` bad ID, `403` not yours, `404` not found |
| `GET` | `/accounts/{id}/entries` | | `200` with `{"data": [...], "has_more": ...}`: the account's history, newest first | `400` bad ID or page, `403` not yours, `404` not found |
| `GET` | `/transfers/{id}` | | `200` with the transfer and its two ledger `entries`, sending side first | `400` bad ID, `403` neither account is yours, `404` not found |
| `POST` | `/webhook-endpoints` | `{"url": "https://..."}` | `201` with the URL's `id` and its signing `secret` | `400` [URL not accepted](#registering-a-url), `409` you already have this URL, or 3 URLs |
| `GET` | `/webhook-endpoints` | | `200` with `{"data": [...]}`: your active URLs, lowest ID first, without their secrets | |
| `DELETE` | `/webhook-endpoints/{id}` | | `204`: the URL is switched off, also if it already was | `400` bad ID, `403` not yours, `404` not found |
| `GET` | `/deliveries` | | `200` with `{"data": [...], "has_more": ...}`: the [deliveries](#deliveries) to your URLs, newest first | `400` bad status or page |
| `GET` | `/deliveries/{id}` | | `200` with the delivery, its `event` and its `attempt_history` | `400` bad ID, `403` not to your URL, `404` not found |
| `POST` | `/deliveries/{id}/resend` | | `202` with the delivery, which is [due now](#resending) | `400` bad ID, `403` not to your URL, `404` not found, `409` being sent, already delivered, or the URL is switched off |
| `POST` | `/transfers` | `{"from_account_id": 2, "to_account_id": 3, "amount": 500}` | `201` with the transfer | `400` bad input, `403` not your `from` account or sending to the funding account, `404` account not found, `409` insufficient balance, `422` key already used for a different request |
| `POST` | `/test/deposits` | `{"account_id": 2, "amount": 500}` | `201` with the transfer | `400` bad input, `403` not your account, `404` account not found, `422` key already used for a different request |
| `POST` | `/test/withdrawals` | `{"account_id": 2, "amount": 500}` | `201` with the transfer | `400` bad input, `403` not your account, `404` account not found, `409` insufficient balance, `422` key already used for a different request |

The three `POST` requests that move money (`/transfers`, `/test/deposits` and `/test/withdrawals`) also
need an `Idempotency-Key` header of up to 255 bytes. Sending the same request with the same key again
returns the original response without moving money again. One set of keys covers all three, so a key used
for a deposit can't be used for a withdrawal or a transfer. A refused request doesn't use up its key.

You can send *to* any merchant's account, but only *from* your own.

A body is one JSON value. Anything but spaces after it gets a `400`.

Names can be up to 200 characters. Amounts are integer cents (SGD).

A history is a list of ledger entries, one for each movement in or out of the account. An entry has its own
`id`, the `transfer_id`, the `type` of the movement, the `amount` (negative when money left the account),
the `other_account_id` and `created_at`. It comes a page at a time:

- `limit` sets the page size, from 1 to 100. The default is 50.
- `before` takes an entry `id` and returns only older entries. Leave it out to start at the newest.
- `has_more` says whether there are older entries. If it is `true`, ask again with `before` set to the `id`
  of the last entry you got.

Either merchant in a transfer can read it. A deposit or a withdrawal can be read by the merchant whose
account it moved money into or out of.

The two `/test` endpoints stand in for a bank: a deposit brings simulated money into one of your accounts,
and a withdrawal takes it out again. One deposit or withdrawal can be at most 1,000,000 cents
(10,000 SGD). All deposits come from one funding account, whose balance has to fit in 64 bits, so without a
maximum a single huge deposit could block deposits for everyone.

### Limits

| What | Limit | Over it |
| --- | --- | --- |
| Size of a body | 64 KB | `413` |
| Requests from one IP address | 20 a second, and up to 40 at once after a quiet time | `429` |
| Sign-ups from one IP address | 5, and then one more every 12 minutes | `429` |
| Requests by one merchant | 10 a second, and up to 20 at once after a quiet time | `429` |
| `POST` and `DELETE` requests by one merchant | 1,000 a day, which starts at midnight UTC | `429` |
| Size of the database | 4 GB, checked every minute | `503` for every `POST` |
| Size of the database, for webhooks | 4.5 GB, checked every minute | Webhooks wait |

A `429` has a `Retry-After` header: how many seconds to wait. Requests that fail count too, and so do repeats
with the same idempotency key. IPv6 addresses are counted per /64 network, because one customer usually gets a whole
one. A request must also arrive within 10 seconds, its headers within 5.

At 4 GB, reading, switching a URL off and sending webhooks go on. Every attempt to send one adds a row, so at 4.5 GB
the webhooks wait too, which leaves room for the rest. They go on by themselves within about a minute of there being
room again: none are lost, but they arrive late. The server can't make that room itself, so the `503` has no
`Retry-After`.

What the limits don't do:

- They don't stop someone with many IP addresses: each address has its own limits, and can sign up more merchants.
- So someone determined can fill the database, and then nobody can `POST` until its owner makes room.
- They don't check who owns a URL. Someone can register a site that isn't theirs, and we send it webhooks: one at a
  time for each URL, but many merchants can register the same site.
- The counts are kept in memory, so a restart starts them all again, and a second server would count for itself.
- `GET /healthz` has none, although it asks the database each time.

`DEV_MODE=true` switches every `429` off, but not the `413` and the `503`.

### Try it

These steps work on the server from [Running locally](#running-locally), which is in dev mode. Without `DEV_MODE=true`,
they work up to the webhook receiver: its `http` URL on your own machine is then refused with a `400`.

Sign up to get an API key. The key is shown only this once, because only its hash is stored. If you
lose it, sign up again.

```sh
curl -s -X POST localhost:8080/merchants -d '{"name": "Alice"}'
# {"id":1,"name":"Alice","created_at":"...","api_key":"eq_test_..."}

KEY=eq_test_...  # the api_key from the answer

curl -s -X POST localhost:8080/accounts \
  -H "Authorization: Bearer $KEY" -d '{"name": "Savings"}'
# {"id":2,"name":"Savings","balance":0,"is_funding":false,"merchant_id":1}

curl -s localhost:8080/accounts -H "Authorization: Bearer $KEY"
# {"data":[{"id":2,"name":"Savings","balance":0,"is_funding":false,"merchant_id":1}]}
```

A new account holds nothing, so deposit some money first. Use the account `id` from the answer above:

```sh
curl -s -X POST localhost:8080/test/deposits \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: deposit-1" \
  -d '{"account_id": 2, "amount": 1000}'
# {"id":1,"from_account_id":1,"to_account_id":2,"amount":1000,"type":"deposit","created_at":"..."}
```

Open a second account and move some of the money into it:

```sh
curl -s -X POST localhost:8080/accounts \
  -H "Authorization: Bearer $KEY" -d '{"name": "Spending"}'
# {"id":3,"name":"Spending","balance":0,"is_funding":false,"merchant_id":1}

curl -s -X POST localhost:8080/transfers \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: transfer-1" \
  -d '{"from_account_id": 2, "to_account_id": 3, "amount": 300}'
# {"id":2,"from_account_id":2,"to_account_id":3,"amount":300,"type":"transfer","created_at":"..."}
```

Then take some out:

```sh
curl -s -X POST localhost:8080/test/withdrawals \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: withdrawal-1" \
  -d '{"account_id": 3, "amount": 100}'
# {"id":3,"from_account_id":3,"to_account_id":1,"amount":100,"type":"withdrawal","created_at":"..."}

curl -s localhost:8080/accounts -H "Authorization: Bearer $KEY"
# {"data":[{"id":2,"name":"Savings","balance":700,"is_funding":false,"merchant_id":1},{"id":3,"name":"Spending","balance":200,"is_funding":false,"merchant_id":1}]}
```

Read the history of Savings, here one entry to a page:

```sh
curl -s "localhost:8080/accounts/2/entries?limit=1" -H "Authorization: Bearer $KEY"
# {"data":[{"id":3,"transfer_id":2,"type":"transfer","amount":-300,"other_account_id":3,"created_at":"..."}],"has_more":true}

curl -s "localhost:8080/accounts/2/entries?limit=1&before=3" -H "Authorization: Bearer $KEY"
# {"data":[{"id":2,"transfer_id":1,"type":"deposit","amount":1000,"other_account_id":1,"created_at":"..."}],"has_more":false}
```

And look at one transfer with both of its entries:

```sh
curl -s localhost:8080/transfers/2 -H "Authorization: Bearer $KEY"
# {"id":2,"from_account_id":2,"to_account_id":3,"amount":300,"type":"transfer","created_at":"...","entries":[{"account_id":2,"amount":-300},{"account_id":3,"amount":300}]}
```

To see a webhook arrive, start a small receiver in a second terminal. It prints every message and answers `204`:

```sh
python3 -c '
from http.server import BaseHTTPRequestHandler, HTTPServer
class Receiver(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        print(self.headers["Equilio-Signature"], body, sep="\n", flush=True)
        self.send_response(204)
        self.end_headers()
HTTPServer(("127.0.0.1", 9000), Receiver).serve_forever()'
```

Back in the first terminal, register its URL and make a deposit. The `http` URL is accepted only because of
`DEV_MODE=true`:

```sh
curl -s -X POST localhost:8080/webhook-endpoints \
  -H "Authorization: Bearer $KEY" -d '{"url": "http://127.0.0.1:9000/webhooks"}'
# {"id":1,"url":"http://127.0.0.1:9000/webhooks","secret":"whsec_...","created_at":"..."}

curl -s -X POST localhost:8080/test/deposits \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: deposit-2" \
  -d '{"account_id": 2, "amount": 500}'
# {"id":4,"from_account_id":1,"to_account_id":2,"amount":500,"type":"deposit","created_at":"..."}
```

Within about two seconds the receiver prints:

```
t=...,v1=...
{"id":4,"type":"deposit.created","data":{"id":4,"type":"deposit","amount":500,"created_at":"...","to_account_id":2,"from_account_id":1}}
```

Switch the URL off, and the next deposit is no longer announced:

```sh
curl -s -X DELETE localhost:8080/webhook-endpoints/1 \
  -H "Authorization: Bearer $KEY" -w "%{http_code}\n"
# 204

curl -s localhost:8080/webhook-endpoints -H "Authorization: Bearer $KEY"
# {"data":[]}
```

Now see what happens to a merchant that is down. Stop the receiver with Ctrl+C, so that nothing listens on its
port, and register the URL again. Then make a deposit:

```sh
curl -s -X POST localhost:8080/webhook-endpoints \
  -H "Authorization: Bearer $KEY" -d '{"url": "http://127.0.0.1:9000/webhooks"}'
# {"id":2,"url":"http://127.0.0.1:9000/webhooks","secret":"whsec_...","created_at":"..."}

curl -s -X POST localhost:8080/test/deposits \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: deposit-3" \
  -d '{"account_id": 2, "amount": 200}'
# {"id":5,"from_account_id":1,"to_account_id":2,"amount":200,"type":"deposit","created_at":"..."}
```

About two seconds later, the newest delivery has failed once and waits for its next attempt:

```sh
curl -s "localhost:8080/deliveries?limit=1" -H "Authorization: Bearer $KEY"
# {"data":[{"id":2,"event_id":5,"event_type":"deposit.created","webhook_endpoint_id":2,"url":"http://127.0.0.1:9000/webhooks","status":"pending","attempts":1,"next_attempt_at":"...","created_at":"..."}],"has_more":true}
```

Start the receiver again in the second terminal, and resend the delivery instead of waiting:

```sh
curl -s -X POST localhost:8080/deliveries/2/resend -H "Authorization: Bearer $KEY"
# {"id":2,"event_id":5,"event_type":"deposit.created","webhook_endpoint_id":2,"url":"http://127.0.0.1:9000/webhooks","status":"pending","attempts":1,"next_attempt_at":"...","created_at":"..."}
```

Within about a second the receiver prints the message, and the delivery shows both attempts:

```sh
curl -s localhost:8080/deliveries/2 -H "Authorization: Bearer $KEY"
# {"id":2,"event_id":5,"event_type":"deposit.created","webhook_endpoint_id":2,"url":"http://127.0.0.1:9000/webhooks","status":"delivered","attempts":2,"next_attempt_at":null,"created_at":"...","event":{"id":5,"type":"deposit.created","data":{"id":5,"type":"deposit","amount":200,"created_at":"...","to_account_id":2,"from_account_id":1}},"attempt_history":[{"attempt":1,"finished_at":"...","http_status":null,"error":"connection failed"},{"attempt":2,"finished_at":"...","http_status":204,"error":null}]}
```

The server also retries by itself, the first time after 10 to 15 seconds. So you may see more attempts than
here, or a `409` because the webhook has already arrived.

Run any of the `POST` requests that moved money again with the same key: you get the same answer, and
no more money moves.

The IDs above are those of a new database. Account 1 is the internal funding account, which stands for the
outside world: a deposit is a transfer from it and a withdrawal is a transfer to it, so the ledger always
adds up to zero. It belongs to no merchant, and `POST /transfers` refuses to send money to it.

## Webhooks

```
movement ──> events ──> relay ──> deliveries ──> workers ──> merchant's server
 (one transaction)     (who to tell)             (send, retry)
```

Every movement of money is announced to the merchants whose accounts it touches, once for each URL they
have. The event's `type` is `transfer.created`, `deposit.created` or `withdrawal.created`:

```http
POST /webhooks
Content-Type: application/json
Equilio-Signature: t=1798502400,v1=5f8a...

{"id": 981, "type": "transfer.created", "data": {"id": 42, "type": "transfer", "amount": 500, "created_at": "...", "to_account_id": 3, "from_account_id": 2}}
```

To receive them safely, a merchant should:

1. Compute the HMAC-SHA256 of `<t>.<raw body>` with the URL's secret, and compare its hex form with `v1`.
   If they differ, refuse the message.
2. Refuse messages whose `t` is more than 5 minutes old, so that a captured one can't be replayed.
3. Save the event unless its `id` has been seen before.
4. Answer with any `2xx`, also for a repeat. Any other answer, a redirect, or no answer within 10 seconds
   counts as a failure and is retried. So does an answer with more than 16 KB of headers. The body isn't used.

Webhooks are sent over HTTP/1.1, so a server that speaks only HTTP/2 can't receive them.

Events can arrive out of order. After the last attempt a delivery is marked `failed` and kept, and the merchant
can [resend](#resending) it.

### Registering a URL

Register a URL with `POST /webhook-endpoints`. The answer has the `secret` that its webhooks are signed with.
It is shown only this once. If you lose it, switch the URL off and register it again, which gives a new secret.

A merchant can have up to 3 active URLs. A URL must:

- start with `https://` and use port 443
- be at most 2,048 bytes of ASCII, without spaces (write `%20`)
- have no username or password in it
- not be a private IP address

A hostname that points to a private address is accepted here, because where a name points can change. It is
checked each time a webhook is sent: a private address is never connected to, and the delivery counts as failed
and is retried.

Switching a URL off with `DELETE /webhook-endpoints/{id}` cancels everything it hasn't received yet. A message
that is being sent at that moment may still arrive. Registering the URL again doesn't bring back what was canceled.

### Deliveries

A delivery is one event on its way to one URL. `GET /deliveries` lists those to your URLs, also the ones you
switched off. Each has:

| Field | |
| --- | --- |
| `id` | The delivery's own ID |
| `event_id`, `event_type` | The event. Its ID is the `id` in the message your server gets |
| `webhook_endpoint_id`, `url` | Where it goes |
| `status` | `pending`: waiting to be sent, `processing`: being sent, `delivered`, `failed`: given up after the last attempt, `canceled`: its URL was switched off first |
| `attempts` | How many times sending was started |
| `next_attempt_at` | When it is due, or `null` if it isn't `pending` |
| `created_at` | |

The list is paged with `limit` and `before`, like an account's history, where `before` takes a delivery `id`.
`?status=failed` shows only the failed ones, and the other statuses work the same way.

`GET /deliveries/{id}` adds the `event`, as your server receives it, and the `attempt_history`, first attempt
first. An attempt has its number (`attempt`), `finished_at`, the `http_status` your server answered with (`null`
if there was no answer, or none that could be read) and an `error`, which is `null` if it succeeded:

| `error` | |
| --- | --- |
| `timeout` | No answer within 10 seconds |
| `connection failed` | Your server couldn't be reached, closed the connection without an answer, or sent one we couldn't read, such as one with more than 16 KB of headers |
| `address not allowed` | The hostname points to a private address |
| `bad status` | The answer was not a `2xx` |

These are fixed texts, because the real error can name an address on the network the server runs in. What your
server wrote in its answer isn't kept.

If a number is missing from the history, the result of that attempt was never saved: the server was stopped or
crashed, the database failed, or the URL was switched off during the send. So nothing is shown for it.

### Resending

`POST /deliveries/{id}/resend` makes a delivery due now, for example when your server works again and you don't
want to wait for the next attempt. What it does depends on the status:

| Status | Result |
| --- | --- |
| `failed` | `202`: it gets one more try. If that fails too, it is `failed` again, and you can resend it again |
| `pending` | `202`: it is due now instead of at `next_attempt_at`. If it fails, the normal waits between attempts continue, unless it was the last of the 23 attempts: a resend uses one up |
| `processing` | `409`: it is being sent right now. If the server was stopped, crashed or couldn't save the result, this lasts about 30 seconds, and then the server sends it again by itself |
| `delivered` | `409`: your server has accepted it |
| `canceled`, or any other if the URL is switched off | `409` |

`attempts` isn't reset, so the history keeps counting. Resending several times before it is sent still sends it
once. The message has the same event `id` as before, so a merchant that did save it the first time can ignore it.

### Known limits for now

- Slow URLs share 3 workers. With 3 or more that don't answer, each slow URL gets one webhook per round, and a round
  can take 10 seconds or more.
- A URL that stops answering counts as slow only after it has held a worker once, for up to 10 seconds. 10 that stop
  together hold all 10 workers that long. Once 10 minutes pass without a slow send, a URL no longer counts as slow, and
  can hold any worker once more.
- So someone who keeps registering new URLs that never answer can hold up the webhooks to other new URLs. Someone with
  enough URLs older than 10 minutes can hold up the webhooks to every URL. The limits slow this down but don't prevent
  it. Calculated, not tested: about 60 merchants are enough for the first all day, and several hundred URLs for the second.
- Signing secrets are stored in plain text, because signing needs the secret itself. Someone who can read
  the database could forge webhooks, but not move money.

## Project layout

```
equilio/
├── .github/workflows/ci.yml     checks that run on every push
├── docker-compose.yml           Postgres 17 for local development and tests
├── docker/initdb/               creates the test database on first start
└── backend/
    ├── main.go                  DB pool; starts the server and everything in the background
    ├── config.go                reads the environment
    ├── server.go                the HTTP server's timeouts, and stopping it cleanly
    │
    │   # API: handles requests
    ├── routes.go                every endpoint
    ├── auth.go                  API key check, account ownership
    ├── limits.go                limits on requests, daily writes and the database's size
    ├── handlers.go              health check; shared request and response helpers, paging
    ├── transfers.go             the transfer, test deposit and test withdrawal endpoints; read a transfer
    ├── merchants.go             sign-up
    ├── accounts.go              create (up to the limit), list and read accounts and their history
    ├── endpoints.go             register, list and switch off webhook URLs
    ├── deliveries.go            list, read and resend deliveries
    ├── idempotency.go           claim a key, replay or save its response
    ├── money.go                 locking, moving money, saving events
    │
    │   # Webhooks: run in the background
    ├── loop.go                  the loops that everything in the background runs in
    ├── relay.go                 turns each event into one delivery per URL
    ├── worker.go                claims, sends and retries deliveries, and records each attempt
    ├── webhookclient.go         the HTTP client for merchants' servers; refuses private addresses
    ├── signature.go             signs each webhook
    │
    ├── reconcile.go             ledger checks, and logging their result
    ├── *_test.go                tests on real Postgres, next to the code they cover
    │
    │   # Database
    ├── migrations/              goose SQL migrations (schema)
    ├── queries/                 hand-written SQL
    ├── sqlc.yaml                turns queries/ into db/
    └── db/                      generated Go code (do not edit; run `sqlc generate`)
```

## Roadmap

- [x] Accounts and transfers, with row locking
- [x] Double-entry, append-only ledger and a reconciler that checks it
- [x] Idempotency keys
- [x] Merchant API keys and account ownership
- [x] Simulated deposits and withdrawals
- [x] Account history, and a transfer with its ledger entries
- [x] Transactional outbox, relay and webhook delivery worker
- [x] Fake merchant receiver with failure knobs, and crash tests
- [x] Webhook URLs that merchants register themselves and that take turns; no webhooks to private addresses
- [x] A history of every webhook attempt, and resending
- [x] Workers kept free for quick and new webhook URLs
- [x] CI on every push
- [x] Limits on requests, daily writes and the database's size; a health check and a clean shutdown
- [x] Chaos run with measured results
- [ ] Dashboard, deploy
- [ ] Dedicated load test, and optimisations based on what it measures
