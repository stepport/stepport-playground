<a id="overview"></a>
# Verify payment replay in Redis

A second `POST /payments` with the same key and input should return the
original payment and keep the same Redis expiry. Together, both requests
should trigger one bank call. The [default stack](index.md#run) needs no Redis.

From the repository root, use Python 3.12 and Docker Compose v2 to run the
[integration test](../../scripts/redis_replay.py). It checks the HTTP and
Redis results, customer and bank calls, access restrictions, collisions
and replay after expiry. It removes its disposable project on exit.

```sh
python3 -B scripts/redis_replay.py
```

<a id="replay"></a>
## Inspect a replay

Run this example with curl from the same directory. It starts a fresh
[Redis stack](../../compose.redis.yaml) with dynamic HTTP ports. The exit
`trap` removes only this project's resources, even if setup fails.

```sh
(
  set -eu
  new_id() {
    python3 -c 'import uuid; print(uuid.uuid4())'
  }
  random_password() {
    python3 -c 'import secrets; print(secrets.token_hex(24))'
  }
  PLAYGROUND_REDIS_RUN_ID=$(new_id)
  PLAYGROUND_REDIS_WRITER_PASSWORD=$(random_password)
  PLAYGROUND_REDIS_READER_PASSWORD=$(random_password)
  PLAYGROUND_REDIS_FIXTURE_PASSWORD=$(random_password)
  export PLAYGROUND_REDIS_RUN_ID PLAYGROUND_REDIS_WRITER_PASSWORD
  export PLAYGROUND_REDIS_READER_PASSWORD PLAYGROUND_REDIS_FIXTURE_PASSWORD
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 PLAYGROUND_TOKEN=local-example
  stack() {
    docker compose -p "payments-$PLAYGROUND_REDIS_RUN_ID" -f compose.yaml -f compose.redis.yaml "$@"
  }
  trap 'stack down --volumes --rmi local' EXIT
  stack up --build --wait --wait-timeout 90
  base="http://$(stack port playground 8080)"
  bank="http://$(stack port bank 8080)"
  key=$(new_id)
  digest=$(printf %s "$key" | python3 -c '
import hashlib, sys
print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())')
  entry="playground:$PLAYGROUND_REDIS_RUN_ID:idempotency:$digest"
  for trace in first replay
  do
    curl -ifsS --max-time 5 "$base/payments" \
      -H "Authorization: Bearer $PLAYGROUND_TOKEN" -H "X-Correlation-ID: $trace" \
      -H "Idempotency-Key: $key" -H 'Content-Type: application/json' \
      -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}'
    stack exec -T redis sh -c '
      export REDISCLI_AUTH="$PLAYGROUND_REDIS_READER_PASSWORD"
      exec redis-cli -e --raw --user payment_reader' <<EOF
MULTI
GET $entry
PEXPIRETIME $entry
TIME
EXEC
EOF
  done
  curl -fsS --max-time 5 "$bank/__admin/requests/count" \
    -H 'Content-Type: application/json' -d '{"method":"POST","url":"/authorizations"}'
)
```

Expect two 201 responses with the same body and `Location`. Each echoes its
own correlation ID. After `OK` and three `QUEUED` lines, each Redis read
shows the payment ID, the absolute expiry in Unix milliseconds and the
server time in seconds and microseconds. The first two values must stay
identical. Checking only the remaining lifetime could miss a renewal.
The bank journal must report `"count": 1`.

<a id="configuration"></a>
## Configure Redis

Use synthetic data and one disposable primary per run on a private network.
The connection uses no TLS. Compose publishes no Redis port. The
[image](../../redis/Dockerfile) pins Redis 7.4.12 Alpine by digest.
The [startup script](../../redis/start.sh) writes the access rules to
`tmpfs` and disables persistence. Keep passwords and expanded Compose
settings out of logs.

For the [standalone binary](index.md#external), configure all three variables
together. Leave them empty to disable Redis. Partial settings or combining
Redis with `PLAYGROUND_POSTGRES_URL` prevent startup.

| Variable | Value |
|---|---|
| `PLAYGROUND_REDIS_ADDR` | Primary host and port, e.g. `redis:6379` inside Compose |
| `PLAYGROUND_REDIS_RUN_ID` | Fresh lowercase UUID shared by the service and the test |
| `PLAYGROUND_REDIS_WRITER_PASSWORD` | Password for `payment_writer`, which can only run `SET` on this run's keys |

The Redis container also needs `PLAYGROUND_REDIS_READER_PASSWORD` for
`payment_reader` and `PLAYGROUND_REDIS_FIXTURE_PASSWORD` for the `fixture`
test account. Generate three distinct random passwords of 32–64 lowercase hex
characters. The reader can use `GET` and `PEXPIRETIME` within this run,
plus `TIME`, `MULTI` and `EXEC`. Keep both extra passwords out of the service.

<a id="lifecycle"></a>
## Follow the key lifetime

For a new `Idempotency-Key` and an `AUTHORIZED` or `DECLINED` decision, the
service has 500 ms to connect, authenticate and confirm one
`SET <key> <paymentId> NX PX 60000`. Only then can it publish the payment,
send any eligible notification and return 201. Requests without a key skip Redis.

The [replay contract](https://github.com/stepport/stepport-go/blob/8b64802fd7178b518412b362b1607453317a6092/docs/en/redis.md#record)
uses `playground:<runId>:idempotency:<digest>`. The digest is lowercase
hexadecimal SHA-256 of the exact header value received by the handler.
The value is the original payment UUID. Reads, replays, conflicts, edits,
refunds and deletions leave the value and original 60-second expiry unchanged.

The [in-memory reservation](index.md#lifecycle) survives expiry or loss
of the entry. A replay on the same instance returns the original outcome
without recreating the key or contacting the bank. Restarting or switching
instances can allow another charge.

<a id="failures"></a>
## Handle an unconfirmed write

After a bank call, a failed or uncertain write returns 503
`PAYMENT_STORAGE_UNAVAILABLE` without `Location`, a live payment or a
notification. A collision preserves the existing entry. A lost acknowledgement
can leave zero or one entry. The instance retains the failure even on client
disconnect. Replays repeat neither the charge nor the write. Fail the test
and tear down only the isolated project. Never flush a shared database.
