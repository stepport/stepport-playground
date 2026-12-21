<a id="overview"></a>
# Review the RabbitMQ payment contract

Can a replay produce a second event? Can two deliveries refund a payment
twice? The [HTTP checks](#baseline) run today. The AMQP 0-9-1 profile and
[versioned examples](../../contracts/rabbitmq-examples.json) below are a
proposal. The service does not yet publish or consume these messages.

<a id="baseline"></a>
## Verify HTTP behavior and review the examples offline

From the repository root, use Go 1.26, Python 3.12 and Docker Compose v2
with `--wait`. The smoke test builds locally and removes its own project.

```sh
go test -count=1 -run '^Test(Idempotency|ConcurrentIdempotency|IdempotencyFailureBoundary|PaymentLifecycle)$' ./internal/payments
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
JSON view of the proposed messages. `creation` shows only the relevant HTTP
fields in `requestHeaders`, `requestBody` and `responseBody`. Do not send it
as a POST body. Use the [complete payment request](index.md#payment).
For AMQP, map `properties` to the client's native properties and `headers`
to typed values. Encode only `body` as JSON.
The `rejected` example retains selected fields from the broker's `x-death`
history. Replace the sample IDs with this run's IDs.

<a id="profile"></a>
## Prepare an isolated run

Keep the default, notification and storage profiles broker-free. For the
proposed profile, provision a disposable virtual host per run with direct
exchanges and these bindings. Use an ordinary AMQP client for the checks.

| Exchange | Routing key | Destination |
|---|---|---|
| `payment.events` | `payment.authorized.v1` | Independent reference subscriber and a separate observer queue |
| `payment.commands` | `payment.refund.v1` | Service queue `payment.refunds` |
| `payment.dead` | `payment.refund.rejected.v1` | Dead-letter queue `payment.refunds.dead` |

The provisioner owns the topology, including dead-letter routing from
`payment.refunds` to `payment.dead` with the rejection key. Give each role
distinct, temporary credentials scoped to this run. The service publishes
events and consumes refund commands. The test publisher can send commands
only. Observers read their own server-named exclusive queues. Never bind
an observer to the command exchange or compete for application deliveries.

Check the bindings and wait for consumer registration before sending any
request. HTTP health alone cannot establish readiness. For each automated
case, start a fresh observation at registration and count all deliveries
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

Once the service calls the bank it retains the outcome for that key,
including errors. Only a newly recorded authorization triggers one bounded
publish attempt. Keep the recorded 201 even if publication fails. Record
the outcome separately in a scoped test log. Set `mandatory` and check for
a return even when the broker confirms the publish. To test an unroutable
event, remove all matching bindings in a fresh fixture. Expect a return
and zero routed copies. For a lost confirmation the outcome is unknown
and a copy may already exist. Replay
the key and expect one lookup, one bank call and one publish attempt in
total. Restarting loses in-memory state.

<a id="refund"></a>
## Verify a refund command

1. Create an authorized payment. Use its ID in the `refund` example.
   Send once with a new command ID in `messageId`, a trace such as
   `refund-01` in `correlationId` and the same property and header rules
   as above. Record the publish outcome. Never resend on timeout.
2. Poll only `GET /payments/{id}` within the deadline. Expect 200,
   the original ID and `REFUNDED`. Verify one applied transition in the
   service's test log and no additional customer or bank calls. A subsequent
   HTTP refund must return 409 `ALREADY_REFUNDED`.
3. Test an explicit repeat separately. The worker records the command ID,
   type, schema version, target payment and result atomically with the
   transition before manually acknowledging
   the delivery. It acknowledges identical repeats without reapplying the
   effect. Retain entries for this instance's lifetime. Bound the store
   and reject new work at capacity without evicting active IDs.

<a id="failure"></a>
## Distinguish redelivery from rejection

Use fresh cases and a test-only log of command IDs, attempt numbers,
redelivery flags and applied transitions. A publisher confirmation alone
cannot prove processing. Count actual worker attempts independently.

- **Redelivery.** Close the consumer channel once after applying the refund
  and before acknowledgement. Resume the consumer. Require one send, two
  attempts with the same ID, the second flagged `redelivered`, one effect
  and no dead letter.
- **Rejection.** Send `unsupported` to `payment.commands` with schema
  version 2 and compare the resulting dead letter with `rejected`. Also
  try a reused ID with changed content and a fresh ID for an already
  refunded or declined payment. Reject each without requeue or additional
  effect.
- **Exhaustion.** Force a transient failure before applying the effect.
  Allow one requeue. If the second attempt fails, reject without requeue.
  Verify zero effects and successful processing of a fresh valid command.

For each terminal rejection, inspect the actual `payment.refunds.dead`
queue with the fixture's dedicated reader. Expect one message on the
rejection route with the original command identity and body. Find the
`x-death` entry for queue `payment.refunds`, reason `rejected` and count 1.
Verify the original exchange and routing key in that entry. This counts
dead-lettering, even after two attempts. A copy on a separate
binding cannot prove the message reached that queue.

Limit test logs and fault controls to this run, disable them by default
and keep credentials and raw bodies out of diagnostics. On timeout,
failure or shutdown, stop workers, close channels and connections within
a deadline and remove only this project's resources, including after
partial setup.
