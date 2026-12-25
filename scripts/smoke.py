"""Build and exercise a disposable Compose project without touching a running stack."""

import argparse
import gzip
import hashlib
import json
import os
import re
import subprocess
import time
import uuid
from http.client import IncompleteRead
from typing import NamedTuple
from urllib.error import HTTPError
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

CUSTOMER = "11111111-1111-4111-8111-111111111111"
UNAVAILABLE = "22222222-2222-4222-8222-222222222222"
RECOVERING = "33333333-3333-4333-8333-333333333333"
MISSING = "44444444-4444-4444-8444-444444444444"

# Diagnostics may print these templates, never the URL or its parameters.
ROUTES = (
    "/health", "/payments", "/payments/{id}", "/payments/{id}/refund",
    "/payments/{id}/attachments", "/reports", "/reports/{id}", "/__admin/requests",
    "/test/receipt/{profile}", "/test/binary/{profile}", "/test/exports/{scope}",
    "/test/progress/{scope}", "/test/rabbitmq/commands/{id}", "/test/rabbitmq/commands/{id}/fault",
)
ERROR_BODY_LIMIT = 4096
ERROR_CODES = {
    "ALREADY_REFUNDED", "ALREADY_RELEASED", "BANK_TIMEOUT", "CORS_FORBIDDEN",
    "CUSTOMER_NOT_FOUND", "CUSTOMER_TIMEOUT", "CUSTOMER_UNAVAILABLE", "IDEMPOTENCY_CONFLICT",
    "INVALID_AMOUNT", "INVALID_BANK_RESPONSE", "INVALID_CURSOR", "INVALID_CUSTOMER_RESPONSE",
    "INVALID_REQUEST", "MISSING_CORRELATION_ID", "NOT_ACCEPTABLE", "NOT_AUTHORIZED",
    "PAYMENT_NOT_FOUND", "PAYMENT_STORAGE_UNAVAILABLE", "PRECONDITION_FAILED", "REPORT_LIMIT",
    "REPORT_NOT_FOUND", "REPORT_NOT_PENDING", "SCOPE_IN_USE", "SCOPE_NOT_FOUND", "STREAM_LIMIT",
    "UNAUTHORIZED", "UNKNOWN_EVENT_ID", "UNSUPPORTED_ENCODING", "UNSUPPORTED_MEDIA_TYPE",
    "UPLOAD_TOO_LARGE",
}


class Call(NamedTuple):
    method: str
    path: str
    status: int
    trace: str
    body: dict | None = None


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("Duplicate JSON field")
    return fields


class NoRedirect(HTTPRedirectHandler):
    # Surface the original status without parsing the redirect target,
    # replaying a request or forwarding credentials.
    def http_error_302(self, req, fp, code, msg, headers):
        raise HTTPError(req.full_url, code, msg, headers, fp)

    http_error_301 = http_error_303 = http_error_307 = http_error_308 = http_error_302


def smoke_opener():
    return build_opener(ProxyHandler({}), NoRedirect())


def route_template(request):
    path = request.selector.partition("?")[0].split("/")
    for template in ROUTES:
        parts = template.split("/")
        if len(parts) == len(path) and all(
                part.startswith("{") or part == value for part, value in zip(parts, path)):
            return template
    return "<unknown route>"


def error_code(response):
    """Read only a bounded diagnostic hint. The HTTP status is already known."""
    def invalid_constant(_):
        raise ValueError("Invalid JSON constant")

    try:
        with response:
            data = response.read(ERROR_BODY_LIMIT + 1)
        if len(data) > ERROR_BODY_LIMIT:
            return None
        body = json.loads(data.decode("utf-8"), object_pairs_hook=unique_fields,
                          parse_constant=invalid_constant)
    except Exception:
        # Even read/close failures can carry sensitive data. Discard their entire
        # exception chain before raising the original status mismatch.
        return None
    code = body.get("code") if isinstance(body, dict) else None
    return code if isinstance(code, str) and code in ERROR_CODES else None


def checked_open(local, request, expected, operation, *, timeout=5):
    """Return the live response on success. Operations are fixed labels from the smoke test."""
    try:
        response = local.open(request, timeout=timeout)
    except HTTPError as error:
        # urllib also uses HTTPError for some expected replies, including 304.
        response = error
    if response.status == expected:
        return response
    observed = response.status
    code = error_code(response)
    hint = f" ({code})" if code else ""
    raise ValueError(f"{operation} ({request.get_method()} {route_template(request)}) "
                     f"expected HTTP {expected}, got {observed}{hint}")


