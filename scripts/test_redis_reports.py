"""Exercise the Redis report checks and cleanup without Docker."""

import json
import subprocess
import unittest
from unittest.mock import Mock, call, patch
import uuid

import redis_reports


class ReportRunnerTest(unittest.TestCase):
    def test_cleanup_on_partial_start_read_error_interruption_and_skipped_case(self):
        projects, namespaces, credentials = set(), set(), set()
        for step, error in [("up", subprocess.TimeoutExpired), ("exec", subprocess.CalledProcessError),
                            ("exec", KeyboardInterrupt), ("skip", ValueError)]:
            def execute(command, **options):
                if step in command:
                    if error is subprocess.CalledProcessError:
                        raise error(1, command, stderr="PRIVATE")
                    raise error(command, options["timeout"])
                return subprocess.CompletedProcess(command, 0, "127.0.0.1:8080")

            def verify(urls, token, run_id, query, stop_redis):
                query("GET PRIVATE")
                return redis_reports.REQUIRED - {"unreleased"}

            with self.subTest(step=step, error=error), patch("subprocess.run", side_effect=execute) as run, \
                    patch("redis_reports.verify", side_effect=verify), self.assertRaises(error) as failure:
                redis_reports.run()
            self.assertNotIn("PRIVATE", str(failure.exception))
            start = run.call_args_list[0]
            command, env = start.args[0], start.kwargs["env"]
            project = command[command.index("-p") + 1]
            self.assertRegex(project, r"^reports-[a-f0-9]{32}$")
            projects.add(project)
            self.assertIn("compose.redis-reports.yaml", command)
            self.assertIn("--wait-timeout", command)
            for name in ["PLAYGROUND_PORT", "CUSTOMER_PORT", "BANK_PORT"]:
                self.assertEqual(env[name], "0")
            prefix = "PLAYGROUND_REPORT_REDIS_"
            self.assertEqual(env[prefix + "TTL_SECONDS"], "120")
            run_id = uuid.UUID(env[prefix + "RUN_ID"])
            self.assertEqual(run_id.version, 4)
            namespaces.add(run_id)
            for name in ["PLAYGROUND_TOKEN", *(prefix + r + "_PASSWORD" for r in ("READER", "WRITER", "FIXTURE"))]:
                self.assertRegex(env[name], r"^[a-f0-9]{32,64}$")
                credentials.add(env[name])
            for call in run.call_args_list:
                args = call.args[0]
                self.assertEqual(args[args.index("-p") + 1], project)
                self.assertGreater(call.kwargs["timeout"], 0)
                self.assertTrue(call.kwargs["check"])
                self.assertFalse(any(secret in " ".join(args) for secret in credentials))
                if "exec" in args:
                    self.assertIn("--user report_reader", args[-1])
                    self.assertNotIn("PRIVATE", " ".join(args))
                    self.assertEqual(call.kwargs["input"], "GET PRIVATE\n")
                    self.assertEqual(call.kwargs["stderr"], subprocess.PIPE)
            self.assertEqual(run.call_args.args[0][-4:], ["down", "--volumes", "--rmi", "local"])
        self.assertEqual((len(projects), len(namespaces), len(credentials)), (4, 4, 16))

    def test_acl_probe_requires_actual_denial(self):
        for result in ([], [""], ["OK"], ["NOAUTH PRIVATE"], ["NOPERM denied", "OK"]):
            query = Mock(side_effect=[["OK"], result])
            with self.subTest(result=result), self.assertRaisesRegex(ValueError, "reader ACL denial"):
                redis_reports.check_access(query, "run")
        query = Mock(side_effect=[["OK"]] + [["NOPERM denied"]] * 7)
        sentinel = redis_reports.check_access(query, "run")
        self.assertFalse(sentinel.startswith("playground:run:"))
        self.assertIn((f"GET {sentinel}", "reader"), [c.args for c in query.call_args_list])
        self.assertIn((f"SET {sentinel} changed", "writer"), [c.args for c in query.call_args_list])


