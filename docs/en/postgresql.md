<a id="overview"></a>
# Check payment creation in PostgreSQL

Use the [PostgreSQL stack](../../compose.postgresql.yaml) to verify that
an authorization and a decline for one customer produce two stored rows and
two bank calls, even after a replay and a key conflict. The default
[HTTP stack](index.md#run) and smoke test still run without a database.

For an automated check from the repository root, use Python 3.12 and Docker
Compose v2. The [integration test](../../scripts/postgresql.py) creates a
disposable project with a fresh customer, checks successful and failed
writes, and removes the project on exit. Run twice to check isolation.

```sh
python3 -B scripts/postgresql.py
python3 -B scripts/postgresql.py
```

<a id="replay"></a>
## Inspect both decisions and replay the authorization

Run this block from the repository root with curl. It uses the bundled sample
customer in a new database, generates separate hexadecimal passwords and two
fresh keys, and assigns dynamic loopback ports. The exit trap removes only this
project's containers, network, volumes and local build, even if setup fails.

```sh
(
  set -eu
  project="payments-$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
  random_password() {
    python3 -c 'import secrets; print(secrets.token_hex(24))'
  }
  PLAYGROUND_DB_PASSWORD=$(random_password)
  PLAYGROUND_WRITER_PASSWORD=$(random_password)
  PLAYGROUND_READER_PASSWORD=$(random_password)
  export PLAYGROUND_DB_PASSWORD PLAYGROUND_WRITER_PASSWORD PLAYGROUND_READER_PASSWORD
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 PLAYGROUND_TOKEN=local-example
  stack() {
    docker compose -p "$project" -f compose.yaml -f compose.postgresql.yaml "$@"
  }
  trap 'stack down --volumes --rmi local' EXIT
  stack up --build --wait --wait-timeout 90
  base="http://$(stack port playground 8080)"
  key_a=$(python3 -c 'import uuid; print(uuid.uuid4())')
  key_b=$(python3 -c 'import uuid; print(uuid.uuid4())')
  inspect() {
    stack exec -T postgres psql -X -v ON_ERROR_STOP=1 -U payment_reader -d payments <<'SQL'
SELECT id, customer_id, amount, currency, status
FROM playground.payment_creations
WHERE customer_id = '11111111-1111-4111-8111-111111111111'
ORDER BY amount, id;
SQL
    for service in customer bank
    do
      curl -fsS --max-time 5 "http://$(stack port "$service" 8080)/__admin/requests" |
        python3 -c '
import json, sys
events = json.load(sys.stdin)["requests"]
print(sys.argv[1], len(events))
for event in reversed(events):
    req = event["request"]
    headers = {k.lower(): v for k, v in req["headers"].items()}
    print(req["method"], req["url"], headers.get("x-correlation-id"), req.get("body", ""))' "$service"
    done
  }
  submit() {
    body=$(printf '{"customerId":"11111111-1111-4111-8111-111111111111","amount":%s,"currency":"BRL"}' "$3")
    curl -isS --max-time 5 "$base/payments" \
      -H "Authorization: Bearer $PLAYGROUND_TOKEN" -H "X-Correlation-ID: $1" \
      -H "Idempotency-Key: $2" -H 'Content-Type: application/json' -d "$body"
    inspect
  }
  inspect
  submit invalid "$key_a" 0
  submit authorize "$key_a" 1250
  submit decline "$key_b" 9999
  submit replay "$key_a" 1250
  submit conflict "$key_a" 9999
)
```

Compare each result with the [expected sequence](persistence.md#decisions).
The initial 400 leaves the rows and both journals empty. Record the two
distinct IDs from the 201 responses. The reader must show `1250` centavos
with `AUTHORIZED`, then `9999` with `DECLINED`, both in BRL. Check all rows
for the customer so a duplicate with a new ID remains visible.

The replay returns the first 201 body and `Location`. The conflict returns
409. Every response echoes its own correlation ID. The two rows and the
two calls in each journal must stay unchanged through both requests.

<a id="configuration"></a>
## Configure the writer

Compose builds a [local test image](../../postgres/Dockerfile) from a pinned
PostgreSQL base. The [initialization script](../../postgres/init.sql) grants `payment_writer`
insert access and `payment_reader` read access to the creation table. Compose
publishes no PostgreSQL port on the host. The example runs `psql` over the
local socket inside the container. PostgreSQL uses a temporary filesystem.
Stopping its container discards all rows. Use only synthetic data and a separate
database per suite. Keep credentials and expanded Compose settings out of logs.

For the [standalone binary](index.md#external), provide an initialized,
reachable database and set `PLAYGROUND_POSTGRES_URL` to a `postgres://` or
`postgresql://` URL with the writer, host and database name. Leave it unset
or empty for memory only. Startup validates the URL. The service connects
when it has a bank decision. The health endpoint checks only the process.

The service has 500 ms to connect and execute one autocommitted insert.
Only after confirmation does it publish the payment in memory, dispatch any
eligible notification and return 201. The stored decision stays `AUTHORIZED`
or `DECLINED` across edits, refunds and deletions. Restarting the service
clears its live payments and keys. It never reloads them from creation rows.

<a id="failures"></a>
## Handle an unconfirmed write

If the write fails after the bank call, expect 503 `PAYMENT_STORAGE_UNAVAILABLE`
without `Location`, a live payment or a notification. A confirmed rollback
leaves no row. If the commit acknowledgement is lost, zero or one row may
exist. Fail the test and inspect the isolated database before teardown.

Concurrent requests with the same key and inputs share one attempt. The
running instance retains the result after a bank call, even on storage
failure or client disconnect. A replay repeats neither the charge nor the
insert. Retrying without the original key, after a restart or on another
instance could charge again. See [key conflicts and customer failures](index.md#lifecycle).