def check_history(service, journal, expected):
    """Check the entire unfiltered journal, including calls that missed a mapping."""
    events = journal["requests"]
    if journal.get("requestJournalDisabled") or journal["meta"]["total"] != len(events):
        raise ValueError(f"Incomplete {service} journal")
    if len(events) != len(expected):
        raise ValueError(f"{service} received {len(events)} calls, expected {len(expected)}")

    # WireMock lists the newest event first. Compare order within one provider only.
    ids = []
    for index, (event, want) in enumerate(zip(reversed(events), expected), 1):
        where = f"{service} call {index}"
        if not event.get("id") or event["id"] in ids:
            raise ValueError(f"{where}: missing or duplicate event ID")
        ids.append(event["id"])
        if event.get("wasMatched") is not True or not (event.get("stubMapping") or {}).get("id"):
            raise ValueError(f"{where}: unmatched request")
        if (event["responseDefinition"]["status"] != want.status
                or event["response"]["status"] != want.status):
            raise ValueError(f"{where}: expected status {want.status}")
        request = event["request"]
        if request["method"] != want.method or request["url"] != want.path:
            raise ValueError(f"{where}: unexpected method or path")
        headers = {name.lower(): value for name, value in request["headers"].items()}
        if "authorization" in headers or "idempotency-key" in headers:
            raise ValueError(f"{where}: forwarded private header")
        if (len(headers) != len(request["headers"])
                or headers.get("x-correlation-id") != want.trace):
            raise ValueError(f"{where}: unexpected correlation ID or ambiguous headers")
        if want.body is None:
            if request.get("body"):
                raise ValueError(f"{where}: unexpected request body")
        else:
            try:
                body = json.loads(request["body"], object_pairs_hook=unique_fields)
            except (TypeError, ValueError):
                raise ValueError(f"{where}: invalid JSON request") from None
            if (headers.get("content-type") != "application/json" or body != want.body
                    or ("amount" in want.body and type(body["amount"]) is not int)):
                raise ValueError(f"{where}: unexpected JSON request")
    return ids


def check_receipts(local, base, token):
    """Verify actual payload bytes separately from the declared length."""
    for profile, expected, length in [
        ("fixed", b"PAID", "4"),
        ("empty", b"", "0"),
        ("utf8", b"caf\xc3\xa9", "5"),
        ("slow-headers", b"PAID", "4"),
        ("slow-body", b"PAID", "4"),
        ("streamed", b"PAID", None),
    ]:
        trace = str(uuid.uuid4())
        headers = {"Authorization": "Bearer " + token, "X-Correlation-ID": trace}
        req = Request(base + "/test/receipt/" + profile, headers=headers)
        start = time.monotonic()
        with checked_open(local, req, 200, f"Measure {profile} receipt") as response:
            received_headers = time.monotonic()
            if (response.headers.get("X-Correlation-ID") != trace
                    or response.headers.get("Content-Type") != "text/plain; charset=utf-8"
                    or response.headers.get("Content-Length") != length):
                raise ValueError(f"Unexpected {profile} receipt status or headers")
            first = response.read(1)
            received_first = time.monotonic()
            if first + response.read(len(expected) + 1) != expected:
                raise ValueError(f"Expected {len(expected)} specific bytes for {profile} receipt")
            # Allow 200 ms of the 400 ms pause for scheduling and local forwarding.
            if ((profile == "slow-headers" and received_headers - start < 0.2)
                    or (profile == "slow-body" and received_first - received_headers < 0.2)
                    or (profile == "streamed" and time.monotonic() - received_first < 0.2)):
                raise ValueError(f"Missing pause for {profile} receipt")


