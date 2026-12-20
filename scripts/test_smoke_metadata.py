"""Exercise report and event captures without network access or Docker."""

from email.message import Message
import io
import json
import unittest
from unittest.mock import Mock, call, patch

import smoke


BASE = "http://playground.invalid"
HEADERS = {"Authorization": "Bearer PRIVATE"}


def reply(status, body=b"", *locations):
    response = io.BytesIO(json.dumps(body).encode() if isinstance(body, dict) else body)
    response.status = response.code = status
    response.msg = ""
    response.headers = Message()
    response.info = Mock(return_value=response.headers)
    for location in locations:
        response.headers.add_header("Location", location)
    return response


class ReportTest(unittest.TestCase):
    pending = {"id": "report_7", "status": "PENDING"}
    path = "/reports/report_7"
    completed = dict(pending, status="COMPLETED", count=3)

    def run_report(self, *polls):
        responses = [reply(202, self.pending, self.path), reply(200, self.pending), reply(204), *polls]
        local = Mock(open=Mock(side_effect=responses))
        try:
            return smoke.check_report(local, BASE, HEADERS)
        finally:
            requests = [c.args[0] for c in local.open.call_args_list]
            self.assertEqual([(r.get_method(), r.full_url) for r in requests], [
                ("POST", BASE + "/reports?mode=hold"), ("GET", BASE + self.path),
                ("PUT", BASE + self.path), *[("GET", BASE + self.path)] * len(polls),
            ])
            self.assertTrue(all(r.data is None for r in requests))
            self.assertTrue(all(r.closed for r in responses))

    def test_submit_and_release_once(self):
        self.assertEqual(self.run_report(reply(200, self.pending), reply(200, self.completed)), 3)

    def test_only_the_original_pending_job_can_be_released(self):
        for result in (dict(self.pending, id="other"), self.completed):
            with self.subTest(body=result):
                submitted, pending = reply(202, self.pending, self.path), reply(200, result)
                local = Mock(open=Mock(side_effect=[submitted, pending]))
                with self.assertRaisesRegex(ValueError, "before release"):
                    smoke.check_report(local, BASE, HEADERS)
                self.assertEqual([c.args[0].get_method() for c in local.open.call_args_list], ["POST", "GET"])
                self.assertTrue(submitted.closed and pending.closed)

    def test_bad_capture_never_triggers_a_request(self):
        for response in [
            reply(202, self.pending), reply(202, self.pending, self.path, self.path),
            reply(202, self.pending, BASE + self.path), reply(202, self.pending, "//PRIVATE/reports/report_7"),
            reply(202, self.pending, "https://PRIVATE/reports/report_7"), reply(202, self.pending, "/reports/other"),
            reply(202, {"status": "PENDING"}, self.path), reply(202, dict(self.pending, id=1), self.path),
            reply(202, self.completed, self.path), reply(202, b"PRIVATE", self.path),
            reply(202, b'{"id":"PRIVATE","id":"report_7","status":"PENDING"}', self.path),
            reply(202, json.dumps(self.pending).encode().ljust(1025), self.path),
            *(reply(202, dict(self.pending, id=job), "/reports/" + job)
              for job in ("", "../PRIVATE", "%2fPRIVATE", "job?PRIVATE", "job#PRIVATE", "x" * 65)),
        ]:
            with self.subTest(location=response.headers.get("Location")):
                local = Mock(open=Mock(return_value=response))
                with self.assertRaises(ValueError) as failure:
                    smoke.check_report(local, BASE, HEADERS)
                self.assertNotIn("PRIVATE", str(failure.exception))
                self.assertIsNone(failure.exception.__context__)
                self.assertTrue(response.closed)
                local.open.assert_called_once()
                self.assertEqual(local.open.call_args.args[0].full_url, BASE + "/reports?mode=hold")

    def test_redirect_does_not_forward_credentials_or_replay_submission(self):
        for code in (301, 302, 303, 307, 308):
            with self.subTest(code=code):
                local = smoke.smoke_opener()
                redirect = reply(code, b"PRIVATE", "http://PRIVATE/reports/report_7")
                with patch("urllib.request.HTTPHandler.http_open", side_effect=[redirect]) as send:
                    with self.assertRaisesRegex(ValueError, f"got {code}$"):
                        smoke.check_report(local, BASE, HEADERS)
                self.assertTrue(redirect.closed)
                send.assert_called_once()

    def test_poll_rejects_different_job_or_invalid_result(self):
        for result in (dict(self.pending, id="other"), dict(self.completed, id="other"),
                       dict(self.pending, status="FAILED"), dict(self.completed, count=True)):
            with self.subTest(body=result), self.assertRaisesRegex(ValueError, "Unexpected report"):
                self.run_report(reply(200, result))

    def test_bounded_poll_rejects_late_completion(self):
        for result in (self.pending, self.completed):
            with self.subTest(body=result), patch("smoke.time.monotonic", side_effect=[0, 0, 2.01]):
                with self.assertRaisesRegex(ValueError, "deadline"):
                    self.run_report(reply(200, result))


