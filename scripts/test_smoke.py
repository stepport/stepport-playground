"""Exercise receipt and WireMock checks without Docker."""

import io
import json
import unittest
from http.client import IncompleteRead, RemoteDisconnected
from unittest.mock import Mock, patch

import smoke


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
