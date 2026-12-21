"""Build two disposable stacks and check RabbitMQ without a test framework."""

from contextlib import contextmanager
import json
import os
import re
import secrets
import subprocess
from urllib.request import Request

from smoke import CUSTOMER, Call, check_history, checked_open, smoke_opener, unique_fields


ROLES = ("APP", "PROVISIONER", "OBSERVER", "COMMAND", "REFERENCE")


def environment(reference):
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               RABBITMQ_PORT="0", PLAYGROUND_TOKEN=secrets.token_hex(32), BANK_TIMEOUT="2s",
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


def startup_controls():
    with project() as (compose, env):
        compose("build", "rabbitmq", timeout=300)
        compose("run", "--rm", "--no-deps", "-T", "rabbitmq",
                overrides={"PLAYGROUND_RABBITMQ_APP_PASSWORD": env["PLAYGROUND_RABBITMQ_OBSERVER_PASSWORD"]},
                failure="Invalid RabbitMQ fixture configuration")
        # Force a readiness timeout even when the broker starts very quickly.
        compose("up", "--wait", "--wait-timeout", "1", "rabbitmq",
                stdin='services: {rabbitmq: {healthcheck: {test: ["CMD", "false"]}}}',
                failure=r"not healthy after|timed out|timeout|deadline exceeded")


def start(compose, env, prefix):
    compose("up", "--build", "--wait", "--wait-timeout", "120", timeout=420)

    def address(name, port):
        value = compose("port", name, port).strip()
        if not re.fullmatch(r"127\.0\.0\.1:[1-9][0-9]{0,4}", value):
            raise ValueError("Expected a loopback port")
        return value

    urls = {name: "http://" + address(name, "8080") for name in ("playground", "customer", "bank")}
    inputs = {prefix + "HTTP": urls["playground"], prefix + "TOKEN": env["PLAYGROUND_TOKEN"],
              prefix + "BROKER": address("rabbitmq", "5672"),
              prefix + "VHOST": "run-" + env["PLAYGROUND_RABBITMQ_RUN_ID"]}
    for role in ROLES:
        inputs[prefix + role] = env[f"PLAYGROUND_RABBITMQ_{role}_PASSWORD"]
    return urls, inputs


def verify_publication(compose, env, urls, outcome):
    def read(service, path):
        request = Request(urls[service] + path)
        if service == "playground":
            request.add_header("Authorization", "Bearer " + env["PLAYGROUND_TOKEN"])
            request.add_header("X-Correlation-ID", "verify")
        with checked_open(smoke_opener(), request, 200, "Check payment history") as response:
            return json.load(response, object_pairs_hook=unique_fields)

    customers, banks = [], []
    amounts = [1250, 9999] if outcome == "confirmed" else [1250]
    for amount in amounts:
        trace = f"auth-{amount}"
        customers.append(Call("GET", "/customers/" + CUSTOMER, 200, trace))
        banks.append(Call("POST", "/authorizations", 200, trace,
                          {"customerId": CUSTOMER, "amount": amount, "currency": "BRL"}))
    check_history("customer", read("customer", "/__admin/requests"), customers)
    check_history("bank", read("bank", "/__admin/requests"), banks)
    payments = read("playground", "/payments")
    authorized = [p["id"] for p in payments if p["status"] == "AUTHORIZED"]
    if len(payments) != len(amounts) or len(authorized) != 1:
        raise ValueError("Unexpected recorded decisions")

    logs = compose("logs", "--no-color", "playground")
    private = [env["PLAYGROUND_TOKEN"], "amqp://", "run-" + env["PLAYGROUND_RABBITMQ_RUN_ID"]]
    private.extend(env[f"PLAYGROUND_RABBITMQ_{role}_PASSWORD"] for role in ROLES)
    if any(value in logs for value in private):
        raise ValueError("Private fixture data logged")
    record = f"rabbitmq authorization payment_id={authorized[0]} outcome={outcome}"
    if logs.count("rabbitmq authorization") != 1 or record not in logs:
        raise ValueError(f"Expected one {outcome} authorization attempt including replay")


def run():
    startup_controls()
    with project() as (a, first), project("off") as (b, second):
        primary, left = start(a, first, "A_")
        isolated, right = start(b, second, "B_")
        subprocess.run(["go", "test", "-v", "-count=1", "-timeout=60s", "-tags=rabbitmq", "./rabbitmq"],
                       env=os.environ | left | right, check=True, timeout=240)
        verify_publication(a, first, primary, "confirmed")
        verify_publication(b, second, isolated, "unroutable")
    print("Verified RabbitMQ isolation, access, publication, replay and mandatory returns.")


if __name__ == "__main__":
    run()
