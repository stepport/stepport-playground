"""Exercise HTTP diagnostics, receipt and WireMock checks without Docker."""

from contextlib import redirect_stderr, redirect_stdout
import io
import json
import traceback
import unittest
from http.client import IncompleteRead, RemoteDisconnected
from unittest.mock import Mock, patch
from urllib.error import HTTPError
from urllib.request import Request

import smoke


class SmokeStatusTest(unittest.TestCase):
    marker = "SYNTHETIC_PRIVATE_VALUE"

    def mismatch(self, body, *, failure=None):
        req = Request(f"http://localhost/payments/{self.marker}/refund?cursor={self.marker}",
                      headers={"Authorization": "Bearer " + self.marker}, data=self.marker.encode())
        source = io.BytesIO(body)
        source.read = Mock(wraps=source.read, side_effect=failure)

        def refuse(request, timeout):
            error = HTTPError(request.full_url, 409, self.marker, {"Set-Cookie": self.marker}, source)
            raise error from OSError(self.marker)

        local = Mock(open=Mock(side_effect=refuse))
        output = io.StringIO()
        with redirect_stdout(output), redirect_stderr(output):
            try:
                smoke.checked_open(local, req, 200, "Refund payment")
            except ValueError as error:
                traceback.print_exc()
                self.assertIsNone(error.__cause__)
                self.assertIsNone(error.__context__)
                message = str(error)
            else:
                self.fail("Expected a status mismatch")
        local.open.assert_called_once_with(req, timeout=5)
        source.read.assert_called_once_with(smoke.ERROR_BODY_LIMIT + 1)
        self.assertTrue(source.closed)
        self.assertNotIn(self.marker, output.getvalue())
        return message

    def test_only_known_codes_are_printed(self):
        prefix = "Refund payment (POST /payments/{id}/refund) expected HTTP 200, got 409"
        known = json.dumps({"code": "ALREADY_REFUNDED", "detail": self.marker}).encode()
        self.assertEqual(self.mismatch(known.ljust(smoke.ERROR_BODY_LIMIT)), prefix + " (ALREADY_REFUNDED)")
        for value in (self.marker, "UNKNOWN_CODE", "ALREADY_REFUNDED\n" + self.marker,
                      None, 1, True, [self.marker], {"code": self.marker}):
            with self.subTest(kind=type(value)):
                self.assertEqual(self.mismatch(json.dumps({"code": value}).encode()), prefix)

    def test_bad_response_preserves_status(self):
        valid = b'{"code":"ALREADY_REFUNDED"}'
        cases = [
            b"", b"<html>error</html>", b"\xff", valid[:-1], valid + b"junk",
            b"null", b"true", b"42", b'"ALREADY_REFUNDED"', b"[" + valid + b"]",
            b'{"error":' + valid + b"}", b'{"code":"UNAUTHORIZED","code":"ALREADY_REFUNDED"}',
            b'{"code":"ALREADY_REFUNDED","detail":NaN}', b"[" * 1500 + b"]" * 1500,
            valid.ljust(smoke.ERROR_BODY_LIMIT + 1), self.marker.encode(),
        ]
        for index, body in enumerate(cases):
            with self.subTest(case=index):
                self.assertEqual(self.mismatch(body),
                                 "Refund payment (POST /payments/{id}/refund) expected HTTP 200, got 409")

    def test_nested_read_failure_cannot_replace_or_chain_to_status(self):
        def fail(size):
            raise TimeoutError(self.marker) from IncompleteRead(self.marker.encode())

        self.assertEqual(self.mismatch(b"", failure=fail),
                         "Refund payment (POST /payments/{id}/refund) expected HTTP 200, got 409")

    @patch("smoke.build_opener")
    def test_smoke_reports_first_failed_operation_without_retry(self, opener):
        source = io.BytesIO(self.marker.encode())
        opener.return_value.open.side_effect = HTTPError("http://localhost/health", 503, self.marker, {}, source)
        with self.assertRaises(ValueError) as error:
            smoke.verify({"playground": "http://localhost"}, self.marker)
        self.assertEqual(str(error.exception), "Check health (GET /health) expected HTTP 200, got 503")
        self.assertTrue(source.closed)
        opener.return_value.open.assert_called_once()

    def test_unexpected_success_and_route_templates(self):
        for path, template in [
            ("/payments?cursor=" + self.marker, "/payments"),
            ("/payments/" + self.marker, "/payments/{id}"),
            ("/reports/" + self.marker, "/reports/{id}"),
            ("/test/exports/" + self.marker + "?gate=true", "/test/exports/{scope}"),
            ("/" + self.marker, "<unknown route>"),
        ]:
            with self.subTest(template=template):
                req = Request("http://localhost" + path, method="HEAD")
                response = io.BytesIO()
                response.status = 204
                with self.assertRaises(ValueError) as error:
                    smoke.checked_open(Mock(open=Mock(return_value=response)), req, 200, "Read headers")
                self.assertEqual(str(error.exception), f"Read headers (HEAD {template}) expected HTTP 200, got 204")
                self.assertTrue(response.closed)

    def test_expected_http_error_is_left_open_for_the_caller(self):
        req = Request("http://localhost/payments/" + self.marker)
        for status, body in [(304, b""), (404, b'{"code":"PAYMENT_NOT_FOUND"}')]:
            with self.subTest(status=status):
                source = io.BytesIO(body)
                local = Mock(open=Mock(side_effect=HTTPError(req.full_url, status, "", {}, source)))
                with smoke.checked_open(local, req, status, "Read payment", timeout=3) as response:
                    self.assertEqual(response.read(), body)
                self.assertTrue(source.closed)
                local.open.assert_called_once_with(req, timeout=3)


