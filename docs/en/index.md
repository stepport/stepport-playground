<a id="overview"></a>
# StepPort Playground

**First visit?** [Start the service, create a payment and observe a retry](first-payment.md#overview)
in a disposable project with its own ports. The reference examples below
use the default ports.

Try a payment against a Go service and two independent WireMock instances.
Use synthetic data only. Payments live in memory for the life of one server.
You can also [record each creation in PostgreSQL](postgresql.md#overview),
[check the payment ID and key expiry in Redis](redis.md#overview) or
[cache completed reports in Redis](persistence.md#reports).
Run the [standalone checks](persistence.md#baseline) separately.
The service has no dependency on StepPort.

Run the [isolated RabbitMQ profile](rabbitmq-run.md#overview) for
[authorization events](rabbitmq.md#authorization) and
[refund commands](rabbitmq.md#refund), including
[redelivery and rejection](rabbitmq.md#failure).
The [current HTTP checks](rabbitmq.md#baseline) run without a broker.

Run the [isolated S3 checks](s3-run.md#overview) to submit a report over
HTTP and read the [published object](s3.md#object) independently. The
local simulation needs no AWS account. The default stack makes no S3 calls.
See how to [verify the S3 revision](s3-run.md#compatibility) before pinning it.

Try [live progress, exports, binary receipts and uploads](streams.md#overview).
Check [validators, negotiation, pagination and reports](semantics.md#overview).
See [versioned builds and rollback](release.md) for image checks.

<a id="run"></a>
## Run locally

From the repository root, use Docker Compose v2 with `--wait`, curl and
Python 3. The image builds locally. No registry release is required.

```sh
docker compose up --build --wait --wait-timeout 90
curl -fsS http://127.0.0.1:9090/health
```

`GET /health` checks the process and returns `200 {"status":"UP"}` without
authentication. Compose binds only to loopback. The service, customer and
bank use ports 9090, 9091 and 9092. Override them with `PLAYGROUND_PORT`,
`CUSTOMER_PORT` and `BANK_PORT`. The examples use the defaults.

<a id="payment"></a>
## Create and retrieve a payment

Send a positive 64-bit integer in centavos. The only supported currency is
`BRL`. Payment reads and writes require a bearer token and a correlation ID.
Use the sample customer below with the [bundled mappings](../../wiremock).

```sh
base=http://127.0.0.1:9090
auth="Authorization: Bearer ${PLAYGROUND_TOKEN:-local-example}"
trace="X-Correlation-ID: demo-01"
request='{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}'
payment=$(curl -fsS "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' -d "$request")
printf '%s\n' "$payment"
id=$(printf '%s' "$payment" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
curl -fsS "$base/payments/$id" -H "$auth" -H "$trace"
```

Creation returns 201 and a Location header. Lookup returns 200 with the same
record. The service generates a different payment UUID for each creation.

```json
{
  "id": "a5b9c6f0-1dd6-4eb7-98a2-535d6680301d",
  "customerId": "11111111-1111-4111-8111-111111111111",
  "amount": 1250,
  "currency": "BRL",
  "status": "AUTHORIZED"
}
```

For the customer in this example, change the amount to `9999` for a
recorded decline (201, `DECLINED`).
Try a zero amount for `400 {"code":"INVALID_AMOUNT"}`. Neither dependency
receives the invalid request.

```sh
curl -i "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":0,"currency":"BRL"}'
```

<a id="lifecycle"></a>
## Manage payments

Use the shell variables from [creation](#payment). This example changes
and then deletes that payment.

```sh
curl -fsS "$base/payments?status=AUTHORIZED&status=DECLINED" -H "$auth" -H "$trace"
curl -fsS -X PATCH "$base/payments/$id" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' -d '{"description":"Order 714"}'
curl -fsS -X POST "$base/payments/$id/refund" -H "$auth" -H "$trace"
curl -i -X DELETE "$base/payments/$id" -H "$auth" -H "$trace"
```

- `GET /payments` returns an array sorted by ID. Supply one `customerId` UUID
  and repeat `status` to accept any listed decision. Both filters are optional.
- `PATCH /payments/{id}` accepts a JSON object containing only a nonblank
  `description`. It returns the updated record.
- `POST /payments/{id}/refund` changes `AUTHORIZED` to `REFUNDED` once.
  A declined payment cannot be refunded. A refund is local to this test service.
- `DELETE /payments/{id}` returns 204 with an empty body. A later lookup returns 404.

For idempotent creation, add one nonblank `Idempotency-Key` header to
`POST /payments`. The key is shared across customers in one server instance.
Concurrent requests with the same inputs share one attempt. Repeating the
request returns the original 201 body and Location, even after an edit or
deletion. A replay never restores a deleted record. Changing the input
returns 409. A customer lookup failure releases the key. After an attempted
bank call the service retains even an error result, since a timeout can hide
a completed charge. Restarting clears the keys and payments in memory.

<a id="transport"></a>
## Check HTTP behaviour

The following test routes require the same headers as payments and never
contact dependencies. `GET /test/cookies` echoes one nonblank `locale` cookie
via Set-Cookie with `Secure`, `HttpOnly` and `SameSite=Lax`. For local HTTP,
inspect the response header directly. A browser may decline to store the cookie.
`GET /test/redirect` returns 302 to `/health`.
`POST /test/xml` echoes one `application/xml` document up to 64 KiB.
XML directives including DTDs are rejected.

<a id="receipt"></a>
## Measure receipt delivery

The following `GET /test/receipt/{profile}` profiles serve a synthetic receipt
with status 200 and `Content-Type: text/plain; charset=utf-8`.
Use the bearer token and
`X-Correlation-ID` from [creation](#payment). The response echoes the
correlation ID. You can try this route without creating a payment.

| Profile | Body | Bytes | Content-Length | Delivery |
|---|---|---:|---|---|
| `fixed` | `PAID` | 4 | 4 | One write |
| `empty` | Empty | 0 | 0 | Headers only |
| `utf8` | `café` | 5 | 5 | Ends with bytes `c3 a9` |
| `slow-headers` | `PAID` | 4 | 4 | Wait 400 ms before sending headers |
| `slow-body` | `PAID` | 4 | 4 | Flush headers, then wait 400 ms before the first body byte |
| `streamed` | `PAID` | 4 | Absent | Flush `PA`, wait 400 ms, then write `ID` |

Bodies have no trailing newline. Count payload bytes only, excluding HTTP
framing. A flush does not guarantee a separate client read. The delay is a
server timer and client measurements also include scheduling and transport.
An unknown profile or a query string returns 400 with `INVALID_REQUEST`.
The server stops the timer on disconnect. The route has no persistent
state and never calls customer, bank or notification services.

```sh
curl --no-buffer -i "$base/test/receipt/streamed" -H "$auth" -H "$trace"
python3 -B scripts/smoke.py
```

The [Compose smoke test](../../scripts/smoke.py) checks each body and
declared length, observes at least 200 ms of each pause on loopback and
checks all three mock journals before creating payments. It removes its
own stack on exit. [Pin the full tested commit](#isolation) when sharing results.

<a id="interruptions"></a>
## Reproduce interrupted responses

Use the authenticated [receipt route](#receipt) directly over HTTP/1.1.
These five profiles require GET. HEAD returns 405. GET with another HTTP
version returns 505 if it reaches the handler. Bypass buffering proxies
when testing individual reads.

| Profile | What the client observes |
|---|---|
| `disconnect` | The server closes the connection before sending a status or headers. |
| `truncated` | Status 200 declares four bytes. Only `PA` arrives before the connection closes. Reading the full body fails. |
| `stall-headers` | Wait two seconds before status 200 and the complete body. |
| `stall-body` | Receive status 200 and headers, then wait two seconds for the first body byte. |
| `stall-prefix` | Receive status 200, headers and `PA`, then wait two seconds for `ID`. |

The stalled profiles declare four bytes and finish with `PAID` if the
caller stays connected. A disconnect cancels the wait. The two-second
pause also lets a pending receipt finish during the server's five-second
graceful shutdown. Each call is independent.

The first command should print `PA` and then time out. Run the second
command after that error to verify that the next receipt completes.
The [Compose smoke test](../../scripts/smoke.py) checks all five failure
points and the next successful request on a fresh stack.

```sh
curl --http1.1 --no-buffer -i --max-time 1 "$base/test/receipt/stall-prefix" -H "$auth" -H "$trace"
curl --http1.1 -fsS "$base/test/receipt/fixed" -H "$auth" -H "$trace"
```

The [bank cancellation test](../../internal/payments/cancellation_test.go)
uses real loopback connections and cancels a payment after the bank reads
the authorisation request. It checks that the bank sees cancellation.
The caller receives no payment response. On that same instance a replay
with the original key and inputs returns 502 with `INVALID_BANK_RESPONSE`.
The bank may already have charged the customer. The Playground retains this
result without retrying, storing a payment or notifying the customer.
An expired bank deadline instead returns 504 with `BANK_TIMEOUT`.
[Restarting the instance](#isolation) clears the in-memory keys.

<a id="contract"></a>
## HTTP contract

`POST /payments` accepts one JSON object up to 64 KiB. It calls
`GET /customers/{customerId}` first. A 200 body must contain the matching
UUID in `id`. The service then posts the three payment inputs to
`POST /authorizations`. A 200 body must contain a `decision` of
`AUTHORIZED` or `DECLINED`. Both calls and the payment response carry
`X-Correlation-ID`. The bearer token stays with the Playground.
Each attempt has a 500 ms deadline. Set `BANK_TIMEOUT` to a positive Go duration
up to `3s` to leave time for customer calls and the HTTP response. Redirects and charge retries are disabled.
Only a customer 503 triggers a second lookup with the same correlation ID.
Use customer `22222222-2222-4222-8222-222222222222` to exhaust both attempts.

| Status | Error code | Meaning |
|---|---|---|
| 400 | `MISSING_CORRELATION_ID`, `INVALID_REQUEST`, `INVALID_AMOUNT` | Missing correlation, invalid input or nonpositive amount |
| 401 | `UNAUTHORIZED` | Missing or invalid token. Includes a Bearer challenge |
| 404 | `PAYMENT_NOT_FOUND` | Unknown payment ID |
| 409 | `IDEMPOTENCY_CONFLICT`, `NOT_AUTHORIZED`, `ALREADY_REFUNDED` | Reused key with different inputs or invalid refund |
| 415 | `UNSUPPORTED_MEDIA_TYPE` | Expected JSON, XML or multipart form data for the route |
| 422 | `CUSTOMER_NOT_FOUND` | Customer returned 404. No bank call |
| 502 | `INVALID_CUSTOMER_RESPONSE`, `INVALID_BANK_RESPONSE` | Unavailable dependency, unexpected status or invalid body |
| 503 | `CUSTOMER_UNAVAILABLE` | Customer returned 503 twice. No bank call |
| 503 | `PAYMENT_STORAGE_UNAVAILABLE` | Unconfirmed [PostgreSQL](postgresql.md#failures) or [Redis](redis.md#failures) write after the bank call |
| 504 | `CUSTOMER_TIMEOUT`, `BANK_TIMEOUT` | Dependency deadline exceeded |

<a id="exhaustion"></a>
## Repeat a payment after both customer lookups fail

Run `python3 -B scripts/smoke.py` from the repository root. Before the
[successful recovery](#recovery), the [smoke test](../../scripts/smoke.py)
submits the same payment twice for the [unavailable customer](../../wiremock/unavailable.json)
`22222222-2222-4222-8222-222222222222`. Both submissions use 1250 centavos
in BRL and the same fresh idempotency key. Each has its own correlation ID.

| Submission | Payment response | Customer GETs with this correlation ID | Total customer GETs so far |
|---|---|---|---:|
| First | 503 `CUSTOMER_UNAVAILABLE` | 503, 503 | 2 |
| Same key and input | 503 `CUSTOMER_UNAVAILABLE` | 503, 503 | 4 |

The first failure releases the key. Two new lookups distinguish a fresh
attempt from a cached error. The test checks the complete journal before
repeating the payment and verifies that the first pair of event IDs stays
in place. Each call must match the exact customer path with the expected
correlation ID and carry neither `Authorization` nor `Idempotency-Key`.

After each failure and again two seconds after the second, the payment
list and the bank and notification journals must be empty. The test also
rejects any extra or unmatched customer call. Each run removes its own
Compose project. Run it again for fresh journals and keys. Record the
[tested merged commit](#isolation) when sharing results.

<a id="recovery"></a>
## Reproduce customer recovery

Run the [smoke test](../../scripts/smoke.py) from the repository root to
reproduce P10 with Docker Compose and Python, independently of StepPort.

```sh
python3 -B scripts/smoke.py
```

For customer `33333333-3333-4333-8333-333333333333`, the first
`GET /customers/{customerId}` returns 503. The retry returns 200.
The [WireMock scenario](../../wiremock/recovery.json) stays available
for subsequent lookups in that instance. The bank receives exactly one
`POST /authorizations` for 1250 centavos in BRL. Both lookups and the bank
request carry the original correlation ID. Neither `Authorization` nor
`Idempotency-Key` may reach any dependency.

The test repeats the payment with the same key and a new correlation ID.
It expects one stored payment, the original 201 body, unchanged customer
and bank journals and one notification for that payment over a two-second
window. It checks the complete history of each mock in that mock's order,
including the configured and recorded statuses. An extra or unmatched
request fails the test. The missing customer `44444444-4444-4444-8444-444444444444`
has an explicit 404 mapping so an accidental route cannot pass as a lookup.

Each run starts a fresh Compose project with notifications enabled and
removes only that project on exit. Run the same command again for a fresh
503. When sharing results, record the full merged commit SHA that passed
the [isolated build](#isolation) so consumers can pin that revision.

<a id="smoke-status"></a>
## Diagnose a smoke test status mismatch

The [smoke test](../../scripts/smoke.py) names the failed operation and
shows the method, route template and both HTTP statuses. For example,
this failure means the first refund attempt found an existing refund.

```text
Refund payment (POST /payments/{id}/refund) expected HTTP 200, got 409 (ALREADY_REFUNDED)
```

Check which payment the test selected and whether an earlier action
already refunded it. [Repeat on a fresh project](#recovery). Keep actual
IDs, cursors, headers and bodies out of reports. The message includes only
a recognized service error code when available. If the body is unreadable,
invalid or larger than 4 KiB, the status mismatch still identifies the failure.

<a id="notifications"></a>
## Test asynchronous notifications

Delivery is off by default. Stop the original stack with `docker compose down`,
then add the [notification service](../../compose.notifications.yaml) on
loopback port 9093 (override with `NOTIFICATION_PORT`).

```sh
docker compose -f compose.yaml -f compose.notifications.yaml up --build --wait
```

[Create a payment](#payment), then check the journal and stop the stack.

```sh
curl -fsS http://127.0.0.1:9093/__admin/requests
docker compose -f compose.yaml -f compose.notifications.yaml down
```

Each new authorization triggers one background `POST /notifications` with
`X-Correlation-ID` and a JSON body containing only `paymentId`. The mock returns
204. Declines, failed payments and idempotent replays never trigger delivery.
The payment response does not wait for delivery. A failed or timed out
notification (500 ms) leaves the payment unchanged. Delivery is never retried.
On shutdown the server cancels outstanding notifications and waits for the
workers to stop.

<a id="external"></a>
## Run the binary outside Docker

Use Go 1.26 and two compatible HTTP services. To reuse the bundled mocks,
stop the previous stack with `docker compose down`, then run
`docker compose up --wait customer bank`. Optional settings include
`LISTEN_ADDR`, `BANK_TIMEOUT` and `NOTIFICATION_URL` (notification base URL).
To test storage, choose one profile among [PostgreSQL](postgresql.md#configuration),
[Redis payment replay](redis.md#configuration) and [Redis reports](persistence.md#report-settings).
Keep the service on a trusted test network.

```sh
export CUSTOMER_URL=http://127.0.0.1:9091
export BANK_URL=http://127.0.0.1:9092
export PLAYGROUND_TOKEN=local-example
export LISTEN_ADDR=127.0.0.1:9090
go run ./cmd/playground
```

<a id="isolation"></a>
## Isolate tests and pin a revision

Each handler owns a fresh store. Start a separate process or Compose project
per suite. Stop only your own stack with `docker compose down`. This discards
its payments and mock history. Run `python3 scripts/smoke.py` for an isolated
build with dynamic ports, independent call counts and automatic cleanup.

For a reproducible build from a clone, set `PLAYGROUND_REV` to the full
commit chosen by the consumer. Use a free worktree path.

```sh
git worktree add --detach ../playground-pinned "${PLAYGROUND_REV:?Set a full commit SHA}"
(cd ../playground-pinned && python3 scripts/smoke.py)
git worktree remove ../playground-pinned
```

See [contribution checks](../../CONTRIBUTING.md). Service tests belong here.
Browse the [framework scenarios](https://github.com/stepport/stepport-go/tree/main/acceptance/features)
in StepPort Go. For standalone checks, use the [bundled mocks](first-payment.md#recovery)
and enable [notifications](#notifications) when testing delivery.
