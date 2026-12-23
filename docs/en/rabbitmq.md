<a id="overview"></a>
# Test payment events and refunds with RabbitMQ

The [isolated AMQP 0-9-1 profile](rabbitmq-run.md#overview) publishes
an event when the service records a new authorization. Replaying its
idempotency key preserves the HTTP result without publishing again.
The [versioned examples](../../contracts/rabbitmq-examples.json) cover
authorizations, [refund commands](#refund), [rejections and redelivery](#failure).
HTTP refunds also work with the messaging profile disabled.

<a id="baseline"></a>
## Verify HTTP behavior and review the examples offline

From the repository root, use Go 1.26, Python 3.12 and Docker Compose v2
with `--wait`. The smoke test builds locally and removes its own project.

```sh
go test -count=1 ./internal/payments
python3 -B scripts/smoke.py
python3 -B -m unittest discover -s scripts -p 'test_rabbitmq_examples.py'
```

The [replay tests](../../internal/payments/idempotency_test.go) check that
identical requests with the same key share one creation on one instance.
The [smoke test](../../scripts/smoke.py) checks unchanged customer and bank
journals on replay. For an authorized payment, the first
`POST /payments/{id}/refund` returns 200 and `REFUNDED`. A second returns
409 `ALREADY_REFUNDED`. Try the [HTTP lifecycle](index.md#lifecycle) by hand.

The [offline tests](../../scripts/test_rabbitmq_examples.py) check a normalized
JSON view of the messages. `creation` shows only the relevant HTTP
fields in `requestHeaders`, `requestBody` and `responseBody`. Do not send it
as a POST body. Use the [complete payment request](index.md#payment).
For AMQP, map `properties` to the client's native properties and `headers`
to typed values. Encode only `body` as JSON.
The `rejected` example retains selected fields from the broker's `x-death`
history. Replace the sample IDs with this run's IDs.

<a id="profile"></a>
## Prepare an isolated run

Keep the default, notification and storage profiles broker-free. Run
the [independent checks](../../scripts/rabbitmq.py) with Docker from the
repository root. The script creates separate virtual hosts with direct
exchanges and verifies routing with an ordinary AMQP client.

```sh
python3 -B scripts/rabbitmq.py
```

The overlay sets `PLAYGROUND_RABBITMQ_URL` with the `amqp` scheme, host,
port, user `app`, a 64-character lowercase hex password and vhost
`run-<32 lowercase hex characters>`. Leave it unset to disable publishing.
The service rejects malformed settings and combinations with Redis or
PostgreSQL at startup. Keep this cleartext transport on the isolated
local network and keep the URL out of logs.

| Exchange | Routing key | Destination |
|---|---|---|
| `payment.events` | `payment.authorized.v1` | Independent subscriber on `payment.reference` and a separate observer queue |
| `payment.commands` | `payment.refund.v1` | Service queue `payment.refunds` |
| `payment.commands` | `stock.reserve.v1` | Independent routing probe on `payment.command.reference` |
| `payment.dead` | `payment.refund.rejected.v1` | Dead-letter queue `payment.refunds.dead` |

The provisioner owns the topology, including dead-letter routing from
`payment.refunds` to `payment.dead` with the rejection key. Give each role
distinct, temporary credentials scoped to this run. The service publishes
events. Its [worker](../../internal/payments/refund_worker.go) has exclusive
access to consume the refund queue. The test publisher can send commands
only. Observers read their own server-named exclusive queues. Never bind
an observer to the command exchange or compete for application deliveries.

Check the bindings and wait for consumer registration before sending any
request. HTTP health alone cannot establish subscriber readiness. For
each automated check, start a fresh observation at registration and count all deliveries
in **[0, 2000 ms)** on a monotonic clock, including those before the HTTP
reply. Complete the actions within that interval. A missing readiness signal,
an overrun, a disconnected observer or a full buffer invalidates the check.
Wait through the full interval to prove a count, including zero.

<a id="authorization"></a>
## Verify an authorization event

Use the [sample customer](index.md#payment) and a fresh `Idempotency-Key`
per case. Compare the two WireMock journals and each subscriber's deliveries
separately. Each row gives totals for a clean run.

| `POST /payments` in BRL cents | HTTP | Customer / bank calls | Authorization events per subscriber |
|---|---|---|---|
| 1250 | 201 `AUTHORIZED` | 1 / 1 | 1 |
| 9999 | 201 `DECLINED` | 1 / 1 | 0 |
| 0 | 400 `INVALID_AMOUNT` | 0 / 0 | 0 |
| 1250 twice, same key, different traces | Two identical 201 bodies and `Location` values | 1 / 1 | 1 |
| 1250 then 9999, same key | 201 then 409 `IDEMPOTENCY_CONFLICT` | 1 / 1 | 1 |
| Two concurrent 1250 requests, same key | Two 201 responses for one ID | 1 / 1 | 1 |

Compare the `authorization` example with the actual exchange and routing
key. Check a fresh `messageId`, `contentType` of `application/json`, `type`
equal to the original routing key and the application header
`schemaVersion` as the integer 1 (`int32`). In the JSON, match `paymentId`
to the returned `id`, `amount` and `currency` to the request and `status` to
`AUTHORIZED`. Omit tokens, raw idempotency keys and customer details.

Each HTTP response echoes its own `X-Correlation-ID`. The event's
`correlationId` must match the request that reached the bank, such as
`auth-01`. For concurrent requests, identify the winner in the bank journal.
Count before checking fields so a duplicate with a changed trace or message
ID still fails the test.

<a id="outcomes"></a>
## Interpret a publish outcome

Once the service calls the bank it retains the result for that key,
including errors. After recording an authorization it attempts one
synchronous, mandatory publish before replying. The
[publisher](../../internal/payments/rabbitmq.go) owns one connection
and channel per attempt. A single 500 ms budget covers setup, publication,
confirmation and shutdown, even if the HTTP caller disconnects. There is
no retry or background publisher. A failed attempt still leaves the
recorded payment and its 201 response intact.

Match the response ID to the service log entry
`rabbitmq authorization payment_id=<id> outcome=<outcome>`.
The log omits the trace, credentials, idempotency key and body.

| Outcome | Evidence |
|---|---|
| `confirmed` | The broker acknowledged the publish without a return. Check the subscriber separately. |
| `unroutable` | The broker returned the message, even if it also acknowledged it. |
| `rejected` | The broker sent a negative acknowledgement. |
| `unknown` | A write or confirmation was uncertain. A copy might already exist. |
| `failed` | Preparation or setup failed before sending, including a trace over 255 bytes. |

The smoke test starts a fresh fixture without any matching binding. It
expects a [mandatory return](https://www.rabbitmq.com/docs/confirms)
and zero routed copies. An observer bound to that route would invalidate
the check. Replay the key and expect one lookup, one bank call and one
publish attempt in total. Restarting loses in-memory state.

<a id="refund"></a>
## Verify a refund command

1. Start a [temporary stack](rabbitmq-run.md#manual) with both
   `PLAYGROUND_RABBITMQ_URL` and `PLAYGROUND_RABBITMQ_TEST_TOKEN`. The URL
   alone enables only authorization publishing. With the token, wait for
   `GET /health` to return 200 after consumer registration.
2. Create an authorized payment. Use its ID in the `refund` example.
   Send once as `command` with a fresh `messageId`, a trace such as
   `refund-01` in `correlationId`, type `payment.refund.v1`, content type
   `application/json` and `schemaVersion` equal to int32 1. Use lowercase,
   hyphenated UUIDs for both IDs. The trace must be nonblank UTF-8 with
   no control characters and at most 255 bytes. The body must contain
   exactly one `paymentId` field and fit in 64 KiB. Record the mandatory
   publish and confirm outcome. Never resend on timeout.
3. Within two seconds, check `GET /payments/{id}` for 200, the original ID
   and `REFUNDED`. Check the [attempt record](#evidence) for one effect and
   compare both complete mock journals for zero additional calls. Only
   repeat reads. A subsequent HTTP refund must return 409 `ALREADY_REFUNDED`.

The [worker](../../internal/payments/refund_worker.go) uses a classic queue,
one exclusive consumer, manual acknowledgements and prefetch one. Each
delivery gets a decision under the [payment lock](../../internal/payments/store.go).
The transition, deduplication result and evidence are recorded together
before acknowledgement. There is no refund result publication. An uncertain
authorization publication leaves this decision unchanged.

The key is the command UUID. For a valid version and type, the target
payment defines its content. A trace change alone has no business effect.
All records expire together when the handler stops. There is no time-based
eviction, persistence across restarts or exactly-once delivery guarantee.

<a id="evidence"></a>
## Read attempts and effects

Use a separate, fresh test token of 64 lowercase hex characters as a
Bearer credential and send `X-Correlation-ID` on both test routes. Never
use the payment credential. These routes are absent without the worker.
Use lowercase UUIDs and omit query strings.

| Request | Expected response |
|---|---|
| `GET /test/rabbitmq/commands/{id}` | 404 `COMMAND_NOT_FOUND` before processing. Then 200 with `commandId`, `effects` and ordered `attempts`. Compare the [redelivery example](../../contracts/rabbitmq-examples.json). |
| `POST /test/rabbitmq/commands/{id}/fault` | Arm one new ID before sending. Use JSON `{"fault":"redeliver"}` or `{"fault":"exhaust"}`. Expect 204 once and 409 `COMMAND_EXISTS` on reuse. |

Each attempt reports its sequence, worker delivery flag, result and validated
payment ID. The record omits raw messages and traces. An invalid command
UUID leaves no record. The first 1,024 IDs, including fault reservations,
keep their slots. At capacity, new commands are rejected and requests for
new IDs return 503 `COMMAND_LIMIT`. More than 16 attempts for one ID make
its evidence incomplete. GET returns 503 `EVIDENCE_OVERFLOW`. Discard the
stack in either case.

<a id="failure"></a>
## Distinguish redelivery from rejection

Compare the [independent checks](rabbitmq-run.md#commands) with the
following cases. Use fresh IDs except where replay or conflict requires
reuse. A confirmation only establishes a broker outcome.

| Case | Worker results in order | Applied transitions for that ID | Dead letters from this action |
|---|---|---|---|
| Two identical explicit sends | `APPLIED`, `DUPLICATE`, both flags false | 1 | 0 |
| Same ID after success, changed target | `ID_CONFLICT` follows previous attempts | 1 retained, no change to new target | 1 |
| New ID for refunded, declined or missing payment | `ALREADY_REFUNDED`, `NOT_AUTHORIZED` or `PAYMENT_NOT_FOUND` | 0 | 1 |
| Unsupported version or malformed body | `INVALID_COMMAND`, no payment ID in evidence | 0 | 1 |
| One send with `redeliver` | `APPLIED`, `DUPLICATE`, second flag true | 1 | 0 |
| One send with `exhaust` | `RETRY`, `EXHAUSTED`, second flag true | 0 | 1 |

The first fault closes the channel after the effect and before acknowledgement.
The worker opens a replacement on the same connection. The second fault
simulates a transient error before processing and permits one requeue.
All terminal failures use reject without requeue. Repeated failed commands
retain their rejection. Check the worker's flag alongside the send count and
attempt sequence. An observer's flag describes only its own delivery.

For each rejection, use the dedicated reader of `payment.refunds.dead`.
Check the original identity and body against the rejection route. Find
the `x-death` entry for `payment.refunds` and `rejected`, count 1. Verify
the original exchange and routing key there. This counts dead-lettering,
even after two attempts. A copy on a separate binding cannot establish final
queue receipt. Classic queue dead-lettering can lose a message if the
exchange, binding or destination is unavailable. Missing receipt fails
the check. There is no fallback publication.
