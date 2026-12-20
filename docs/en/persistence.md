<a id="overview"></a>
# Verify the effects of a payment

Run the [current checks](#baseline) to compare HTTP responses with independent
observations in each store. The [Redis report cache](#reports) is optional.
The [PostgreSQL check](#decisions) follows two different decisions for one customer.

<a id="baseline"></a>
## Run the current checks separately

From the repository root, use Go 1.26, Python 3.12 and Docker Compose v2
with `--wait`. Run one command at a time.

```sh
go test -count=1 -run '^TestRedis(Report)?Configuration$' ./cmd/playground
python3 -B scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
python3 -B scripts/redis_reports.py
```

The [configuration tests](../../cmd/playground/main_test.go) check that
combining storage profiles prevents startup. The [smoke test](../../scripts/smoke.py)
uses the default in-memory store. It checks replay and a report with three
payments. Each Python script creates its own Compose project with temporary
ports and removes its resources on exit. Use synthetic data, keep credentials
out of logs and repeat with a fresh project.

The PostgreSQL and Redis replay scripts each create a payment for 1250 centavos in BRL and repeat
the same `POST /payments` on the same instance with the original idempotency key
and a new correlation ID. Expect two 201 responses with identical payment ID,
body and `Location`. Each echoes its own correlation ID. Check the WireMock
journals for one customer lookup and one bank authorization across the pair.
The PostgreSQL script also creates a declined payment before the replay.
Across all cases, PostgreSQL expects five customer lookups, five bank calls
and two notifications. Redis replay expects four lookups and four bank calls.

| Independent check | Evidence after creation and replay |
|---|---|
| [PostgreSQL](../../scripts/postgresql.py) | Read every creation for the test customer as `payment_reader`. The first creation adds one authorized row. The second adds one declined row. Both survive replay and conflict unchanged. |
| [Redis](../../scripts/redis_replay.py) | Read the [exact replay key](redis.md#lifecycle) on the primary. Creation, replay and a key conflict all leave the original payment UUID and the same absolute expiry. After forced expiry, replay still returns that payment without recreating the key. |

The scripts check the values internally. To see them, use the standalone
[PostgreSQL](postgresql.md#replay) and [Redis](redis.md#replay) examples.
Record each run's own ID. In Redis, sample server time before the first POST
and again with the read. In Unix milliseconds, the initial `PEXPIRETIME` must
be between those samples plus 60,000 ms, inclusive, and still in the future.
Only compare absolute deadlines across replays.

<a id="reports"></a>
## Verify completed reports in Redis

Run the [service tests](../../internal/payments/redis_report_test.go) and the
[standalone check](../../scripts/redis_reports.py) from the repository root.
Like [CI](../../.github/workflows/playground.yml), repeat the check in a fresh project.
Each invocation builds the Playground locally, generates new credentials and
uses dynamic loopback ports. It removes only its own Compose project, volumes
and local builds, including after a partial startup.

```sh
go test -count=1 -run '^TestRedisReport' ./cmd/playground ./internal/payments
python3 -B scripts/redis_reports.py
python3 -B scripts/redis_reports.py
```

The check follows the [report HTTP contract](semantics.md#reports). The
expected result comes from the submitted ID and the payments created by
the script. Both HTTP and Redis must match it independently.

1. Create two BRL payments for the [sample customer](index.md#payment),
   one authorized for 1250 centavos and one declined for 9999.
   Submit one empty `POST /reports?mode=hold`.
   Save the 202 body's `id` field as the opaque `reportId`. Verify that the relative
   `Location` is `/reports/<reportId>`. Use the ID unchanged in
   `playground:<runId>:reports:<reportId>`.
2. Confirm `PENDING` and a missing key. Add a payment for 2000 centavos and
   repeat both checks. Release the same job once with an empty PUT before
   the six-second deadline.
   The 204 acknowledges release. Poll only the original URL with GET,
   for up to three seconds. The worker has 500 ms to connect, authenticate
   and confirm one atomic `SET <key> <json> NX PX 120000` before exposing
   `COMPLETED`.
3. Read the exact key and compare the decoded value and HTTP result with
   the expected object below, substituting the submitted job's ID. The
   count comes from the two payments present at submission.

```json
{"id":"<reportId>","status":"COMPLETED","count":2}
```

As `report_reader`, sample Redis time just before release. Use one transaction
with `GET`, `PEXPIRETIME` and `TIME` on the primary for the first result.
In Unix milliseconds, the absolute expiry must be in the future and between
the two server timestamps plus 120,000 ms, inclusive. Two more HTTP GETs
and a second PUT (409) must preserve the exact value and absolute expiry.

Submit a new automatic report while the first key is still live. Its ID
must differ and its count must be three in both HTTP and Redis. Check the
first ID again. It must still have a count of two and its original expiry.
Force only the first key to expire. GET still returns that report and
neither GET nor PUT recreates the key. After the failure checks, the second
result and expiry must still match. The complete WireMock journals must
show exactly the same three customer lookups and three bank calls.

<a id="report-timing"></a>
### Verify timeouts and shutdown

The script submits one `mode=fail` job and holds another without releasing
it. Only a matching `PENDING` response permits another GET. Each GET uses
the time left on a monotonic deadline. Allow three seconds for the first
job and nine for the second, including the six-second hold. Both must reach
`FAILED` without a count. Check the exact key before and after a late PUT
(409). It must be absent both times. Neither a timeout nor a lost connection
counts as a failed report.

A missing key describes only that instant. A final read could also hide
a second write rejected by `NX`. The Go tests count write attempts and jobs
directly with a controlled writer and the virtual clock in `testing/synctest`.
One nanosecond before the hold deadline, release one job and leave another
unreleased in a separate test. Only the released job attempts a write.
While confirmation is blocked, polls still see `PENDING` and start no new
jobs. Shutdown cancels that write and discards the held and automatic jobs
without waiting for their timers. No workers remain.

<a id="report-settings"></a>
### Configure the optional report cache

The [Compose overlay](../../compose.redis-reports.yaml) adds a private
[Redis primary](../../redis/Dockerfile) with no published port or persistence.
Use synthetic data on a trusted test network. For the [standalone binary](index.md#external),
set the four variables together. Leaving all four empty disables caching.
Partial settings or combining this profile with PostgreSQL or
[Redis payment replay](redis.md#configuration) prevents startup.

| Service variable | Value |
|---|---|
| `PLAYGROUND_REPORT_REDIS_ADDR` | Primary host and port, `redis:6379` in Compose |
| `PLAYGROUND_REPORT_REDIS_RUN_ID` | Fresh lowercase UUID shared with the Redis fixture |
| `PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD` | Password for `report_writer`, limited to `SET` on this run's report keys |
| `PLAYGROUND_REPORT_REDIS_TTL_SECONDS` | Whole seconds from 1 to 86400, measured from the write. The script uses 120 |

Give only the Redis container `PLAYGROUND_REPORT_REDIS_READER_PASSWORD`
for the scoped `report_reader` and `PLAYGROUND_REPORT_REDIS_FIXTURE_PASSWORD`
for the test account. Generate three distinct passwords of 32–64 lowercase
hex characters. Keep credentials and expanded Compose settings out of logs.
The cache lifetime is independent of the two-minute HTTP status lifetime
and the fixed 60-second payment replay lifetime.

<a id="report-failures"></a>
### Interpret failures

| Case | Required observation |
|---|---|
| Held, `mode=fail`, hold expired or shutdown before dispatch | No write. A failed or expired job reaches `FAILED`. Shutdown discards the job. Stopping a poll alone leaves the job running. |
| Confirmed write rejection | The job reaches `FAILED` with no new result. Preserve any pre-existing value. |
| Lost acknowledgement or cancellation after dispatch | Do not report success or retry the write. The job reaches `FAILED` if still available. Zero or one result may exist. Fail the check and inspect the exact key before teardown. |

A denied, timed-out or incomplete read cannot prove absence. The script checks
that the reader cannot write and that both service roles are denied access to
another run and the payment namespace. It verifies an unrelated entry before
stopping Redis. The next Redis read must fail while the HTTP report remains
available. When sharing results, record the [full merged revision](index.md#isolation)
and its successful CI run.

<a id="decisions"></a>
## Verify two decisions for one customer in PostgreSQL

Run the [PostgreSQL check](../../scripts/postgresql.py) twice as in
[CI](../../.github/workflows/playground.yml). Each run creates a separate
Compose project and registers customer and bank responses for a new
customer UUID. The five POSTs use BRL, two distinct idempotency keys A and B
and a fresh correlation ID per request. To inspect the results manually,
use the [standalone example](postgresql.md#replay).

```sh
python3 -B scripts/postgresql.py
python3 -B scripts/postgresql.py
```

| Action | Expected HTTP result | Rows for this customer | Cumulative lookups / bank calls |
|---|---|---|---|
| Start, then submit 0 with A | 400 `INVALID_AMOUNT` | Empty before and after | 0 / 0 |
| Submit 1250 with A | 201 `AUTHORIZED` | First ID, 1250, authorized | 1 / 1 |
| Submit 9999 with B | 201 `DECLINED` | First row plus a distinct ID, 9999, declined | 2 / 2 |
| Repeat 1250 with A | Original 201 body and `Location` | Same two rows | 2 / 2 |
| Submit 9999 with A | 409 `IDEMPOTENCY_CONFLICT` | Same two rows | 2 / 2 |

Before the first POST and after each action, `payment_reader` reads
`id`, `customer_id`, `amount`, `currency` and `status` by customer alone with
`ORDER BY amount, id`. Filtering by returned IDs or applying a row limit
could hide a duplicate. The check compares both payment UUIDs with the
201 responses and preserves an unrelated customer's row.

The complete WireMock journals must show one customer GET and one bank
POST per new decision. Each pair carries its creation's correlation ID.
The two bank requests must contain the same customer UUID and currency,
first with 1250 centavos, then with 9999. Replay and conflict preserve
the original events. Only the authorization triggers a notification in
this sequence.

A decline is a stored decision. A [storage failure](postgresql.md#failures)
after the bank call returns 503 `PAYMENT_STORAGE_UNAVAILABLE`. A confirmed
rollback adds no row. The script forces a rejection by revoking `INSERT`,
then restores it and replays the 503 without another charge or insert.
A lost commit acknowledgement may leave zero or one new row. Fail the
check and inspect the isolated database before teardown.