class SmokeReceiptTest(unittest.TestCase):
    def check(self, *, corrupt=None, declare_stream=False, skip_delay=None):
        clock = 0.0

        def reply(req, timeout):
            nonlocal clock
            profile = req.selector.rsplit("/", 1)[1]
            if profile == "slow-headers" and profile != skip_delay:
                clock += 0.4
            body = {"empty": b"", "utf8": "café".encode()}.get(profile, b"PAID")
            response = io.BytesIO(b"FAIL" if profile == corrupt else body)
            response.status = 200
            response.headers = {
                "Content-Type": "text/plain; charset=utf-8",
                "X-Correlation-ID": req.get_header("X-correlation-id"),
            }
            if profile != "streamed" or declare_stream:
                response.headers["Content-Length"] = str(len(body))

            def read(n):
                nonlocal clock
                if profile != skip_delay and ((profile == "slow-body" and response.tell() == 0)
                                              or (profile == "streamed" and response.tell() > 0)):
                    clock += 0.4
                return io.BytesIO.read(response, n)

            response.read = read
            return response

        with patch("smoke.time.monotonic", side_effect=lambda: clock):
            smoke.check_receipts(Mock(open=reply), "http://localhost", "test-token")

    def test_delivery(self):
        self.check()
        with self.assertRaisesRegex(ValueError, "4 specific bytes"):
            self.check(corrupt="fixed")
        with self.assertRaisesRegex(ValueError, "streamed receipt status or headers"):
            self.check(declare_stream=True)
        for profile in ("slow-headers", "slow-body", "streamed"):
            with self.subTest(profile=profile), self.assertRaisesRegex(ValueError, "Missing pause"):
                self.check(skip_delay=profile)


class SmokeInterruptionTest(unittest.TestCase):
    def check(self, broken=None):
        def reply(req, timeout):
            profile = req.selector.rsplit("/", 1)[1]
            valid = profile != broken
            if valid and profile == "disconnect":
                raise RemoteDisconnected()
            if valid and profile == "stall-headers":
                raise TimeoutError()
            response = io.BytesIO(b"FAIL" if broken == "fixed" else b"PAID")
            response.status = 200
            response.headers = {"Content-Length": "4"}

            def read(size=None):
                if profile == "truncated":
                    raise IncompleteRead(b"PA" if valid else b"P", 2)
                if valid and profile in ("stall-body", "stall-prefix") and size == 1:
                    raise TimeoutError()
                return io.BytesIO.read(response, size)

            response.read = read
            return response

        smoke.check_interruptions(Mock(open=reply), "http://localhost", "test-token")

    def test_expected_stage_and_recovery(self):
        self.check()
        for profile in ["disconnect", "truncated", "stall-headers", "stall-body", "stall-prefix", "fixed"]:
            with self.subTest(profile=profile), self.assertRaises(ValueError):
                self.check(profile)