class ReportResultTest(unittest.TestCase):
    expected = {"id": "job_7", "status": "COMPLETED", "count": 2}
    encoded = json.dumps(expected)

    @staticmethod
    def reader(value, expiry):
        return Mock(return_value=["OK", "QUEUED", "QUEUED", "QUEUED", value, str(expiry), "100", "123999"])

    def test_absence_requires_successful_complete_read(self):
        self.assertEqual(redis_reports.missing(self.reader("", -2), "key"), 100123)
        for query in (self.reader("PRIVATE", -2), self.reader("", 200000),
                      Mock(return_value=["NOPERM PRIVATE"]), Mock(return_value=[])):
            with self.subTest(query=query), self.assertRaises(ValueError) as failure:
                redis_reports.missing(query, "PRIVATE")
            self.assertNotIn("PRIVATE", str(failure.exception))
        with self.assertRaises(subprocess.TimeoutExpired):
            redis_reports.missing(Mock(side_effect=subprocess.TimeoutExpired("redis", 1)), "key")

    def test_exact_snapshot_uses_server_time_and_rejects_renewal(self):
        def read(expiry, original=None):
            return redis_reports.snapshot(self.reader(self.encoded, expiry), "key", self.expected, 100000, original)

        original = read(220000)
        self.assertEqual(read(220000, original), original)
        self.assertEqual(read(220123), (self.encoded, 220123))
        with self.assertRaisesRegex(ValueError, "absolute expiry"):
            read(220001, original)
        for expiry in (-2, -1, 100123, 160000, 219999, 220124):
            with self.subTest(expiry=expiry), self.assertRaises(ValueError):
                read(expiry)

    def test_unexpected_content_is_never_accepted_or_printed(self):
        for value in ("WRONGTYPE PRIVATE", "[]", self.encoded[:-1] + ', "count": 2}',
                      *(json.dumps(dict(self.expected, **change)) for change in [
                          {"id": "PRIVATE"}, {"status": "FAILED"}, {"count": 3},
                          {"count": 2.0}, {"count": "2"}, {"extra": "PRIVATE"}])):
            with self.subTest(value=value), self.assertRaises(ValueError) as failure:
                redis_reports.snapshot(self.reader(value, 220000), "PRIVATE", self.expected, 100000)
            self.assertNotIn("PRIVATE", str(failure.exception))

    def test_poll_rejects_wrong_or_late_terminal_result(self):
        for changes in [{"id": "other"}, {"count": 3}, {"count": 2.0}, {"status": "FAILED"}]:
            send = Mock(return_value=dict(self.expected, **changes))
            with self.subTest(changes=changes), self.assertRaisesRegex(ValueError, "report result"):
                redis_reports.poll(send, "job_7", self.expected)
            self.assertEqual(send.call_args.args, ("GET", "/reports/job_7", 200))
        with patch("redis_reports.time.monotonic", side_effect=[0, 0, 3.001]), \
                self.assertRaisesRegex(ValueError, "deadline"):
            redis_reports.poll(Mock(return_value=self.expected), "job_7", self.expected)

    def test_only_get_repeats_until_the_unreleased_job_fails(self):
        pending = {"id": "job_7", "status": "PENDING"}
        failed = {"id": "job_7", "status": "FAILED"}
        send = Mock(side_effect=[pending, pending, pending, failed, {"code": "REPORT_NOT_PENDING"}])
        query = self.reader("", -2)
        with patch("redis_reports.time.monotonic", side_effect=[0, 0, 1, 6, 7]), \
                patch("redis_reports.time.sleep"):
            redis_reports.check_failed_job(send, query, "run:", "hold")
        self.assertEqual(send.call_args_list, [
            call("POST", "/reports?mode=hold", 202),
            call("GET", "/reports/job_7", 200),
            call("GET", "/reports/job_7", 200, timeout=9),
            call("GET", "/reports/job_7", 200, timeout=3),
            call("PUT", "/reports/job_7", 409),
        ])
        self.assertEqual(query.call_args_list, [
            call("MULTI\nGET run:job_7\nPEXPIRETIME run:job_7\nTIME\nEXEC")
        ] * 3)

    def test_timeout_or_poll_failure_never_triggers_release(self):
        pending = {"id": "job_7", "status": "PENDING"}
        for last, failure in [(pending, ValueError), (ConnectionError(), ConnectionError),
                              (KeyboardInterrupt(), KeyboardInterrupt)]:
            send = Mock(side_effect=[pending, pending, pending, last])
            with self.subTest(failure=failure), \
                    patch("redis_reports.time.monotonic", side_effect=[0, 0, 1, 8, 9]), \
                    patch("redis_reports.time.sleep"), self.assertRaises(failure):
                redis_reports.check_failed_job(send, self.reader("", -2), "run:", "hold")
            self.assertEqual([c.args[0] for c in send.call_args_list], ["POST", "GET", "GET", "GET"])
            self.assertEqual(send.call_args.kwargs["timeout"], 1)

    def test_failure_with_a_cached_result_cannot_pass(self):
        send = Mock(side_effect=[{"id": "job_7", "status": "PENDING"},
                                 {"id": "job_7", "status": "FAILED"}])
        with self.assertRaisesRegex(ValueError, "absent report"):
            redis_reports.check_failed_job(send, self.reader(self.encoded, 220000), "run:", "fail")
        self.assertEqual([c.args[0] for c in send.call_args_list], ["POST", "GET"])
