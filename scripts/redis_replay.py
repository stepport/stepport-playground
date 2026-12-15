"""Verify payment replay against an isolated Redis primary and HTTP mocks."""

import hashlib
import json
import os
import subprocess
import uuid
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener

from smoke import CUSTOMER


def run():
    run_id = str(uuid.uuid4())
    project = "payments-" + uuid.uuid4().hex
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               BANK_TIMEOUT="2s", PLAYGROUND_TOKEN=uuid.uuid4().hex,
               PLAYGROUND_REDIS_RUN_ID=run_id,
               PLAYGROUND_REDIS_WRITER_PASSWORD=uuid.uuid4().hex,
               PLAYGROUND_REDIS_READER_PASSWORD=uuid.uuid4().hex,
               PLAYGROUND_REDIS_FIXTURE_PASSWORD=uuid.uuid4().hex)

    def compose(*args, timeout=10, commands=None):
        return subprocess.run(
            ["docker", "compose", "-p", project, "-f", "compose.yaml",
             "-f", "compose.redis.yaml", *args],
            env=env, text=True, check=True, timeout=timeout, input=commands,
            stdout=subprocess.PIPE if commands or args[0] == "port" else None,
            stderr=subprocess.PIPE if commands else None,
        ).stdout

    def query(commands, role="reader"):
        # Pass only the variable name and ACL user on the command line. Redis
        # errors are returned as data so denials can be checked without logging.
        user = "fixture" if role == "fixture" else "payment_" + role
        client = (f'REDISCLI_AUTH="$PLAYGROUND_REDIS_{role.upper()}_PASSWORD" '
                  f'exec redis-cli --raw --user {user}')
        return compose("exec", "-T", "redis", "sh", "-c", client,
                       commands=commands + "\n").splitlines()

    try:
        compose("up", "--build", "--wait", "--wait-timeout", "90", timeout=300)
        urls = {name: "http://" + compose("port", name, "8080").strip()
                for name in ("playground", "customer", "bank")}
        verify(urls, env["PLAYGROUND_TOKEN"], run_id, query)
    finally:
        compose("down", "--volumes", "--rmi", "local", timeout=90)
    print("Verified Redis payment IDs, fixed expiry, replay, collisions and isolation.")


def observe(query, key):
    lines = query(f"MULTI\nGET {key}\nPEXPIRETIME {key}\nTIME\nEXEC")
    if len(lines) != 8 or lines[:4] != ["OK", "QUEUED", "QUEUED", "QUEUED"]:
        raise ValueError("Incomplete Redis observation")
    value, expiry, seconds, micros = lines[4:]
    if not (expiry == "-2" or expiry.isdecimal()) or not seconds.isdecimal() or not micros.isdecimal():
        raise ValueError("Invalid Redis deadline or time")
    return value, int(expiry), int(seconds) * 1000 + int(micros) // 1000