def event(event_id, method, path, status, body=None):
    headers = {"X-Correlation-ID": "original"}
    request = {"method": method, "url": path, "headers": headers}
    if body is not None:
        headers["Content-Type"] = "application/json"
        request["body"] = json.dumps(body)
    return {
        "id": event_id, "request": request, "wasMatched": True, "stubMapping": {"id": "mapping"},
        "responseDefinition": {"status": status}, "response": {"status": status},
    }


def journal(*events):
    return {"requests": list(events), "meta": {"total": len(events)}}


class SmokeExhaustionTest(unittest.TestCase):
    def exercise(self, *, change=None, late=None, code="CUSTOMER_UNAVAILABLE"):
        expected = {"customer": [], "bank": [], "notification": []}
        calls = {service: [] for service in expected}
        stored = []
        self.submissions = []
        snapshots = []
        path = "/customers/22222222-2222-4222-8222-222222222222"

        def send(operation, route, status, headers, body=None):
            self.assertEqual(route, "/payments")
            if body is None:
                self.assertNotIn("Idempotency-Key", headers)
                self.assertEqual(status, 200)
                return stored
            self.assertEqual(status, 503)
            self.submissions.append((headers["Idempotency-Key"], headers["X-Correlation-ID"], dict(body)))
            for _ in range(2):
                attempt = event(str(len(calls["customer"])), "GET", path, 503)
                attempt["request"]["headers"]["X-Correlation-ID"] = headers["X-Correlation-ID"]
                calls["customer"].append(attempt)
            if change:
                change(calls["customer"])
            return {"code": code}

        def history(service):
            if service == "customer":
                snapshots.append((len(self.submissions), len(calls[service])))
            return smoke.check_history(service, journal(*reversed(calls[service])), expected[service])

        def wait(seconds):
            self.assertEqual(seconds, 2)
            self.assertEqual(len(self.submissions), 2)
            if late:
                late(calls, stored)

        with patch("smoke.time.sleep", side_effect=wait) as sleep:
            smoke.check_exhaustion({"Authorization": "Bearer test"}, send, history, expected)
        sleep.assert_called_once()
        self.assertEqual(snapshots, [(1, 2), (2, 4), (2, 4)])

    def test_two_failures_release_one_key(self):
        self.exercise()
        first, second = self.submissions
        self.assertTrue(first[0])
        self.assertEqual(first[0], second[0])
        self.assertNotEqual(first[1], second[1])
        self.assertEqual(first[2], second[2])
        self.assertEqual(first[2], {"customerId": smoke.UNAVAILABLE, "amount": 1250, "currency": "BRL"})

    def test_first_failure_must_have_a_retry_and_the_right_code(self):
        with self.assertRaisesRegex(ValueError, "received 1 calls, expected 2"):
            self.exercise(change=lambda calls: calls.pop())
        self.assertEqual(len(self.submissions), 1)
        with self.assertRaisesRegex(ValueError, "Expected CUSTOMER_UNAVAILABLE"):
            self.exercise(code="PAYMENT_STORAGE_UNAVAILABLE")
        self.assertEqual(len(self.submissions), 1)

    def test_four_events_must_be_grouped_and_retain_the_first_pair(self):
        def mix(calls):
            calls[1], calls[2] = calls[2], calls[1]

        for mutation, message in [
            (mix, "unexpected correlation"),
            (lambda calls: calls[0].update(id="replacement"), "history was replaced"),
            (lambda calls: calls.pop(), "received 3 calls, expected 4"),
            (lambda calls: calls[2].update(wasMatched=False), "unmatched request"),
            (lambda calls: calls[3]["request"].update(url="/unexpected"), "unexpected method or path"),
            (lambda calls: calls[3]["request"]["headers"].update({"Idempotency-Key": "hidden"}), "private header"),
        ]:
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                self.exercise(change=lambda calls: mutation(calls) if len(calls) == 4 else None)

    def test_observe_late_side_effects_before_success_cases(self):
        for service in ("customer", "bank", "notification"):
            with self.subTest(service=service), self.assertRaisesRegex(ValueError, service + " received"):
                self.exercise(late=lambda calls, stored: calls[service].append(event("extra", "GET", "/", 404)))
        with self.assertRaisesRegex(ValueError, "stored a payment"):
            self.exercise(late=lambda calls, stored: stored.append({"id": "unexpected"}))


