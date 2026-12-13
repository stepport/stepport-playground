<a id="overview"></a>
# StepPort Playground

Try a payment against a Go service and two independent WireMock instances.
Use synthetic data only. Payments live in memory for the life of one server.
The service has no dependency on StepPort.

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
`BRL`. Both payment routes require a bearer token and a correlation ID.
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

Change the amount to `9999` for a recorded decline (201, `DECLINED`).
Try a zero amount for `400 {"code":"INVALID_AMOUNT"}`. Neither dependency
receives the invalid request.

```sh
curl -i "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":0,"currency":"BRL"}'
```

<a id="contract"></a>
## HTTP contract

`POST /payments` accepts one JSON object up to 64 KiB. It calls
`GET /customers/{customerId}` first. A 200 body must contain the matching
UUID in `id`. The service then posts the three payment inputs to
`POST /authorizations`. A 200 body must contain a `decision` of
`AUTHORIZED` or `DECLINED`. Both calls and the payment response carry
`X-Correlation-ID`. The bearer token stays with the Playground.
Each dependency has a 500 ms deadline. Redirects and charge retries are disabled.

| Status | Error code | Meaning |
|---|---|---|
| 400 | `MISSING_CORRELATION_ID`, `INVALID_REQUEST`, `INVALID_AMOUNT` | Missing correlation, invalid input or nonpositive amount |
| 401 | `UNAUTHORIZED` | Missing or invalid token. Includes a Bearer challenge |
| 404 | `PAYMENT_NOT_FOUND` | Unknown ID on `GET /payments/{id}` |
| 415 | `UNSUPPORTED_MEDIA_TYPE` | Send `application/json` |
| 422 | `CUSTOMER_NOT_FOUND` | Customer returned 404. No bank call |
| 502 | `INVALID_CUSTOMER_RESPONSE`, `INVALID_BANK_RESPONSE` | Unavailable dependency, unexpected status or invalid body |
| 504 | `CUSTOMER_TIMEOUT`, `BANK_TIMEOUT` | Dependency deadline exceeded |

<a id="external"></a>
## Run the binary outside Docker

Use Go 1.26 and two compatible HTTP services. To reuse the bundled mocks,
stop the previous stack with `docker compose down`, then run
`docker compose up --wait customer bank`. Only `LISTEN_ADDR` is optional.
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
The [framework scenarios](https://github.com/stepport/stepport-go/tree/main/acceptance/features)
live in StepPort Go. The initial scope covers P01–P07 and P16.
