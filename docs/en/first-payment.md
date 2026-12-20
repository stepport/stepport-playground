<a id="overview"></a>
# Follow a payment through a customer lookup retry

Create two synthetic payments. On the second, watch the Playground retry a
customer lookup while sending just one authorization to the bank. You need
Docker Compose with `--wait`, curl and Python 3.12. Run the blocks in order
from the repository root in one POSIX shell with `awk` and `tr`.
[Clean up](#cleanup) before repeating the exercise, even if a step fails.

<a id="health"></a>
## 1. Start a fresh service

Give this run its own Compose project and let Docker choose free loopback
ports. The `stack` function keeps these settings local to each command.

```sh
project="payments-$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
stack() {
  PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 PLAYGROUND_TOKEN=local-example \
    docker compose -p "$project" -f compose.yaml "$@"
}
stack up --build --wait --wait-timeout 90
base="http://$(stack port playground 8080)"
curl -fsSi --max-time 5 "$base/health"
```

Expect HTTP 200 and `{"status":"UP"}`. This checks the process. The next
request exercises the customer and bank services.

<a id="payment"></a>
## 2. Create a payment and read it back

With the service running, send 1,250 centavos (BRL 12.50) for the sample
customer. Reuse the `Location` returned by the POST for the GET.

```sh
auth="Authorization: Bearer local-example"
trace="X-Correlation-ID: demo-01"
payment=$(curl -fsSi --max-time 5 "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}')
printf '%s\n' "$payment"
location=$(printf '%s\n' "$payment" | tr -d '\r' | awk 'tolower($1)=="location:" { print $2 }')
curl -fsSi --max-time 5 "$base$location" -H "$auth" -H "$trace"
```

Expect **201** and `Location: /payments/{id}` on creation, then **200**
with the same ID, amount and `AUTHORIZED` status. Each new payment gets
its own ID.

<a id="recovery"></a>
## 3. Observe the retry

Keep the same project and token. Send one payment for the recovery customer
with a new correlation ID. Run this block once per fresh project.

```sh
curl -fsSi --max-time 5 "$base/payments" -H "$auth" -H 'X-Correlation-ID: demo-02' \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"33333333-3333-4333-8333-333333333333","amount":1250,"currency":"BRL"}'
```

The caller sees **201** and `AUTHORIZED`. To see the retry, read each
WireMock journal in chronological order, keeping only this correlation ID.

```sh
for service in customer bank
do
  curl -fsS --max-time 5 "http://$(stack port "$service" 8080)/__admin/requests" |
    python3 -c '
import json, sys
for event in reversed(json.load(sys.stdin)["requests"]):
    request = event["request"]
    headers = {k.lower(): v for k, v in request["headers"].items()}
    if headers.get("x-correlation-id") == "demo-02":
        print(request["method"], request["url"], event["response"]["status"])'
done
```

```text
GET /customers/33333333-3333-4333-8333-333333333333 503
GET /customers/33333333-3333-4333-8333-333333333333 200
POST /authorizations 200
```

The Playground retries the customer lookup once on 503. The bank receives
one authorization request after the lookup succeeds.

The [bundled mappings](../../wiremock) supply the responses. The
[recovery mapping](../../wiremock/recovery.json) keeps the customer service
available after the first 503. Changing the correlation ID alone cannot
restore that first failure.
An external test suite can configure its own mocks and inspect their
requests. Use separate instances so the bundled responses and call history
cannot interfere with those expectations.

<a id="cleanup"></a>
## 4. Clean up and repeat

In the same shell, remove only this project's containers, network and
locally built service image.

```sh
stack down --rmi local
```

[Start again](#health) to get empty payment and mock histories. Check that
the second run also shows 503 → 200 and one authorization for `demo-02`.
The [standalone smoke test](../../scripts/smoke.py) also verifies
[replay and notification delivery](index.md#recovery) in its own disposable
project.

<a id="next"></a>
## Choose the next task

- Enable the [notification overlay](index.md#notifications) to observe
  background delivery. The default stack leaves it off.
- Try one optional storage profile at a time. [PostgreSQL](postgresql.md#overview)
  records creations and [Redis](redis.md#overview) records replay keys.
- Explore [receipt delivery](index.md#receipt), [streams and files](streams.md#overview),
  [pages](semantics.md#pages) or [report polling](semantics.md#reports).
  Follow each guide's setup to use its ports and shell variables.
