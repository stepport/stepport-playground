<a id="overview"></a>
# Verify the effects of a payment

Run the [current checks](#baseline) to compare HTTP responses with independent
observations in each store. The [report cache](#reports) and [mixed payment
history](#decisions) describe proposed checks for [issue #55](https://github.com/stepport/stepport-playground/issues/55).
The service still keeps reports in memory.

<a id="baseline"></a>
## Run the current checks separately

From the repository root, use Go 1.26, Python 3.12 and Docker Compose v2
with `--wait`. Run one command at a time.

```sh
go test -count=1 -run '^TestRedisConfiguration$' ./cmd/playground
python3 -B scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
```

The [configuration test](../../cmd/playground/main_test.go) checks that
enabling both PostgreSQL and Redis prevents startup. The [smoke test](../../scripts/smoke.py)
uses the default in-memory store. It checks replay and a report with three
payments. Each Python script creates its own Compose project with temporary
ports and removes its resources on exit. Use synthetic data, keep credentials
out of logs and repeat with a fresh project.

Each storage script creates a payment for 1250 centavos in BRL and repeats
the same `POST /payments` on the same instance with the original idempotency key
and a new correlation ID. Expect two 201 responses with identical payment ID,
body and `Location`. Each echoes its own correlation ID. Check the WireMock
journals for one customer lookup and one bank authorization across the pair.
After the remaining cases, each script expects four customer and four bank
calls in total. The PostgreSQL run also expects two notifications.

| Independent check | Evidence after creation and replay |
|---|---|
| [PostgreSQL](../../scripts/postgresql.py) | Read all creations for the test customer as `payment_reader`. Both reads return exactly one row with the original ID, customer UUID, `1250`, `BRL` and `AUTHORIZED`. |
| [Redis](../../scripts/redis_replay.py) | Read the [exact replay key](redis.md#lifecycle) on the primary. Creation, replay and a key conflict all leave the original payment UUID and the same absolute expiry. After forced expiry, replay still returns that payment without recreating the key. |

The scripts check the values internally. To see them, use the standalone
[PostgreSQL](postgresql.md#replay) and [Redis](redis.md#replay) examples.
Record each run's own ID. In Redis, sample server time before the first POST
and again with the read. In Unix milliseconds, the initial `PEXPIRETIME` must
be between those samples plus 60,000 ms, inclusive, and still in the future.
Only compare absolute deadlines across replays.

<a id="reports"></a>
## Proposed Redis cache for completed reports

Use a separate optional profile with a fresh UUID per run and dedicated
reader and writer accounts scoped to that run's report keys. Keep the
[report HTTP contract](semantics.md#reports) and the 60-second payment
record unchanged. The cache lifetime is a configurable positive whole
number of seconds. This example uses 120 seconds from the Redis write,
independent of the lifetime of the HTTP status resource.

1. Start with exactly two live payments. Submit one empty `POST /reports?mode=hold`.
   Save the 202 body's `id` field as the opaque `reportId`. Verify that the relative
   `Location` is `/reports/<reportId>`. Use the ID unchanged in
   `playground:<runId>:reports:<reportId>`.
2. Confirm `PENDING` and a missing key. Add a third payment, then release
   the same job once with an empty PUT before the six-second deadline.
   The 204 acknowledges release. Poll only the original URL with GET,
   with a deadline. The worker must confirm one atomic write of the JSON
   string and its expiry before exposing `COMPLETED`.
3. Read the exact key and compare the decoded value and HTTP result with
   the expected object below, substituting the submitted job's ID. The
   count comes from the two payments present at submission.

```json
{"id":"<reportId>","status":"COMPLETED","count":2}
```

Check the initial expiry against Redis time just before release and at the
first read using 120,000 ms. Repeated GETs and a second PUT (409) must
preserve the value, deadline and bank call count. A new report should count
three payments. Verify write attempts independently in service tests.

| Case | Required observation |
|---|---|
| Held, `mode=fail`, hold expired or shutdown before dispatch | No write. A failed or expired job reaches `FAILED`. Shutdown discards the job. Stopping a poll alone leaves the job running. |
| Confirmed write rejection | The job reaches `FAILED` with no new result. Preserve any pre-existing value. |
| Lost acknowledgement or cancellation after dispatch | Do not report success or retry the write. The job reaches `FAILED` if still available. Zero or one result may exist. Fail the check and inspect the exact key before teardown. |

A denied, timed-out or incomplete read cannot prove absence. Confirm that
an unrelated entry survived, then remove only the disposable project's resources.

<a id="decisions"></a>
## Proposed PostgreSQL check for two decisions

The existing script checks a decline for a different customer. To check
both decisions for one customer, start a fresh project with the
[PostgreSQL example](postgresql.md#replay). Replace its replay loop with
the sequence below. Use the [sample customer](index.md#payment) with the
bundled mappings, or register equivalent customer and bank responses for a
fresh UUID. Keep BRL, generate distinct keys A and B, and change the
correlation ID on each POST.

| Action | Expected HTTP result | Rows for this customer | Cumulative lookups / bank calls |
|---|---|---|---|
| Start, then submit 0 with A | 400 `INVALID_AMOUNT` | Empty before and after | 0 / 0 |
| Submit 1250 with A | 201 `AUTHORIZED` | First ID, 1250, authorized | 1 / 1 |
| Submit 9999 with B | 201 `DECLINED` | First row plus a distinct ID, 9999, declined | 2 / 2 |
| Repeat 1250 with A | Original 201 body and `Location` | Same two rows | 2 / 2 |
| Submit 9999 with A | 409 `IDEMPOTENCY_CONFLICT` | Same two rows | 2 / 2 |

After each action, read all five creation fields by customer alone. Use
`ORDER BY amount, id` for positional comparisons. Filtering by returned
IDs or applying a row limit could hide a duplicate. Verify the entire
customer and bank journals and preserve an unrelated customer's row.

A decline is a stored decision. A [storage failure](postgresql.md#failures)
after the bank call returns 503 `PAYMENT_STORAGE_UNAVAILABLE`. A confirmed
rollback adds no row. A lost commit acknowledgement may leave zero or one
new row. Fail the check and inspect the isolated database before teardown.
