"""Build and exercise a disposable Compose project without touching a running stack."""

import argparse
import json
import os
import subprocess
import time
import uuid
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener

CUSTOMER = "11111111-1111-4111-8111-111111111111"


def run(*, directory=None, image=None, expected_id=None):
    project = "payments-" + uuid.uuid4().hex
    env = dict(os.environ, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               NOTIFICATION_PORT="0", BANK_TIMEOUT="500ms", PLAYGROUND_TOKEN="smoke-example")

    files = ["-f", "compose.yaml", "-f", "compose.notifications.yaml"]
    override = None
    if image is not None:
        if not image:
            raise ValueError("expected a local Playground image")
        if expected_id is None:
            expected_id = subprocess.check_output(
                ["docker", "image", "inspect", "--format", "{{.Id}}", "--", image], text=True,
            ).strip()
        # Only the Playground is supplied locally. The mocks retain their pinned digests.
        files.extend(["-f", "-"])
        override = json.dumps({"services": {"playground": {"image": image, "pull_policy": "never"}}})

    def compose(*args, capture=False):
        return subprocess.run(
            ["docker", "compose", *files, "-p", project, *args],
            cwd=directory, env=env, input=override, stdout=subprocess.PIPE if capture else None,
            text=True, check=True,
        ).stdout

    try:
        compose("up", "--no-build" if image else "--build", "--wait", "--wait-timeout", "90")
        if image:
            container = compose("ps", "-q", "playground", capture=True).strip()
            running = subprocess.check_output(
                ["docker", "container", "inspect", "--format", "{{.Image}}", container], text=True,
            ).strip()
            if running != expected_id:
                raise ValueError("Compose started a different Playground image")
        urls = {name: "http://" + compose("port", name, "8080", capture=True).strip()
                for name in ("playground", "customer", "bank", "notification")}
        verify(urls, env["PLAYGROUND_TOKEN"])
    finally:
        # The caller owns a supplied image and removes it after any export.
        cleanup = [] if image else ["--rmi", "local"]
        compose("down", "--volumes", *cleanup)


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
            authorized_id = key
            trace = headers["X-Correlation-ID"]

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

    unavailable = dict(body, customerId="22222222-2222-4222-8222-222222222222")
    if send("/payments", 503, headers, unavailable) != {"code": "CUSTOMER_UNAVAILABLE"}:
        raise ValueError("Unexpected customer retry result")

    for service, count in [("customer", 5), ("bank", 2)]:
        calls = send("/__admin/requests", 200, service=service)["requests"]
        if len(calls) != count:
            raise ValueError(f"{service} received {len(calls)} calls, expected {count}")
        if service == "bank" and any(
            json.loads(call["request"]["body"])["customerId"] != CUSTOMER for call in calls
        ):
            raise ValueError("Unknown customer reached the bank")
    # Observe the whole window to catch late deliveries after replay or decline.
    deadline = time.monotonic() + 2
    while True:
        calls = send("/__admin/requests", 200, service="notification")["requests"]
        if len(calls) > 1:
            raise ValueError("Unexpected duplicate or forbidden notification")
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        time.sleep(min(remaining, 0.1))
    if len(calls) != 1:
        raise ValueError("Missing authorization notification")
    notice = calls[0]["request"]
    headers = {k.lower(): v for k, v in notice["headers"].items()}
    if (notice["method"] != "POST" or notice["url"] != "/notifications"
            or json.loads(notice["body"]) != {"paymentId": authorized_id}
            or headers.get("x-correlation-id") != trace or "authorization" in headers):
        raise ValueError("Unexpected notification request")
    print("Passed payments, replay, lifecycle, retries, notification and forbidden call checks.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", help="test an existing local Playground image by tag or digest")
    run(image=parser.parse_args().image)