def check_interruptions(local, base, token):
    """Require failures at specific stages of an HTTP/1.1 exchange."""
    def receipt(profile, timeout=5):
        headers = {"Authorization": "Bearer " + token, "X-Correlation-ID": str(uuid.uuid4())}
        req = Request(base + "/test/receipt/" + profile, headers=headers)
        return checked_open(local, req, 200, f"Check {profile} receipt", timeout=timeout)

    for profile, expected in [("disconnect", ConnectionResetError), ("stall-headers", TimeoutError)]:
        try:
            with receipt(profile, timeout=1):
                raise ValueError(f"Unexpected headers for {profile}")
        except expected:
            pass

    with receipt("truncated") as response:
        if (response.headers.get("Content-Length") != "4"
                or "Transfer-Encoding" in response.headers):
            raise ValueError("Missing declared length on truncated receipt")
        try:
            # Read exactly the declared length so http.client reports a short body.
            response.read()
        except IncompleteRead as err:
            if err.partial != b"PA" or err.expected != 2:
                raise ValueError("Unexpected receipt prefix or missing byte count") from None
        else:
            raise ValueError("Expected an incomplete receipt")

    for profile, prefix in [("stall-body", b""), ("stall-prefix", b"PA")]:
        with receipt(profile, timeout=1) as response:
            if (response.headers.get("Content-Length") != "4"
                    or response.read(len(prefix)) != prefix):
                raise ValueError(f"Unexpected headers or prefix for {profile}")
            try:
                response.read(1)
            except TimeoutError:
                pass
            else:
                raise ValueError(f"Expected a blocked read for {profile}")

    with receipt("fixed") as response:
        if response.read(5) != b"PAID":
            raise ValueError("Receipt failed after interruption")


def check_exports(local, base, headers, send):
    path = "/test/exports/" + str(uuid.uuid4())
    request = Request(base + path + "?format=ndjson&gate=true", headers=headers)
    with checked_open(local, request, 200, "Read export", timeout=3) as response:
        first = response.readline(256)
        if first != '{"id":"pay-1","status":"AUTHORIZED","label":"café"}\r\n'.encode():
            raise ValueError("Missing first payment record before release")
        send("Release export", path, 204, headers, method="PUT")
        tail = response.read(512).splitlines()
        if [json.loads(row)["id"] for row in tail] != ["pay-2", "pay-3"]:
            raise ValueError("Unexpected records after release")

    request = Request(base + "/test/binary/receipt", headers={**headers, "Accept-Encoding": "gzip"})
    with checked_open(local, request, 200, "Download receipt", timeout=3) as response:
        if response.headers.get("Content-Encoding") != "gzip":
            raise ValueError("Expected a compressed receipt")
        with gzip.GzipFile(fileobj=response) as decoded:
            block = bytes(range(256)) * 128
            for _ in range(64):
                if decoded.read(len(block)) != block:
                    raise ValueError("Unexpected receipt bytes")
            if decoded.read(1):
                raise ValueError("Oversized receipt")


def check_attachment(local, base, headers, payment):
    note, file = b"test", b"\xff\x00\x80"
    data = (b'--upload\r\nContent-Disposition: form-data; name="note"\r\n\r\n' + note
            + b'\r\n--upload\r\nContent-Disposition: form-data; name="file"; filename="demo.bin"\r\n'
            + b'Content-Type: application/octet-stream\r\n\r\n' + file + b'\r\n--upload--\r\n')
    req = Request(base + payment + "/attachments", data=iter([data[:32], data[32:]]),
                  headers={**headers, "Content-Type": "multipart/form-data; boundary=upload"})
    with checked_open(local, req, 200, "Upload attachment", timeout=3) as response:
        if json.load(response) != {"parts": [
            {"name": "note", "type": "text/plain", "size": 4, "sha256": hashlib.sha256(note).hexdigest()},
            {"name": "file", "type": "application/octet-stream", "size": 3, "sha256": hashlib.sha256(file).hexdigest()},
        ]}:
            raise ValueError("Unexpected upload receipt")


def read_object(data):
    """Decode a small JSON object without exposing parser errors or input."""
    try:
        value = json.loads(data.decode("utf-8"), object_pairs_hook=unique_fields)
    except (ValueError, RecursionError):
        value = None
    if not isinstance(value, dict):
        raise ValueError("Expected a valid JSON object")
    return value


def progress_heartbeat(events):
    marker = b": heartbeat\n\n"
    if events.headers.get("Content-Type") != "text/event-stream" or events.read(len(marker)) != marker:
        raise ValueError("Missing payment stream heartbeat")


