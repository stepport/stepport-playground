"""Verify report snapshots against a disposable Redis primary and HTTP mocks."""

import json
import os
import re
import secrets
import subprocess
import time
import uuid
from urllib.request import Request

from redis_replay import observe
from smoke import (CUSTOMER, Call, check_history, checked_open, read_object,
                   report_body, smoke_opener)

TTL_SECONDS = 120
REQUIRED = {"access", "held", "snapshot", "repeat", "expiry", "automatic",
            "failed", "unreleased", "collision", "isolation", "unavailable"}


def run():
    project = "reports-" + uuid.uuid4().hex
    run_id = str(uuid.uuid4())
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               BANK_TIMEOUT="2s", PLAYGROUND_TOKEN=secrets.token_hex(24),
               PLAYGROUND_REPORT_REDIS_RUN_ID=run_id,
               PLAYGROUND_REPORT_REDIS_TTL_SECONDS=str(TTL_SECONDS),
               PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD=secrets.token_hex(24),
               PLAYGROUND_REPORT_REDIS_READER_PASSWORD=secrets.token_hex(24),
               PLAYGROUND_REPORT_REDIS_FIXTURE_PASSWORD=secrets.token_hex(24))

    def compose(*args, timeout=10, commands=None):
        return subprocess.run(
            ["docker", "compose", "-p", project, "-f", "compose.yaml",
             "-f", "compose.redis-reports.yaml", *args],
            env=env, text=True, check=True, timeout=timeout, input=commands,
            stdout=subprocess.PIPE if commands or args[0] == "port" else None,
            stderr=subprocess.PIPE if commands else None,
        ).stdout

    def query(commands, role="reader"):
        # Only the variable name and ACL user appear in the command line.
        user = "fixture" if role == "fixture" else "report_" + role
        client = (f'REDISCLI_AUTH="$PLAYGROUND_REPORT_REDIS_{role.upper()}_PASSWORD" '
                  f'exec redis-cli --raw --user {user}')
        return compose("exec", "-T", "redis", "sh", "-c", client,
                       commands=commands + "\n").splitlines()

    def stop_redis():
        compose("stop", "--timeout", "5", "redis", timeout=20)

    try:
        compose("up", "--build", "--wait", "--wait-timeout", "90", timeout=300)
        urls = {name: "http://" + compose("port", name, "8080").strip()
                for name in ("playground", "customer", "bank")}
        if verify(urls, env["PLAYGROUND_TOKEN"], run_id, query, stop_redis) != REQUIRED:
            raise ValueError("Incomplete Redis report checks")
    finally:
        compose("down", "--volumes", "--rmi", "local", timeout=90)
    print("Verified submission counts 2 and 3, fixed expiry, failed and unreleased reports, and isolation.")


def check_access(query, run_id):
    target = f"playground:{run_id}:reports:probe"
    sentinel = f"playground:{uuid.uuid4()}:reports:probe"
    replay = f"playground:{run_id}:idempotency:" + "0" * 64
    if query(f"SET {sentinel} untouched NX", "fixture") != ["OK"]:
        raise ValueError("Cannot seed the unrelated entry")
    for role, command in [
        ("reader", f"SET {target} unexpected"), ("writer", f"GET {target}"),
        ("writer", f"SET {target} unexpected GET"),
        ("reader", f"GET {sentinel}"), ("writer", f"SET {sentinel} changed"),
        ("reader", f"GET {replay}"), ("writer", f"SET {replay} changed"),
    ]:
        reply = query(command, role)
        if not reply or not reply[0].startswith("NOPERM ") or any(reply[1:]):
            raise ValueError(f"Expected Redis {role} ACL denial")
    return sentinel


def missing(query, key):
    value, expiry, now = observe(query, key)
    if value != "" or expiry != -2:
        raise ValueError("Expected an absent report")
    return now


def check_result(result, expected):
    if result != expected or "count" in result and type(result["count"]) is not int:
        raise ValueError("Unexpected report result")


def snapshot(query, key, expected, before, original=None):
    value, expiry, now = observe(query, key)
    check_result(read_object(value.encode()), expected)
    lifetime = TTL_SECONDS * 1000
    if not before + lifetime <= expiry <= now + lifetime or expiry <= now:
        raise ValueError("Expected a fresh report expiry")
    if original is not None and (value, expiry) != original:
        raise ValueError("Status access changed the report or its absolute expiry")
    return value, expiry


def poll(send, job, expected, *, timeout=3):
    deadline = time.monotonic() + timeout
    while (remaining := deadline - time.monotonic()) > 0:
        result = send("GET", "/reports/" + job, 200, timeout=remaining)
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        if result != {"id": job, "status": "PENDING"}:
            check_result(result, expected)
            return
        time.sleep(min(0.05, remaining))
    raise ValueError("Report did not finish before the deadline")


def check_failed_job(send, query, prefix, mode):
    pending = send("POST", "/reports?mode=" + mode, 202)
    job = pending["id"]
    path = "/reports/" + job
    if mode == "hold":
        check_result(send("GET", path, 200), pending)
        missing(query, prefix + job)
    # Only the service can end this hold. Give its six-second timer
    # the same three seconds of polling headroom as a released job.
    poll(send, job, {"id": job, "status": "FAILED"}, timeout=9 if mode == "hold" else 3)
    missing(query, prefix + job)
    check_result(send("PUT", path, 409), {"code": "REPORT_NOT_PENDING"})
    missing(query, prefix + job)