class SmokeHistoryTest(unittest.TestCase):
    def setUp(self):
        path = "/customers/" + smoke.RECOVERING
        self.lookups = [smoke.Call("GET", path, status, "original") for status in (503, 200)]
        self.first = event("first", "GET", path, 503)
        self.retry = event("retry", "GET", path, 200)
        self.body = {"customerId": smoke.RECOVERING, "amount": 1250, "currency": "BRL"}
        self.bank = [smoke.Call("POST", "/authorizations", 200, "original", self.body)]
        self.charge = event("charge", "POST", "/authorizations", 200, self.body)

    def test_retry_order_and_recorded_status(self):
        calls = journal(self.retry, self.first)
        self.assertEqual(smoke.check_history("customer", calls, self.lookups), ["first", "retry"])
        with self.assertRaisesRegex(ValueError, "status 503"):
            smoke.check_history("customer", journal(self.first, self.retry), self.lookups)
        self.retry["response"]["status"] = 503
        with self.assertRaisesRegex(ValueError, "status 200"):
            smoke.check_history("customer", calls, self.lookups)

    def test_wrong_path_with_correct_total(self):
        self.retry["request"]["url"] = "/customers/" + smoke.CUSTOMER
        with self.assertRaisesRegex(ValueError, "customer call 2: unexpected method or path"):
            smoke.check_history("customer", journal(self.retry, self.first), self.lookups)

    def test_changed_correlation_with_correct_total(self):
        self.retry["request"]["headers"]["X-Correlation-ID"] = "replay"
        with self.assertRaisesRegex(ValueError, "customer call 2: unexpected correlation"):
            smoke.check_history("customer", journal(self.retry, self.first), self.lookups)

    def test_missing_or_unmatched_events(self):
        complete = journal(self.retry, self.first)
        for case in [dict(complete, requestJournalDisabled=True), dict(complete, meta={"total": 3}),
                     journal(self.first), journal(self.retry, self.retry),
                     journal(self.retry, dict(self.first, wasMatched=False)),
                     journal(self.retry, dict(self.first, stubMapping=None))]:
            with self.subTest(case=case), self.assertRaises(ValueError):
                smoke.check_history("customer", case, self.lookups)

    def test_wrong_bank_request(self):
        self.assertEqual(smoke.check_history("bank", journal(self.charge), self.bank), ["charge"])
        with self.assertRaisesRegex(ValueError, "received 2 calls"):
            smoke.check_history("bank", journal(dict(self.charge, id="duplicate"), self.charge), self.bank)
        for changed in [{"method": "PUT"}, {"url": "/authorizations?unexpected=true"},
                        {"body": json.dumps(dict(self.body, amount=1251))},
                        {"body": json.dumps(dict(self.body, amount=1250.0))},
                        {"body": '{"amount":9999,' + json.dumps(self.body)[1:]}]:
            request = dict(self.charge["request"], **changed)
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                smoke.check_history("bank", journal(dict(self.charge, request=request)), self.bank)

    def test_private_headers_are_rejected_and_redacted(self):
        for name in ["aUtHoRiZaTiON", "IDEMPOTENCY-KEY"]:
            headers = self.charge["request"]["headers"]
            headers[name] = "synthetic-private-marker"
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "private header") as error:
                smoke.check_history("bank", journal(self.charge), self.bank)
            self.assertNotIn(headers.pop(name), str(error.exception))

    def test_duplicate_or_unrelated_notification(self):
        body = {"paymentId": "payment"}
        expected = [smoke.Call("POST", "/notifications", 204, "original", body)]
        notice = event("notice", "POST", "/notifications", 204, body)
        smoke.check_history("notification", journal(notice), expected)
        with self.assertRaisesRegex(ValueError, "received 2 calls"):
            smoke.check_history("notification", journal(dict(notice, id="late"), notice), expected)
        notice["request"]["body"] = '{"paymentId":"unrelated"}'
        with self.assertRaisesRegex(ValueError, "unexpected JSON"):
            smoke.check_history("notification", journal(notice), expected)