def progress_event(events, scope, number, status):
    """Read one complete payment event, leaving the next event untouched."""
    fields, data = {}, []
    remaining = 256
    while True:
        line = events.readline(remaining)
        remaining -= len(line)
        if remaining <= 0 or not line.endswith(b"\n"):
            raise ValueError("Incomplete or oversized payment event")
        # The fixture uses LF only. A CR can end an SSE line even where
        # the JSON decoder would accept it as whitespace.
        if b"\r" in line:
            raise ValueError("Unexpected carriage return in payment event")
        if line == b"\n":
            break
        key, separator, value = line[:-1].partition(b": ")
        if not separator or key not in (b"event", b"id", b"data") or key in fields:
            raise ValueError("Malformed payment event")
        if key == b"data":
            data.append(value)
        else:
            fields[key] = value

    observed = fields.get(b"id")
    if observed != f"{scope}-{number}".encode():
        raise ValueError("Missing or out-of-sequence payment event ID")
    if (fields.get(b"event") != b"payment" or len(data) != 2
            or read_object(b"\n".join(data)) != {"status": status, "label": "café"}):
        raise ValueError("Unexpected payment event")
    return observed.decode("ascii")


def check_progress(local, base, headers, send, history, expected):
    scope = str(uuid.uuid4())
    path = "/test/progress/" + scope
    headers = {**headers, "X-Correlation-ID": scope}
    body = {"customerId": CUSTOMER, "amount": 9999, "currency": "BRL"}
    if send("Prepare progress", path, 201, headers, body) != {"status": "PENDING"}:
        raise ValueError("Missing pending state")
    request = Request(base + path, headers=headers)
    with checked_open(local, request, 200, "Read progress", timeout=3) as events:
        progress_heartbeat(events)
        pending = progress_event(events, scope, 1, "PENDING")
    history("customer")
    history("bank")
    resumed = Request(base + path, headers={**headers, "Last-Event-ID": pending})
    with checked_open(local, resumed, 200, "Resume progress", timeout=3) as events:
        progress_heartbeat(events)
        if send("Release payment", path, 201, headers, method="PUT")["status"] != "DECLINED":
            raise ValueError("Unexpected payment decision")
        progress_event(events, scope, 2, "PROCESSING")
        terminal = progress_event(events, scope, 3, "DECLINED")
        # The fixture deliberately ends with one unterminated data line.
        tail = b"data: incomplete\n"
        if events.read(len(tail) + 1) != tail:
            raise ValueError("Unexpected data after the terminal payment event")
    finished = Request(base + path, headers={**headers, "Last-Event-ID": terminal})
    with checked_open(local, finished, 204, "Resume terminal progress", timeout=3) as response:
        if response.read(1):
            raise ValueError("Expected an empty terminal response")
    expected["customer"].append(Call("GET", "/customers/" + CUSTOMER, 200, scope))
    expected["bank"].append(Call("POST", "/authorizations", 200, scope, body))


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


def report_body(response):
    data = response.read(1025)
    if len(data) > 1024:
        raise ValueError("Oversized report response")
    return read_object(data)


def check_report(local, base, headers):
    """Submit once, then follow only the validated same-service Location."""
    submit = Request(base + "/reports?mode=hold", headers=headers, method="POST")
    with checked_open(local, submit, 202, "Submit report") as response:
        locations = response.headers.get_all("Location", [])
        pending = report_body(response)
    job = pending.get("id")
    if (not isinstance(job, str) or not re.fullmatch(r"[A-Za-z0-9_-]{1,64}", job)
            or locations != ["/reports/" + job] or pending != {"id": job, "status": "PENDING"}):
        raise ValueError("Invalid report Location or pending report")

    target = base + locations[0]
    with checked_open(local, Request(target, headers=headers), 200, "Check pending report") as response:
        if report_body(response) != pending:
            raise ValueError("Report changed before release")
    release = Request(target, headers=headers, method="PUT")
    with checked_open(local, release, 204, "Release report") as response:
        if response.read(1):
            raise ValueError("Expected an empty report release response")

    deadline = time.monotonic() + 2
    while (remaining := deadline - time.monotonic()) > 0:
        poll = Request(target, headers=headers)
        with checked_open(local, poll, 200, "Poll report", timeout=remaining) as response:
            result = report_body(response)
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        if result != pending:
            count = result.get("count")
            if (type(count) is not int or count < 0
                    or result != {"id": job, "status": "COMPLETED", "count": count}):
                raise ValueError("Unexpected report result")
            return count
        time.sleep(min(0.01, remaining))
    raise ValueError("Report did not complete before the deadline")


