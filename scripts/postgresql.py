"""Exercise the opt-in payment record in a disposable PostgreSQL Compose project."""

from concurrent.futures import ThreadPoolExecutor
import json
import os
import subprocess
import time
import uuid
from urllib.request import Request

from smoke import CUSTOMER, Call, check_history, checked_open, smoke_opener, unique_fields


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
            stdout=subprocess.PIPE if args[0] in ("port", "exec") else None,
            stderr=subprocess.PIPE if sql else None,
        ).stdout

    def query(statement, role="payment_reader"):
        # Keep SQL, data and server diagnostics out of command lines and failures.
        return compose("exec", "-T", "postgres", "psql", "-XqAtw", "-v", "ON_ERROR_STOP=1",
                       "-U", role, "-d", "payments", sql=statement + ";\n").strip()

    try:
        compose("up", "--build", "--wait", "--wait-timeout", "90", timeout=300)
        # An image upgrade can move the data directory outside the tmpfs mount.
        directory = query("SHOW data_directory", "postgres")
        storage = compose("exec", "-T", "postgres", "stat", "-f", "-c", "%T", directory)
        if storage.strip() != "tmpfs":
            raise ValueError("PostgreSQL data directory must be on tmpfs")
        urls = {name: "http://" + compose("port", name, "8080").strip()
                for name in ("playground", "customer", "bank", "notification")}
        verify(urls, env["PLAYGROUND_TOKEN"], query)
    finally:
        compose("down", "--volumes", "--rmi", "local", timeout=90)
    print("Verified PostgreSQL authorizations, declines, replay, isolation and storage failure handling.")


def rows(query, customer, *payments):
    # Only fixture customer UUIDs enter SQL. Read every creation, including unexpected IDs.
    actual = query("SELECT id, customer_id, amount, currency, status "
                   f"FROM playground.payment_creations WHERE customer_id = '{customer}' "
                   "ORDER BY amount, id", "payment_reader")
    expected = [f"{p['id']}|{customer}|{p['amount']}|BRL|{p['status']}"
                for p in sorted(payments, key=lambda p: (p["amount"], p["id"]))]
    if actual.splitlines() != expected:
        raise ValueError("Unexpected creation count, order or stored fields")