def verify(urls, token, run_id, query, stop_redis):
    local = smoke_opener()
    cases = set()
    jobs = set()
    payments = set()
    calls = {"customer": [], "bank": []}
    prefix = f"playground:{run_id}:reports:"

    def send(method, path, status, *, body=None, trace=None, timeout=5):
        trace = trace or str(uuid.uuid4())
        headers = {"Authorization": "Bearer " + token, "X-Correlation-ID": trace}
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        request = Request(urls["playground"] + path, data, headers, method=method)
        with checked_open(local, request, status, "Check reports", timeout=timeout) as response:
            if response.headers.get_all("X-Correlation-ID") != [trace]:
                raise ValueError("Unexpected correlation ID")
            if status == 204:
                if response.read(1):
                    raise ValueError("Expected an empty release response")
                return
            result = report_body(response)
            if status == 202:
                job = result.get("id")
                if (not isinstance(job, str) or not re.fullmatch(r"[A-Za-z0-9_-]{1,64}", job)
                        or job in jobs or result != {"id": job, "status": "PENDING"}
                        or response.headers.get_all("Location") != ["/reports/" + job]):
                    raise ValueError("Invalid report submission or Location")
                jobs.add(job)
            return result

    def seed(amount, decision):
        trace = str(uuid.uuid4())
        body = {"customerId": CUSTOMER, "amount": amount, "currency": "BRL"}
        payment = send("POST", "/payments", 201, body=body, trace=trace)
        payment_id = str(uuid.UUID(payment["id"]))
        if payment_id in payments or payment != dict(body, id=payment_id, status=decision):
            raise ValueError("Unexpected payment")
        payments.add(payment_id)
        calls["customer"].append(Call("GET", "/customers/" + CUSTOMER, 200, trace))
        calls["bank"].append(Call("POST", "/authorizations", 200, trace, body))

    def history():
        ids = []
        for service, expected in calls.items():
            request = Request(urls[service] + "/__admin/requests")
            with checked_open(local, request, 200, "Read mock journal") as response:
                ids.append(check_history(service, json.load(response), expected))
        return ids

    sentinel = check_access(query, run_id)
    cases.add("access")
    seed(1250, "AUTHORIZED")
    seed(9999, "DECLINED")
    pending = send("POST", "/reports?mode=hold", 202)
    job = pending["id"]
    path, key = "/reports/" + job, prefix + job
    expected = {"id": job, "status": "COMPLETED", "count": len(payments)}
    check_result(send("GET", path, 200), pending)
    missing(query, key)
    seed(2000, "AUTHORIZED")
    journals = history()
    check_result(send("GET", path, 200), pending)
    before = missing(query, key)
    cases.add("held")
    send("PUT", path, 204)
    poll(send, job, expected)
    original = snapshot(query, key, expected, before)
    cases.add("snapshot")

    for method, status in [("GET", 200), ("GET", 200), ("PUT", 409)]:
        result = send(method, path, status)
        check_result(result, expected if method == "GET" else {"code": "REPORT_NOT_PENDING"})
        snapshot(query, key, expected, before, original)
    cases.add("repeat")

    # Check both live snapshots before the fixture expires either one.
    before_auto = observe(query, key)[2]
    automatic = send("POST", "/reports", 202)["id"]
    current = {"id": automatic, "status": "COMPLETED", "count": len(payments)}
    poll(send, automatic, current)
    latest = snapshot(query, prefix + automatic, current, before_auto)
    check_result(send("GET", path, 200), expected)
    snapshot(query, key, expected, before, original)
    cases.add("automatic")

    if query(f"PEXPIREAT {key} 1", "fixture") != ["1"]:
        raise ValueError("Could not expire the owned report")
    missing(query, key)
    check_result(send("GET", path, 200), expected)
    check_result(send("PUT", path, 409), {"code": "REPORT_NOT_PENDING"})
    missing(query, key)
    cases.add("expiry")

    check_failed_job(send, query, prefix, "fail")
    cases.add("failed")
    check_failed_job(send, query, prefix, "hold")
    cases.add("unreleased")

    blocked = send("POST", "/reports?mode=hold", 202)["id"]
    if query(f"SET {prefix}{blocked} original NX", "fixture") != ["OK"]:
        raise ValueError("Cannot seed the collision")
    send("PUT", "/reports/" + blocked, 204)
    poll(send, blocked, {"id": blocked, "status": "FAILED"})
    if query(f"GET {prefix}{blocked}") != ["original"]:
        raise ValueError("Report replaced a pre-existing entry")
    cases.add("collision")

    check_result(send("GET", "/reports/" + automatic, 200), current)
    snapshot(query, prefix + automatic, current, before_auto, latest)
    if query(f"GET {sentinel}", "fixture") != ["untouched"] or history() != journals:
        raise ValueError("Report activity changed unrelated data or dependency calls")
    cases.add("isolation")

    # A stopped service must fail a previously successful read, never look absent.
    stop_redis()
    try:
        observe(query, prefix + automatic)
    except subprocess.CalledProcessError:
        check_result(send("GET", "/reports/" + automatic, 200), current)
        if history() != journals:
            raise ValueError("Status access changed dependency calls")
        cases.add("unavailable")
    return cases


if __name__ == "__main__":
    run()
