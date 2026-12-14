"""Exercise the opt-in payment record in a disposable PostgreSQL Compose project."""

from concurrent.futures import ThreadPoolExecutor
import json
import os
import subprocess
import time
import uuid
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener

from smoke import CUSTOMER


def run():
    project = "payments-" + uuid.uuid4().hex
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               NOTIFICATION_PORT="0", BANK_TIMEOUT="2s", PLAYGROUND_TOKEN=uuid.uuid4().hex,
               PLAYGROUND_DB_PASSWORD=uuid.uuid4().hex, PLAYGROUND_WRITER_PASSWORD=uuid.uuid4().hex,
               PLAYGROUND_READER_PASSWORD=uuid.uuid4().hex)

    def compose(*args, timeout=10, sql=None):
        return subprocess.run(
            ["docker", "compose", "-p", project, "-f", "compose.yaml",
             "-f", "compose.notifications.yaml", "-f", "compose.postgresql.yaml", *args],
            env=env, text=True, check=True, timeout=timeout, input=sql,
            stdout=subprocess.PIPE if sql or args[0] == "port" else None,
            stderr=subprocess.PIPE if sql else None,
        ).stdout

    def query(statement, role="payment_reader"):
        # Keep SQL, data and server diagnostics out of command lines and failures.
        return compose("exec", "-T", "postgres", "psql", "-XqAtw", "-v", "ON_ERROR_STOP=1",
                       "-U", role, "-d", "payments", sql=statement + ";\n").strip()

    try:
        compose("up", "--build", "--wait", "--wait-timeout", "90", timeout=300)
        urls = {name: "http://" + compose("port", name, "8080").strip()
                for name in ("playground", "customer", "bank", "notification")}
        verify(urls, env["PLAYGROUND_TOKEN"], query)
    finally:
        compose("down", "--volumes", "--rmi", "local", timeout=90)
    print("Verified PostgreSQL creation, replay, isolation and storage failure handling.")