def verify(urls, token, query):
    local = smoke_opener()

    def send(path, status, body=None, *, method=None, key=None, trace=None, service="playground"):
        headers = {"Content-Type": "application/json"}
        if service == "playground":
            trace = trace or str(uuid.uuid4())
            headers.update({"Authorization": "Bearer " + token, "X-Correlation-ID": trace})
        if key:
            headers["Idempotency-Key"] = key
        data = json.dumps(body).encode() if body is not None else None
        request = Request(urls[service] + path, data=data, headers=headers, method=method)
        with checked_open(local, request, status, f"Check {service}") as response:
            result = json.load(response, object_pairs_hook=unique_fields) if status != 204 else None
            if service == "playground":
                if response.headers.get_all("X-Correlation-ID") != [trace]:
                    raise ValueError("Wrong correlation ID")
                locations = ["/payments/" + result["id"]] if status == 201 else []
                if response.headers.get_all("Location", []) != locations:
                    raise ValueError("Unexpected Location header")
                if status == 201 and type(result.get("amount")) is not int:
                    raise ValueError("Expected integer payment amount")
            return result

    def journal(service):
        return send("/__admin/requests", 200, service=service)

    expected = {"customer": [], "bank": []}
    events = {"customer": [], "bank": []}
    notices = []
    payment_ids = set()

    def expect_calls(body, trace):
        expected["customer"].append(Call("GET", "/customers/" + body["customerId"], 200, trace))
        expected["bank"].append(Call("POST", "/authorizations", 200, trace, body))

    def check_creation(payment, body, decision, trace):
        payment_id = str(uuid.UUID(payment["id"]))
        if payment_id in payment_ids or payment != dict(body, id=payment_id, status=decision):
            raise ValueError(f"Expected a distinct {decision} payment")
        payment_ids.add(payment_id)
        expect_calls(body, trace)
        if decision == "AUTHORIZED":
            notices.append(Call("POST", "/notifications", 204, trace, {"paymentId": payment_id}))

    def observe(*payments):
        rows(query, customer, *payments)
        for service, calls in expected.items():
            ids = check_history(service, journal(service), calls)
            if ids[:len(events[service])] != events[service]:
                raise ValueError(f"{service} history was replaced")
            events[service] = ids

    customer, key = str(uuid.uuid4()), str(uuid.uuid4())
    body = {"customerId": customer, "amount": 1250, "currency": "BRL"}
    higher = dict(body, amount=9999)
    for service, match, reply in [
        ("customer", {"method": "GET", "url": "/customers/" + customer}, {"id": customer}),
        ("bank", {"method": "POST", "url": "/authorizations",
                  "bodyPatterns": [{"equalToJson": json.dumps(body)}]}, {"decision": "AUTHORIZED"}),
        ("bank", {"method": "POST", "url": "/authorizations",
                  "bodyPatterns": [{"equalToJson": json.dumps(higher)}]}, {"decision": "DECLINED"}),
    ]:
        stub = {"request": match, "response": {"status": 200, "jsonBody": reply}}
        send("/__admin/mappings", 201, stub, service=service)

    # Both roles need schema access, but neither may edit an existing decision.
    for role, forbidden in [("payment_reader", "INSERT"), ("payment_writer", "SELECT")]:
        if query(f"SELECT has_table_privilege('{role}', 'playground.payment_creations', "
                 f"'{forbidden}, UPDATE, DELETE, TRUNCATE, TRIGGER, REFERENCES')") != "f":
            raise ValueError(f"Excessive privileges for {role}")

    seed, unrelated = uuid.uuid4(), uuid.uuid4()
    query("INSERT INTO playground.payment_creations (id, customer_id, amount, currency, status) "
          f"VALUES ('{seed}', '{unrelated}', 42, 'BRL', 'DECLINED')", "postgres")
    observe()
    if send("/payments", 400, dict(body, amount=0), key=key) != {"code": "INVALID_AMOUNT"}:
        raise ValueError("Unexpected validation error")
    observe()
    check_history("notification", journal("notification"), [])

    trace = str(uuid.uuid4())
    first = send("/payments", 201, body, key=key, trace=trace)
    check_creation(first, body, "AUTHORIZED", trace)
    observe(first)
    trace = str(uuid.uuid4())
    declined = send("/payments", 201, higher, key=str(uuid.uuid4()), trace=trace)
    check_creation(declined, higher, "DECLINED", trace)
    observe(first, declined)
    if send("/payments", 201, body, key=key) != first:
        raise ValueError("Replay changed the payment")
    observe(first, declined)
    conflict = send("/payments", 409, higher, key=key)
    if conflict != {"code": "IDEMPOTENCY_CONFLICT"}:
        raise ValueError("Unexpected idempotency conflict")
    observe(first, declined)

    path = "/payments/" + first["id"]
    send(path, 200, {"description": "updated"}, method="PATCH")
    send(path + "/refund", 200, method="POST")
    send(path, 204, method="DELETE")
    if send("/payments", 201, body, key=key) != first or send("/payments", 200) != [declined]:
        raise ValueError("Replay changed or restored a deleted payment")
    observe(first, declined)

    # The bank succeeds, but the writer cannot insert. Restoring access must
    # not cause a second charge, another write or a notification on replay.
    failed_key, trace = str(uuid.uuid4()), str(uuid.uuid4())
    query("REVOKE INSERT ON playground.payment_creations FROM payment_writer", "postgres")
    failed = send("/payments", 503, body, key=failed_key, trace=trace)
    if failed != {"code": "PAYMENT_STORAGE_UNAVAILABLE"}:
        raise ValueError("Unexpected storage failure")
    expect_calls(body, trace)
    observe(first, declined)
    query("GRANT INSERT ON playground.payment_creations TO payment_writer", "postgres")
    replay = send("/payments", 503, body, key=failed_key)
    if replay != failed or send("/payments", 200) != [declined]:
        raise ValueError("Unexpected storage failure replay")
    observe(first, declined)

    concurrent_key = str(uuid.uuid4())
    traces = [str(uuid.uuid4()) for _ in range(8)]
    with ThreadPoolExecutor(max_workers=8) as workers:
        replies = list(workers.map(lambda t: send("/payments", 201, body, key=concurrent_key, trace=t), traces))
    second = replies[0]
    if any(reply != second for reply in replies):
        raise ValueError("Concurrent requests did not share a new payment")
    # Any one of the eight requests may have won the key reservation.
    headers = journal("customer")["requests"][0]["request"]["headers"]
    winner = {k.lower(): v for k, v in headers.items()}.get("x-correlation-id")
    if winner not in traces:
        raise ValueError("Expected one customer lookup from the concurrent requests")
    check_creation(second, body, "AUTHORIZED", winner)
    observe(first, declined, second)

    sample, trace = dict(higher, customerId=CUSTOMER), str(uuid.uuid4())
    decline = send("/payments", 201, sample, trace=trace)
    check_creation(decline, sample, "DECLINED", trace)
    rows(query, CUSTOMER, decline)
    rows(query, unrelated, {"id": str(seed), "amount": 42, "status": "DECLINED"})
    # Observe beyond the 500 ms delivery deadline, including any late forbidden dispatch.
    time.sleep(1)
    observe(first, declined, second)
    check_history("notification", journal("notification"), notices)


if __name__ == "__main__":
    run()