def check_semantics(local, base, headers, send, selected, listing):
    with checked_open(local, Request(base + selected, headers=headers), 200, "Read validator") as res:
        tag = res.headers["ETag"]
        data = res.read()
        if tag != '"' + hashlib.sha256(data).hexdigest() + '"' or res.headers["Vary"] != "Accept":
            raise ValueError("Invalid payment validator")
    head = Request(base + selected, headers=headers, method="HEAD")
    with checked_open(local, head, 200, "Check metadata") as res:
        if res.headers["ETag"] != tag or res.read() or int(res.headers["Content-Length"]) != len(data):
            raise ValueError("HEAD and GET differ")
    send("Revalidate payment", selected, 304, {**headers, "If-None-Match": tag})
    summary = send("Read summary", selected, 200, {**headers, "Accept": "application/vnd.stepport.summary+json"})
    if summary != {"id": selected.split("/")[-1], "status": "AUTHORIZED"}:
        raise ValueError("Unexpected summary")
    for origin, expected in [("https://client.example", 204), ("https://other.example", 403)]:
        send("Check preflight", selected, expected, {"Origin": origin, "Access-Control-Request-Method": "GET"},
             method="OPTIONS")

    query = f"/payments?limit=1&customerId={CUSTOMER}&status=DECLINED&status=AUTHORIZED"
    first = send("Read first page", query, 200, headers)
    second = send("Read next page", query + "&cursor=" + first["nextCursor"], 200, headers)
    if first["items"] + second["items"] != listing or len(first["items"]) != 1 or second["nextCursor"] != "":
        raise ValueError("Paged payments differ from the original list")

    if check_report(local, base, headers) != 3:
        raise ValueError("Missing payment snapshot")

    conditional = {**headers, "If-Match": tag}
    send("Update payment", selected, 200, conditional, {"description": "Winner"}, method="PATCH")
    send("Reject stale edit", selected, 412, conditional, {"description": "Stale"}, method="PATCH")
    if send("Read winning edit", selected, 200, {**headers, "If-None-Match": tag})["description"] != "Winner":
        raise ValueError("Stale PATCH replaced current data")


def check_exhaustion(headers, send, history, expected):
    """Start with empty journals and store, before the successful payment cases."""
    body = {"customerId": UNAVAILABLE, "amount": 1250, "currency": "BRL"}
    key = str(uuid.uuid4())
    customer_ids = []

    def observe():
        if send("List payments after lookup failure", "/payments", 200,
                {**headers, "X-Correlation-ID": str(uuid.uuid4())}) != []:
            raise ValueError("Customer failure stored a payment")
        ids = history("customer")
        if ids[:len(customer_ids)] != customer_ids:
            raise ValueError("Customer failure history was replaced")
        history("bank")
        history("notification")
        return ids

    for operation in ("Exhaust customer retries", "Repeat after customer failure"):
        trace = str(uuid.uuid4())
        keyed = {**headers, "Idempotency-Key": key, "X-Correlation-ID": trace}
        if send(operation, "/payments", 503, keyed, body) != {"code": "CUSTOMER_UNAVAILABLE"}:
            raise ValueError("Expected CUSTOMER_UNAVAILABLE")
        lookup = Call("GET", "/customers/" + UNAVAILABLE, 503, trace)
        expected["customer"].extend((lookup, lookup))
        # Verify the first pair before the next submission can add any calls.
        customer_ids = observe()

    # The journals retain even unmatched calls throughout the quiet period.
    time.sleep(2)
    observe()


