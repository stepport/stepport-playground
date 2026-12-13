"""Build and exercise a disposable Compose project without touching a running stack."""

import json
import os
import subprocess
import uuid
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener

CUSTOMER = "11111111-1111-4111-8111-111111111111"


def run():
    project = "payments-" + uuid.uuid4().hex
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               PLAYGROUND_TOKEN="smoke-example")

    def compose(*args, capture=False):
        return subprocess.run(
            ["docker", "compose", "-f", "compose.yaml", "-p", project, *args],
            env=env, stdout=subprocess.PIPE if capture else None, text=True, check=True
        ).stdout

    try:
        compose("up", "--build", "--wait", "--wait-timeout", "90")
        urls = {name: "http://" + compose("port", name, "8080", capture=True).strip()
                for name in ("playground", "customer", "bank")}
        verify(urls, env["PLAYGROUND_TOKEN"])
    finally:
        compose("down", "--volumes", "--rmi", "local")


def verify(urls, token):
    local = build_opener(ProxyHandler({}))

    def send(path, status, headers=None, body=None, service="playground", method=None):
        data = json.dumps(body).encode() if body else None
        req = Request(urls[service] + path, data=data, headers=headers or {}, method=method)
        try:
            response = local.open(req, timeout=5)
        except HTTPError as err:
            response = err
        with response:
            if response.status != status:
                code = json.load(response).get("code", "unknown")
                raise ValueError(f"{path} returned {response.status} ({code}), expected {status}")
            if status == 204:
                if response.read():
                    raise ValueError("Expected an empty response")
                return None
            return json.load(response)

    if send("/health", 200) != {"status": "UP"}:
        raise ValueError("Unexpected health response")

    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
    for amount, decision in [(1250, "AUTHORIZED"), (9999, "DECLINED")]:
        headers["X-Correlation-ID"] = str(uuid.uuid4())
        body = {"customerId": CUSTOMER, "amount": amount, "currency": "BRL"}
        keyed = {**headers, "Idempotency-Key": str(uuid.uuid4())}
        payment = send("/payments", 201, keyed, body)
        if send("/payments", 201, keyed, body) != payment:
            raise ValueError("Replay changed the original payment")
        key = str(uuid.UUID(payment["id"]))
        if payment != dict(body, id=key, status=decision):
            raise ValueError(f"Unexpected {decision} payment")
        if send("/payments/" + key, 200, headers) != payment:
            raise ValueError("Stored payment differs from response")

        if decision == "AUTHORIZED":
            selected = "/payments/" + key

    listing = send(f"/payments?customerId={CUSTOMER}&status=DECLINED&status=AUTHORIZED", 200, headers)
    if sorted(p["status"] for p in listing) != ["AUTHORIZED", "DECLINED"]:
        raise ValueError("Unexpected payment list after replay")
    changed = send(selected, 200, headers, {"description": "Order 714"}, method="PATCH")
    if changed.get("description") != "Order 714":
        raise ValueError("Description update failed")
    if send(selected + "/refund", 200, headers, method="POST")["status"] != "REFUNDED":
        raise ValueError("Refund failed")
    if send(selected + "/refund", 409, headers, method="POST")["code"] != "ALREADY_REFUNDED":
        raise ValueError("A second refund must fail")
    send(selected, 204, headers, method="DELETE")
    if send(selected, 404, headers)["code"] != "PAYMENT_NOT_FOUND":
        raise ValueError("Removed payment is still available")

    missing = dict(body, customerId=str(uuid.uuid4()))
    headers["X-Correlation-ID"] = str(uuid.uuid4())
    if send("/payments", 422, headers, missing) != {"code": "CUSTOMER_NOT_FOUND"}:
        raise ValueError("Unexpected unknown customer response")

    for service, count in [("customer", 3), ("bank", 2)]:
        calls = send("/__admin/requests", 200, service=service)["requests"]
        if len(calls) != count:
            raise ValueError(f"{service} received {len(calls)} calls, expected {count}")
        if service == "bank" and any(
            json.loads(call["request"]["body"])["customerId"] != CUSTOMER for call in calls
        ):
            raise ValueError("Unknown customer reached the bank")
    print("Passed health, authorization, decline, replay, lifecycle and forbidden bank call checks.")


if __name__ == "__main__":
    run()
