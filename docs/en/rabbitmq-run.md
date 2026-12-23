<a id="overview"></a>
# Run isolated RabbitMQ checks

From the repository root, use Go 1.26, Python 3.12 and Docker Compose v2
with `--wait`. The [runner](../../scripts/rabbitmq.py) builds the local service
and [broker](../../rabbitmq/Dockerfile) without publishing an image. The
[AMQP client](../../rabbitmq/profile_test.go) uses only public protocols.
Run on a system with SIGTERM support and a C compiler for Go's race
detector. No StepPort installation or external broker is required.

```sh
python3 -B scripts/rabbitmq.py
```

First, the runner checks duplicate credentials and forces a readiness
timeout. It cleans up the partial start, then launches two independent
projects and verifies that publishing on the same route in each project
produces isolated deliveries. It also checks denied operations. The broker
must accept connections and report the [configured bindings](rabbitmq.md#profile)
before the service starts. Both WireMock journals must be empty before
the first action. Before submitting payments, the runner registers and
calls a dedicated `GET /rabbitmq-ready` stub on the customer mock. This
checks regular request routing under a separate deadline. The complete
journal must include exactly this probe followed by the expected customer
lookups. The runner never resets the journal or retries a payment.

The [subscriber](../../rabbitmq/replay_test.go) waits for registration on
`payment.reference` before each case. Each case uses a fresh key and counts
every delivery on the route in **[0, 2000 ms)**, measured at the subscriber
with a monotonic clock. HTTP actions must finish inside the window. The
subscriber runs during those actions and checks the channel again at the end.
Disconnection, cancellation, more than eight deliveries or a deadline overrun
invalidates the evidence. A test publisher sends delayed copies with repeated
and changed metadata in a separate control. Deliveries observed later cannot
establish or disprove a count inside this interval.

<a id="replay"></a>
## Compare replay with independent evidence

Check the [HTTP and event fields](rabbitmq.md#authorization) for each case.
The first authorization, replay under another trace and conflicting amount
share one key and one window. The first two responses keep the original
ID and Location. Each response echoes its own trace, including the 409.
Expect one customer lookup, one bank authorization and one delivery with
the original trace. A second key must produce a different payment and event.
For two simultaneous submissions, accept either winner and compare the
event trace with the sole corresponding call in each WireMock journal.
The runner verifies the complete journals, payment IDs and publication logs,
including the separate decline and invalid input cases.

<a id="controls"></a>
## Interrupt a pending confirmation

Each row starts with a new key and an independent subscriber. Expect one
lookup, one bank call and one publish attempt per row. Each replay uses a new
trace and must return the original 201, ID and Location.

| Control | HTTP | Log outcome | Deliveries |
|---|---|---|---|
| No binding in the second project | 201 and replay | `unroutable` | 0 |
| Disconnect before forwarding the confirm | 201 and replay | `unknown` | 1 |
| Send SIGTERM while withholding the confirm | 201 and clean exit | `unknown` | 1 |

Only the last two cases run a temporary local build of the service against
the first project's broker and mocks. A [test proxy](../../rabbitmq/failure_test.go)
waits for the broker's `basic.ack` on the publisher connection. It closes
that connection or holds the frame through shutdown until the publisher
closes its socket. The subscriber connects directly. A lost confirm in
general gives no delivery count. These controls deliberately lose it after
routing. Shutdown discards the in-memory keys, so replay is checked before
shutdown in the disconnect case. CI runs the command twice in fresh projects.

<a id="commands"></a>
## Verify the command worker and actual rejection queue

The [independent publisher](../../rabbitmq/commands_test.go) uses the
verified HTTP payments from the preceding checks, including one whose
authorization event was unroutable. Each action sends once. A separate
reader subscribes directly to `payment.refunds.dead` before each send and
counts all deliveries over the same two-second window as the event tests.
Compare the [failure matrix](rabbitmq.md#failure), attempt records and
payment state. An HTTP refund after the first successful command must
return 409. The payment credential cannot read evidence or arm faults.
A different project's evidence cannot match.

After malformed input, an unsupported version and retry exhaustion, a
new command for the unchanged payment succeeds. Check both entire mock
journals again. The runner stops the service with SIGTERM and requires
a clean exit within six seconds. It checks with the broker that both refund
queues are empty with zero consumers before removing the project.

A 503 health response means the worker is unavailable. Allow five seconds
each for dialing, registration and settlement. Only the deliberate
post-effect fault reopens a channel. Start a fresh project after any
unexpected disconnect. Shutdown closes the worker socket, returning
outstanding deliveries to the broker, and waits up to two seconds for
the worker to exit.

<a id="manual"></a>
## Start a temporary stack

The default, notification and storage checks remain independent. Pair the
[overlay](../../compose.rabbitmq.yaml) only with `compose.yaml`. The following
Bash example uses OpenSSL and curl. Add your [payment](index.md#payment) and
subscriber checks inside the subshell after the health check. Exiting the
subshell shuts down the project, including volumes and local build images.

```sh
(
  set -eu
  export PLAYGROUND_RABBITMQ_RUN_ID="$(openssl rand -hex 16)"
  for role in APP PROVISIONER REFERENCE OBSERVER COMMAND DEAD; do
    export "PLAYGROUND_RABBITMQ_${role}_PASSWORD=$(openssl rand -hex 32)"
  done
  export PLAYGROUND_RABBITMQ_REFERENCE=on
  export PLAYGROUND_RABBITMQ_TEST_TOKEN="$(openssl rand -hex 32)"
  export PLAYGROUND_TOKEN="$(openssl rand -hex 32)"
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 RABBITMQ_PORT=0
  export COMPOSE_PROJECT_NAME="rabbit-$PLAYGROUND_RABBITMQ_RUN_ID"
  export COMPOSE_FILE=compose.yaml:compose.rabbitmq.yaml
  trap 'docker compose down --volumes --rmi local' EXIT
  docker compose up --build --wait --wait-timeout 120
  docker compose port rabbitmq 5672
  base="http://$(docker compose port playground 8080)"
  curl -fsS "$base/health"
)
```

Compose binds dynamic ports on loopback. Use the reported address, AMQP
0-9-1 and virtual host `run-$PLAYGROUND_RABBITMQ_RUN_ID`. The script generates
32 lowercase hex characters for the ID and 64 per password. Each password
must be different. For the failure control, set
`PLAYGROUND_RABBITMQ_REFERENCE=off` in a **fresh** project. This omits the
event binding. Never add another matching binding in that test.

<a id="roles"></a>
## Keep roles separate

[Definitions](../../rabbitmq/definitions.json) load on broker startup.
Each role takes its password from `PLAYGROUND_RABBITMQ_<ROLE>_PASSWORD`
with the role name in uppercase. Only the application credential goes to
the service through `PLAYGROUND_RABBITMQ_URL`. The separate
`PLAYGROUND_RABBITMQ_TEST_TOKEN` enables the worker and protects the
[test controls](rabbitmq.md#evidence). Use a different value from
`PLAYGROUND_TOKEN` and all broker passwords.

| Role | Scope in this run |
|---|---|
| `provisioner` | Manage resources under `payment.` in this virtual host |
| `app` | Publish to `payment.events`, consume `payment.refunds` |
| `reference` | Read `payment.reference` and `payment.command.reference` for the independent `stock.reserve.v1` route |
| `observer` | Create exclusive server-named queues, bind to `payment.events` or `payment.dead` and read those queues |
| `command` | Publish to `payment.commands` only |
| `dead` | Read `payment.refunds.dead` only |

Use the independent reference subscriber to prove routing without a test
binding. Never bind observers to commands. Keep the dead-letter
reader separate from application consumers and observers.
The broker limits each message to 1 MiB. Its data, cookie and generated
definitions live on temporary in-memory storage. Keep cleartext AMQP on a
trusted local machine, use only disposable data, and never share environment
dumps, rendered Compose configuration or container inspection output.
The runner closes its connections and removes only its own projects on
success, failure or timeout.