def verify(urls, token, run_id, query):
    local = build_opener(ProxyHandler({}))

    def send(service, path, status, body=None, *, key=None, trace=None):
        headers = {"Content-Type": "application/json"}
        if service == "playground":
            trace = trace or str(uuid.uuid4())
            headers.update({"Authorization": "Bearer " + token, "X-Correlation-ID": trace})
            if key:
                headers["Idempotency-Key"] = key
        data = json.dumps(body).encode() if body is not None else None
        try:
            response = local.open(Request(urls[service] + path, data, headers), timeout=5)
        except HTTPError as err:
            response = err
        with response:
            if response.status != status:
                raise ValueError(f"{service} returned {response.status}, expected {status}")
            result = json.load(response)
            if service == "playground":
                location = "/payments/" + result["id"] if status == 201 else None
                if (response.headers.get("X-Correlation-ID") != trace
                        or response.headers.get("Location") != location):
                    raise ValueError("Unexpected payment response headers")
            return result

    def redis_key(key, namespace=run_id):
        digest = hashlib.sha256(key.encode()).hexdigest()
        return f"playground:{namespace}:idempotency:{digest}"

    customer, key, trace = (str(uuid.uuid4()) for _ in range(3))
    body = {"customerId": customer, "amount": 1250, "currency": "BRL"}
    for service, match, reply in [
        ("customer", {"method": "GET", "url": "/customers/" + customer}, {"id": customer}),
        ("bank", {"method": "POST", "url": "/authorizations",
                  "bodyPatterns": [{"equalToJson": json.dumps(body)}]}, {"decision": "AUTHORIZED"}),
    ]:
        stub = {"request": match, "response": {"status": 200, "jsonBody": reply}}
        send(service, "/__admin/mappings", 201, stub)

    target = redis_key(key)
    sentinel = redis_key(key, str(uuid.uuid4()))
    if query(f"SET {sentinel} untouched NX", "fixture") != ["OK"]:
        raise ValueError("Cannot seed the unrelated entry")
    for role, command in [("reader", f"SET {target} unexpected"), ("writer", f"GET {target}"),
                          ("writer", f"SET {target} unexpected GET"),
                          ("reader", f"GET {sentinel}"), ("writer", f"SET {sentinel} changed")]:
        result = query(command, role)
        if not result or not result[0].startswith("NOPERM "):
            raise ValueError("Expected Redis ACL denial")

    value, deadline, before = observe(query, target)
    if value or deadline != -2:
        raise ValueError("Expected an unused payment key")
    first = send("playground", "/payments", 201, body, key=key, trace=trace)
    payment_id = str(uuid.UUID(first["id"]))
    if first != dict(body, id=payment_id, status="AUTHORIZED"):
        raise ValueError("Unexpected payment")
    value, expiry, now = observe(query, target)
    if value != payment_id or not before + 60000 <= expiry <= now + 60000 or expiry <= now:
        raise ValueError("Expected the payment ID with a fresh 60-second lifetime")

    def check_original():
        value, deadline, now = observe(query, target)
        if value != payment_id or deadline != expiry or deadline <= now:
            raise ValueError("Replay or conflict changed the payment ID or expiry")

    if send("playground", "/payments", 201, body, key=key) != first:
        raise ValueError("Replay changed the payment")
    check_original()
    error = send("playground", "/payments", 409, dict(body, amount=9999), key=key)
    if error != {"code": "IDEMPOTENCY_CONFLICT"}:
        raise ValueError("Unexpected conflict")
    check_original()

    # Move the owned test entry's deadline into the past without waiting a minute.
    if query(f"PEXPIREAT {target} 1", "fixture") != ["1"] or observe(query, target)[:2] != ("", -2):
        raise ValueError("Expected the test entry to expire")
    if send("playground", "/payments", 201, body, key=key) != first or observe(query, target)[:2] != ("", -2):
        raise ValueError("Expiry changed the payment or replay recreated the entry")
    for service, method, path in [("customer", "GET", "/customers/" + customer),
                                  ("bank", "POST", "/authorizations")]:
        journal = send(service, "/__admin/requests", 200)["requests"]
        if len(journal) != 1:
            raise ValueError(f"Expected one {service} call across all replays")
        call = journal[0]["request"]
        headers = {name.lower(): value for name, value in call["headers"].items()}
        if (call["method"] != method or call["url"] != path or headers.get("x-correlation-id") != trace
                or "authorization" in headers or service == "bank" and json.loads(call["body"]) != body):
            raise ValueError(f"Unexpected {service} request")

    blocked = str(uuid.uuid4())
    collision = redis_key(blocked)
    if query(f"SET {collision} original NX", "fixture") != ["OK"]:
        raise ValueError("Cannot seed the collision")
    for _ in range(2):
        error = send("playground", "/payments", 503, body, key=blocked)
        if error != {"code": "PAYMENT_STORAGE_UNAVAILABLE"}:
            raise ValueError("Unexpected collision response")
    if query(f"GET {collision}") != ["original"] or send("playground", "/payments", 200) != [first]:
        raise ValueError("A collision replaced the entry or published another payment")

    unkeyed = send("playground", "/payments", 201, body)
    if unkeyed == first or observe(query, redis_key(""))[:2] != ("", -2):
        raise ValueError("Unexpected record for an unkeyed payment")
    decline_key = str(uuid.uuid4())
    decline = send("playground", "/payments", 201, dict(body, customerId=CUSTOMER, amount=9999), key=decline_key)
    value, expiry, now = observe(query, redis_key(decline_key))
    if decline["status"] != "DECLINED" or value != decline["id"] or not now < expiry <= now + 60000:
        raise ValueError("Expected a temporary record for the declined payment")
    for service in ("customer", "bank"):
        if len(send(service, "/__admin/requests", 200)["requests"]) != 4:
            raise ValueError(f"Unexpected {service} call count")
    if query(f"GET {sentinel}", "fixture") != ["untouched"]:
        raise ValueError("Unrelated entry changed")


if __name__ == "__main__":
    run()
