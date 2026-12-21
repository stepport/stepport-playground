<a id="overview"></a>
# Run isolated RabbitMQ checks

From the repository root, use Go 1.26, Python 3.12 and Docker Compose v2
with `--wait`. The [runner](../../scripts/rabbitmq.py) builds the local service
and [broker](../../rabbitmq/Dockerfile) without publishing an image. The
[AMQP client](../../rabbitmq/profile_test.go) uses only public protocols.
No StepPort installation or external broker is required.

```sh
python3 -B scripts/rabbitmq.py
```

First, the runner checks duplicate credentials and forces a readiness
timeout. It cleans up the partial start, then launches two independent
projects and verifies that publishing on the same route in each project
produces isolated deliveries. It also checks denied operations. The broker
must accept connections and report the [configured bindings](rabbitmq.md#profile)
before the service starts.

The client subscribes before each HTTP request. It checks a 1250-cent
authorization, a 9999-cent decline, an invalid zero amount and replay
against the [event contract](rabbitmq.md#authorization). Each observation
lasts two seconds. The runner checks both HTTP journals and the single
publication outcome in the service log. It repeats authorization and replay
without a matching binding in the other project. Even with an active reader,
the unbound queue receives nothing and the mandatory publish is returned.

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
  for role in APP PROVISIONER REFERENCE OBSERVER COMMAND; do
    export "PLAYGROUND_RABBITMQ_${role}_PASSWORD=$(openssl rand -hex 32)"
  done
  export PLAYGROUND_RABBITMQ_REFERENCE=on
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
the service through `PLAYGROUND_RABBITMQ_URL`.

| Role | Scope in this run |
|---|---|
| `provisioner` | Manage resources under `payment.` in this virtual host |
| `app` | Publish to `payment.events`, with read access reserved for `payment.refunds` |
| `reference` | Read `payment.reference` only |
| `observer` | Create exclusive server-named queues, bind to `payment.events` and read those queues |
| `command` | Publish to `payment.commands` only |

Use the independent reference subscriber to prove routing without a test
binding. Never bind observers to commands. The command and rejection
routes are provisioned for the [future consumer](rabbitmq.md#refund).
The broker limits each message to 1 MiB. Its data, cookie and generated
definitions live on temporary in-memory storage. Keep cleartext AMQP on a
trusted local machine, use only disposable data, and never share environment
dumps, rendered Compose configuration or container inspection output.
The runner closes its connections and removes only its own projects on
success, failure or timeout.