def stream(body):
    response = reply(200, b": heartbeat\n\n" + body)
    response.headers["Content-Type"] = "text/event-stream"
    return response


def event(number, status):
    return (f'id: scope-{number}\nevent: payment\ndata: {{"status":"{status}",\n'
            'data: "label":"café"}\n\n').encode()


class ProgressTest(unittest.TestCase):
    first = event(1, "PENDING")
    second = event(2, "PROCESSING")
    last = event(3, "DECLINED")
    tail = b"data: incomplete\n"

    def run_progress(self, *responses):
        local = Mock(open=Mock(side_effect=responses))
        send = Mock(side_effect=[{"status": "PENDING"}, {"status": "DECLINED"}])
        history = Mock()
        expected = {"customer": [], "bank": []}
        try:
            with patch("smoke.uuid.uuid4", return_value="scope"):
                smoke.check_progress(local, BASE, HEADERS, send, history, expected)
        finally:
            requests = [c.args[0] for c in local.open.call_args_list]
            self.assertEqual([r.get_header("Last-event-id") for r in requests],
                             [None, "scope-1", "scope-3"][:len(responses)])
            self.assertEqual([c.kwargs.get("method") for c in send.call_args_list],
                             [None] if len(responses) == 1 else [None, "PUT"])
            self.assertTrue(all(r.closed for r in responses))
        history.assert_has_calls([call("customer"), call("bank")])
        self.assertEqual(len(expected["bank"]), 1)

    def test_resume_from_complete_events_only(self):
        self.run_progress(stream(self.first), stream(self.second + self.last + self.tail), reply(204))

    def test_invalid_first_event_never_releases_or_reconnects(self):
        for index, body in enumerate([
            self.first[:-1], self.first.replace(b"id: scope-1\n", b""),
            self.first.replace(b",\n", b",\r\r\n"), self.first.replace(b",\n", b",\r\n"),
            self.first.replace(b"scope-1", b"PRIVATE-1"), b"id: scope-1\n" + self.first,
            self.first.replace(b"payment", b"unknown"), self.first.replace(b"PENDING", b"\xff"),
            self.first.replace(b'"label"', b'"status"'), b"id: " + b"x" * 256 + b"\n\n",
        ]):
            with self.subTest(case=index):
                with self.assertRaises(ValueError) as failure:
                    self.run_progress(stream(body))
                self.assertNotIn("PRIVATE", str(failure.exception))
                self.assertIsNone(failure.exception.__context__)

    def test_incomplete_duplicate_foreign_or_skipped_event_stops_resume(self):
        for index, body in enumerate([
            self.last, self.second + self.second, self.second + self.last[:-1],
            self.first + self.second + self.last, self.second + self.last + self.last,
            self.second + self.last.replace(b"scope-3", b"other-3"),
            self.second + self.last.replace(b"id: scope-3\n", b""),
            self.second + self.last + self.tail + b"\n",
        ]):
            with self.subTest(case=index), self.assertRaises(ValueError):
                self.run_progress(stream(self.first), stream(body + self.tail))

    def test_terminal_resume_requires_empty_204(self):
        for response in (reply(200), reply(204, b"unexpected")):
            with self.subTest(code=response.status), self.assertRaises(ValueError):
                self.run_progress(stream(self.first), stream(self.second + self.last + self.tail), response)
