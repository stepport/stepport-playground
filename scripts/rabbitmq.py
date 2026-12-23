"""Build two disposable stacks and check RabbitMQ without a test framework."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
from tempfile import TemporaryDirectory
import time
from urllib.request import Request

from smoke import CUSTOMER, Call, check_history, checked_open, smoke_opener, unique_fields


ROLES = ("APP", "PROVISIONER", "OBSERVER", "COMMAND", "REFERENCE", "DEAD")


def environment(reference):
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               RABBITMQ_PORT="0", PLAYGROUND_TOKEN=secrets.token_hex(32), BANK_TIMEOUT="2s",
               PLAYGROUND_RABBITMQ_TEST_TOKEN=secrets.token_hex(32),
               PLAYGROUND_RABBITMQ_REFERENCE=reference, PLAYGROUND_RABBITMQ_RUN_ID=secrets.token_hex(16))
    for role in ROLES:
        env[f"PLAYGROUND_RABBITMQ_{role}_PASSWORD"] = secrets.token_hex(32)
    return env


@contextmanager
def project(reference="on"):
    env = environment(reference)
    project_id = "rabbit-" + secrets.token_hex(16)

    def compose(*args, timeout=30, stdin=None, failure=None, overrides=None):
        command = ["docker", "compose", "-p", project_id, "-f", "compose.yaml", "-f", "compose.rabbitmq.yaml"]
        if stdin:
            command.extend(["-f", "-"])
        # Compose diagnostics may include configuration values.
        try:
            result = subprocess.run([*command, *args], env=env | (overrides or {}), text=True,
                                    capture_output=True, timeout=timeout, input=stdin)
        except subprocess.TimeoutExpired:
            raise RuntimeError(f"Compose {args[0]} exceeded its deadline") from None
        if failure:
            if result.returncode == 0 or not re.search(failure, result.stdout + result.stderr):
                raise RuntimeError(f"Missing expected Compose {args[0]} failure")
        elif result.returncode:
            raise RuntimeError(f"Compose {args[0]} failed")
        return result.stdout

    try:
        yield compose, env
    finally:
        compose("down", "--volumes", "--rmi", "local", timeout=90)


def wait_for_broker(compose, seconds):
    # Some Compose versions report success when --wait-timeout expires.
    # Require a running container and observe its health independently.
    deadline = time.monotonic() + seconds
    while True:
        state = compose("ps", "--format", "{{.State}} {{.Health}}", "rabbitmq", timeout=5).strip()
        if state == "running healthy":
            return
        if state not in ("running starting", "running unhealthy"):
            raise RuntimeError("Expected one running broker with a health check")
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("Broker did not become ready")
        time.sleep(min(remaining, 0.2))


def startup_controls():
    with project() as (compose, env):
        compose("build", "rabbitmq", timeout=300)
        compose("run", "--rm", "--no-deps", "-T", "rabbitmq",
                overrides={"PLAYGROUND_RABBITMQ_APP_PASSWORD": env["PLAYGROUND_RABBITMQ_OBSERVER_PASSWORD"]},
                failure="Invalid RabbitMQ fixture configuration")
        # Force a readiness timeout even when the broker starts very quickly.
        compose("up", "--detach", "rabbitmq",
                stdin='services: {rabbitmq: {healthcheck: {test: ["CMD", "false"]}}}')
        try:
            wait_for_broker(compose, 1)
        except TimeoutError:
            return
        raise RuntimeError("Broker with a failing health check reported ready")


PROBE = Call("GET", "/rabbitmq-ready", 204, "fixture-ready")


def check_customer_route(url):
    # The admin API can be healthy before Jetty has served its first stub.
    # Exercise that path before the service's 500 ms customer timeout applies.
    mapping = {"request": {"method": PROBE.method, "url": PROBE.path},
               "response": {"status": PROBE.status}}
    create = Request(url + "/__admin/mappings", data=json.dumps(mapping).encode(),
                     headers={"Content-Type": "application/json"})
    with checked_open(smoke_opener(), create, 201, "Install readiness mapping"):
        pass
    probe = Request(url + PROBE.path, headers={"X-Correlation-ID": PROBE.trace})
    with checked_open(smoke_opener(), probe, PROBE.status, "Check customer routing"):
        pass


def start(compose, env, prefix):
    compose("up", "--build", "--wait", "--wait-timeout", "120", timeout=420)
    wait_for_broker(compose, 5)

    def address(name, port):
        value = compose("port", name, port).strip()
        if not re.fullmatch(r"127\.0\.0\.1:[1-9][0-9]{0,4}", value):
            raise ValueError("Expected a loopback port")
        return value

    urls = {name: "http://" + address(name, "8080") for name in ("playground", "customer", "bank")}
    # Require a clean, responsive journal before any payment action. These
    # admin reads make no customer lookup or authorization and never reset data.
    for service in ("customer", "bank"):
        request = Request(urls[service] + "/__admin/requests")
        with checked_open(smoke_opener(), request, 200, "Check empty journal") as response:
            check_history(service, json.load(response, object_pairs_hook=unique_fields), [])
    check_customer_route(urls["customer"])
    inputs = {prefix + "HTTP": urls["playground"], prefix + "TOKEN": env["PLAYGROUND_TOKEN"],
              prefix + "TEST_TOKEN": env["PLAYGROUND_RABBITMQ_TEST_TOKEN"],
              prefix + "BROKER": address("rabbitmq", "5672"),
              prefix + "VHOST": "run-" + env["PLAYGROUND_RABBITMQ_RUN_ID"]}
    for role in ROLES:
        inputs[prefix + role] = env[f"PLAYGROUND_RABBITMQ_{role}_PASSWORD"]
    return urls, inputs


def verify_publication(compose, env, urls, outcome, report):
    def read(service, path):
        request = Request(urls[service] + path)
        if service == "playground":
            request.add_header("Authorization", "Bearer " + env["PLAYGROUND_TOKEN"])
            request.add_header("X-Correlation-ID", "verify")
        with checked_open(smoke_opener(), request, 200, "Check payment history") as response:
            return json.load(response, object_pairs_hook=unique_fields)

    # Include the two isolated binaries in WireMock totals. They have their
    # own in-memory stores and logs. Never filter either journal by trace.
    cases = ["original", "independent", "race", "decline", "lost", "shutdown"] if outcome == "confirmed" else ["unroutable"]
    customers, banks = [PROBE], []
    for name in cases:
        amount = 9999 if name == "decline" else 1250
        trace = report[name]["trace"]
        if trace not in (("left", "right") if name == "race" else (name,)):
            raise ValueError("Unexpected authorization trace")
        customers.append(Call("GET", "/customers/" + CUSTOMER, 200, trace))
        banks.append(Call("POST", "/authorizations", 200, trace,
                          {"customerId": CUSTOMER, "amount": amount, "currency": "BRL"}))
    check_history("customer", read("customer", "/__admin/requests"), customers)
    check_history("bank", read("bank", "/__admin/requests"), banks)

    payments = read("playground", "/payments")
    expected = {report[name]["id"]: "DECLINED" if name == "decline" else "REFUNDED"
                for name in cases if name not in ("lost", "shutdown")}
    if len(payments) != len(expected) or {p["id"]: p["status"] for p in payments} != expected:
        raise ValueError("Unexpected recorded decisions")

    logs = compose("logs", "--no-color", "playground")
    private = [env["PLAYGROUND_TOKEN"], env["PLAYGROUND_RABBITMQ_TEST_TOKEN"], "amqp://",
               "private-refund-trace", "private-broken-body", "paymentId", "run-" + env["PLAYGROUND_RABBITMQ_RUN_ID"]]
    private.extend(env[f"PLAYGROUND_RABBITMQ_{role}_PASSWORD"] for role in ROLES)
    if any(value in logs for value in private):
        raise ValueError("Private fixture data logged")
    records = [f"rabbitmq authorization payment_id={payment} outcome={outcome}"
               for payment, status in expected.items() if status == "REFUNDED"]
    if logs.count("rabbitmq authorization") != len(records) or any(record not in logs for record in records):
        raise ValueError(f"Expected one {outcome} attempt per new authorization")


def verify_stacks(primary, left, right):
    with TemporaryDirectory() as directory:
        server = Path(directory) / "playground"
        evidence = Path(directory) / "payments.json"
        subprocess.run(["go", "build", "-o", server, "./cmd/playground"], check=True, timeout=180)
        inputs = dict(A_CUSTOMER_URL=primary["customer"], A_BANK_URL=primary["bank"],
                      A_SERVER=str(server), A_REPORT=str(evidence))
        subprocess.run(["go", "test", "-race", "-v", "-count=1", "-timeout=90s", "-tags=rabbitmq", "./rabbitmq"],
                       env=os.environ | left | right | inputs, check=True, timeout=300)
        report = json.loads(evidence.read_text(encoding="utf-8"), object_pairs_hook=unique_fields)
    cases = {"original", "independent", "race", "decline", "invalid", "unroutable", "lost", "shutdown"}
    if (set(report) != cases or report["invalid"]["id"] or
            len({entry["id"] for entry in report.values()}) != len(cases)):
        raise ValueError("Incomplete or overlapping payment evidence")
    return report


def stop_worker(compose, env):
    # Check the actual queues after SIGTERM while the broker is still up.
    # A delivery left unacknowledged on disconnect would return to the queue.
    compose("stop", "--timeout", "6", "playground", timeout=12)
    state = compose("ps", "--all", "--format", "{{.State}} {{.ExitCode}}", "playground")
    if state.strip() != "exited 0":
        raise RuntimeError("Refund worker did not exit cleanly")
    output = compose("exec", "-T", "rabbitmq", "rabbitmqctl", "--quiet", "list_queues",
                     "-p", "run-" + env["PLAYGROUND_RABBITMQ_RUN_ID"], "--formatter=json",
                     "name", "consumers", "messages", timeout=15)
    counts = {row["name"]: (row["consumers"], row["messages"])
              for row in json.loads(output, object_pairs_hook=unique_fields)}
    for queue in ("payment.refunds", "payment.refunds.dead"):
        if counts.get(queue) != (0, 0):
            raise RuntimeError("Expected drained refund queues without consumers")


def run():
    startup_controls()
    with project() as (a, first), project("off") as (b, second):
        primary, left = start(a, first, "A_")
        isolated, right = start(b, second, "B_")
        report = verify_stacks(primary, left, right)
        verify_publication(a, first, primary, "confirmed", report)
        verify_publication(b, second, isolated, "unroutable", report)
        stop_worker(a, first)
        stop_worker(b, second)
    print("Verified RabbitMQ isolation, replay, mandatory returns, lost confirms, refunds, "
          "redelivery, dead-letter routing, recovery and shutdown.")


if __name__ == "__main__":
    run()