def verify(urls, token):
    local = smoke_opener()

    def send(operation, path, status, headers=None, body=None, service="playground", method=None):
        data = json.dumps(body).encode() if body else None
        req = Request(urls[service] + path, data=data, headers=headers or {}, method=method)
        with checked_open(local, req, status, operation) as response:
            if status in (204, 304):
                if response.read():
                    raise ValueError("Expected an empty response")
                return None
            return json.load(response)

    expected = {"customer": [], "bank": [], "notification": []}

    def history(service):
        journal = send(f"Read {service} journal", "/__admin/requests", 200, service=service)
        return check_history(service, journal, expected[service])

    if send("Check health", "/health", 200) != {"status": "UP"}:
        raise ValueError("Unexpected health response")

    # The default profile must expose neither the command evidence nor fault controls.
    command = urls["playground"] + "/test/rabbitmq/commands/" + str(uuid.uuid4())
    for method, url in (("GET", command), ("POST", command + "/fault")):
        with checked_open(local, Request(url, method=method), 404, "Check absent broker control"):
            pass

    check_receipts(local, urls["playground"], token)
    check_interruptions(local, urls["playground"], token)
    check_exports(local, urls["playground"], {"Authorization": "Bearer " + token,
                                           "X-Correlation-ID": str(uuid.uuid4())}, send)
    for service in expected:
        history(service)

    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
    check_exhaustion(headers, send, history, expected)
    for customer, amount, decision, lookups in [
        (RECOVERING, 1250, "AUTHORIZED", [503, 200]),
        (CUSTOMER, 1250, "AUTHORIZED", [200]),
        (CUSTOMER, 9999, "DECLINED", [200]),
    ]:
        trace = headers["X-Correlation-ID"] = str(uuid.uuid4())
        body = {"customerId": customer, "amount": amount, "currency": "BRL"}
        keyed = {**headers, "Idempotency-Key": str(uuid.uuid4())}
        payment = send("Create payment", "/payments", 201, keyed, body)
        key = str(uuid.UUID(payment["id"]))
        if payment != dict(body, id=key, status=decision):
            raise ValueError(f"Unexpected {decision} payment")
        for status in lookups:
            expected["customer"].append(Call("GET", "/customers/" + customer, status, trace))
        expected["bank"].append(Call("POST", "/authorizations", 200, trace, body))
        if decision == "AUTHORIZED":
            expected["notification"].append(Call("POST", "/notifications", 204, trace, {"paymentId": key}))

        before = history("customer"), history("bank")
        keyed["X-Correlation-ID"] = str(uuid.uuid4())
        if send("Replay payment", "/payments", 201, keyed, body) != payment:
            raise ValueError("Replay changed the original payment")
        if (history("customer"), history("bank")) != before:
            raise ValueError("Replay replaced customer or bank events")
        if send("Retrieve payment", "/payments/" + key, 200, headers) != payment:
            raise ValueError("Stored payment differs from response")

        if customer == RECOVERING:
            # The disposable journals retain all calls. Read after the full window
            # before starting another authorization that can send a notification.
            time.sleep(2)
            history("notification")
            if send("Check recovered payment", f"/payments?customerId={customer}", 200, headers) != [payment]:
                raise ValueError("Expected one recovered payment after replay")
        elif decision == "AUTHORIZED":
            selected = "/payments/" + key

    listing = send("List payments", f"/payments?customerId={CUSTOMER}&status=DECLINED&status=AUTHORIZED", 200, headers)
    if sorted(p["status"] for p in listing) != ["AUTHORIZED", "DECLINED"]:
        raise ValueError("Unexpected payment list after replay")
    check_semantics(local, urls["playground"], headers, send, selected, listing)
    check_attachment(local, urls["playground"], headers, selected)
    check_progress(local, urls["playground"], headers, send, history, expected)
    changed = send("Edit description", selected, 200, headers, {"description": "Order 714"}, method="PATCH")
    if changed.get("description") != "Order 714":
        raise ValueError("Description update failed")
    before = history("customer"), history("bank")
    refunded = dict(changed, status="REFUNDED")
    if send("Refund payment", selected + "/refund", 200, headers, method="POST") != refunded:
        raise ValueError("Refund must change only the payment status")
    repeat = send("Repeat refund", selected + "/refund", 409, headers, method="POST")
    if repeat != {"code": "ALREADY_REFUNDED"} or send("Check refund", selected, 200, headers) != refunded:
        raise ValueError("A second refund must fail without changing the payment")
    if (history("customer"), history("bank")) != before:
        raise ValueError("Refund replaced customer or bank events")
    send("Delete payment", selected, 204, headers, method="DELETE")
    if send("Check deleted payment", selected, 404, headers)["code"] != "PAYMENT_NOT_FOUND":
        raise ValueError("Removed payment is still available")

    for customer, result, code, lookups in [
        (MISSING, 422, "CUSTOMER_NOT_FOUND", [404]),
        (UNAVAILABLE, 503, "CUSTOMER_UNAVAILABLE", [503, 503]),
    ]:
        trace = headers["X-Correlation-ID"] = str(uuid.uuid4())
        if send("Check customer failure", "/payments", result, headers, dict(body, customerId=customer)) != {"code": code}:
            raise ValueError(f"Expected {code}")
        for status in lookups:
            expected["customer"].append(Call("GET", "/customers/" + customer, status, trace))

    # Include late duplicate deliveries and any traffic from forbidden calls.
    time.sleep(2)
    for service in expected:
        history(service)
    print("Passed validators, negotiation, pages, reports, streams, files, receipts, interruptions, payments, replay, lifecycle, retries, notification and forbidden call checks.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", help="test an existing local Playground image by tag or digest")
    run(image=parser.parse_args().image)