def verify(urls, token, query):
    def send(path, status, body=None, *, method=None, key=None, service="playground"):
        trace = str(uuid.uuid4())
        headers = {"Content-Type": "application/json"}
        if service == "playground":
            headers.update({"Authorization": "Bearer " + token, "X-Correlation-ID": trace})
        if key:
            headers["Idempotency-Key"] = key
        data = json.dumps(body).encode() if body is not None else None
        request = Request(urls[service] + path, data=data, headers=headers, method=method)
        try:
            response = build_opener(ProxyHandler({})).open(request, timeout=5)
        except HTTPError as err:
            response = err
        with response:
            if response.status != status:
                raise ValueError(f"{service} returned {response.status}, expected {status}")
            result = json.load(response) if status != 204 else None
            if service == "playground":
                if response.headers.get("X-Correlation-ID") != trace:
                    raise ValueError("Wrong correlation ID")
                location = "/payments/" + result["id"] if status == 201 else None
                if response.headers.get("Location") != location:
                    raise ValueError("Unexpected Location header")
            return result

    def calls(service):
        journal = send("/__admin/requests", 200, service=service)
        return [entry["request"] for entry in journal["requests"]]

    customer, key = str(uuid.uuid4()), str(uuid.uuid4())
    body = {"customerId": customer, "amount": 1250, "currency": "BRL"}
    for service, match, reply in [
        ("customer", {"method": "GET", "url": "/customers/" + customer}, {"id": customer}),
        ("bank", {"method": "POST", "url": "/authorizations",
                  "bodyPatterns": [{"equalToJson": json.dumps(body)}]}, {"decision": "AUTHORIZED"}),
    ]:
        stub = {"request": match, "response": {"status": 200, "jsonBody": reply}}
        send("/__admin/mappings", 201, stub, service=service)

    def rows(customer_id, *expected):
        # Only locally generated fixture UUIDs enter SQL. Never filter by the returned ID.
        actual = query("SELECT id, customer_id, amount, currency, status "
                       f"FROM playground.payment_creations WHERE customer_id = '{customer_id}'")
        if sorted(actual.splitlines()) != sorted(expected):
            raise ValueError("Unexpected creation count or stored fields")

    # Both roles need schema access, but neither may edit an existing decision.
    for role, forbidden in [("payment_reader", "INSERT"), ("payment_writer", "SELECT")]:
        if query(f"SELECT has_table_privilege('{role}', 'playground.payment_creations', "
                 f"'{forbidden}, UPDATE, DELETE, TRUNCATE, TRIGGER, REFERENCES')") != "f":
            raise ValueError(f"Excessive privileges for {role}")

    seed, unrelated = uuid.uuid4(), uuid.uuid4()
    query("INSERT INTO playground.payment_creations (id, customer_id, amount, currency, status) "
          f"VALUES ('{seed}', '{unrelated}', 42, 'BRL', 'DECLINED')", "postgres")
    rows(customer)
    if send("/payments", 400, dict(body, amount=0), key=key) != {"code": "INVALID_AMOUNT"}:
        raise ValueError("Unexpected validation error")
    first = send("/payments", 201, body, key=key)
    payment_id = str(uuid.UUID(first["id"]))
    if first != dict(body, id=payment_id, status="AUTHORIZED"):
        raise ValueError("Unexpected authorization")
    original = f"{payment_id}|{customer}|1250|BRL|AUTHORIZED"
    rows(customer, original)
    if send("/payments", 201, body, key=key) != first:
        raise ValueError("Replay changed the payment")
    rows(customer, original)
    conflict = send("/payments", 409, dict(body, amount=1), key=key)
    if conflict != {"code": "IDEMPOTENCY_CONFLICT"}:
        raise ValueError("Unexpected idempotency conflict")
    bank = calls("bank")
    if len(calls("customer")) != 1 or len(bank) != 1 or json.loads(bank[0]["body"]) != body:
        raise ValueError("Expected one lookup and one matching authorization")

    path = "/payments/" + payment_id
    send(path, 200, {"description": "updated"}, method="PATCH")
    send(path + "/refund", 200, method="POST")
    send(path, 204, method="DELETE")
    if send("/payments", 201, body, key=key) != first or send("/payments", 200):
        raise ValueError("Replay changed or restored a deleted payment")
    rows(customer, original)

    # The bank succeeds, but the writer cannot insert. Restoring access must
    # not cause a second charge, another write or a notification on replay.
    failed_key = str(uuid.uuid4())
    query("REVOKE INSERT ON playground.payment_creations FROM payment_writer", "postgres")
    failed = send("/payments", 503, body, key=failed_key)
    query("GRANT INSERT ON playground.payment_creations TO payment_writer", "postgres")
    replay = send("/payments", 503, body, key=failed_key)
    if failed != {"code": "PAYMENT_STORAGE_UNAVAILABLE"} or replay != failed or send("/payments", 200):
        raise ValueError("Unexpected storage failure or replay")
    rows(customer, original)
    if len(calls("customer")) != 2 or len(calls("bank")) != 2:
        raise ValueError("Expected one new lookup and charge across storage failure and replay")

    concurrent_key = str(uuid.uuid4())
    with ThreadPoolExecutor(max_workers=8) as workers:
        replies = list(workers.map(lambda _: send("/payments", 201, body, key=concurrent_key), range(8)))
    second = replies[0]
    if any(reply != second for reply in replies) or second["id"] == payment_id:
        raise ValueError("Concurrent requests did not share a new payment")
    rows(customer, original, f"{second['id']}|{customer}|1250|BRL|AUTHORIZED")

    decline = send("/payments", 201, dict(body, customerId=CUSTOMER, amount=9999))
    rows(CUSTOMER, f"{decline['id']}|{CUSTOMER}|9999|BRL|DECLINED")
    rows(unrelated, f"{seed}|{unrelated}|42|BRL|DECLINED")
    if len(calls("customer")) != 4 or len(calls("bank")) != 4:
        raise ValueError("Unexpected customer or bank call count")
    # Observe beyond the 500 ms delivery deadline, including any late forbidden dispatch.
    time.sleep(1)
    notices = [json.loads(call["body"])["paymentId"] for call in calls("notification")]
    if sorted(notices) != sorted([payment_id, second["id"]]):
        raise ValueError("Missing, duplicate or forbidden notification")


if __name__ == "__main__":
    run()
