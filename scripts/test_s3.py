"""Test local S3 profile isolation, deadlines and cleanup without Docker."""

import os
import signal
import subprocess
import unittest
from unittest.mock import Mock, patch

import s3


@patch.dict(os.environ, {}, clear=True)
class S3FixtureTest(unittest.TestCase):
    def test_unique_scopes_and_no_inherited_aws_settings(self):
        os.environ.update(AWS_PROFILE="private", AWS_SECRET_ACCESS_KEY="private",
                          PLAYGROUND_REDIS_ADDR="private", COMPOSE_FILE="private", S3_PORT="private")
        seen = set()
        for _ in range(2):
            env = s3.environment()
            self.assertNotIn("private", env.values())
            self.assertEqual(env["COMPOSE_DISABLE_ENV_FILE"], "1")
            prefix = env["PLAYGROUND_S3_PREFIX"]
            self.assertRegex(prefix, r"^runs/[0-9a-f]{32}/$")
            self.assertNotIn(prefix, seen)
            seen.add(prefix)
            for name in ["PLAYGROUND_TOKEN", *(f"PLAYGROUND_S3_{role}_SECRET" for role in s3.ROLES)]:
                self.assertRegex(env[name], r"^[0-9a-f]{64}$")
                self.assertNotIn(env[name], seen)
                seen.add(env[name])
        for name in ("AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "PLAYGROUND_S3_ENDPOINT", "PLAYGROUND_S3_PREFIX"):
            with patch.dict(os.environ, {name: "private"}), self.assertRaises(ValueError) as caught:
                s3.environment()
            self.assertNotIn("private", str(caught.exception))

    def test_readiness_and_loopback_only(self):
        for invalid in ("", "running healthy\nrunning healthy", "exited unhealthy"):
            with self.assertRaises(RuntimeError):
                s3.wait_for_fixture(Mock(return_value=invalid), 1)
        with self.assertRaises(TimeoutError):
            s3.wait_for_fixture(Mock(return_value="running starting"), 0)
        s3.wait_for_fixture(Mock(return_value="running healthy"), 1)
        late = Mock(return_value="running healthy")
        with patch("s3.time.monotonic", side_effect=[0, 0.25, 1.5]), self.assertRaises(TimeoutError):
            s3.wait_for_fixture(late, 1)
        self.assertEqual(late.call_args.kwargs["timeout"], 0.75)
        for address in ("0.0.0.0:9000", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:80?private",
                        "127.0.0.1:80\n127.0.0.1:81", "127.0.0.1:80@private"):
            with self.assertRaises(ValueError) as caught:
                s3.endpoint(Mock(return_value=address), "s3", "9000")
            self.assertNotIn("private", str(caught.exception))
        self.assertEqual(s3.endpoint(Mock(return_value="127.0.0.1:49152\n"), "s3", "9000"),
                         "http://127.0.0.1:49152")

    @patch("builtins.print")
    @patch("s3.subprocess.run")
    def test_cleanup_on_startup_failure_timeout_and_interrupt(self, run, output):
        clean = subprocess.CompletedProcess(["docker"], 0, "", "")
        for expected, failure in (
            (TimeoutError, subprocess.TimeoutExpired(["docker"], 1, stderr="private")),
            (RuntimeError, subprocess.CompletedProcess(["docker"], 1, "private", "private")),
            (KeyboardInterrupt, KeyboardInterrupt()),
        ):
            run.reset_mock()
            run.side_effect = [failure, clean, clean, clean, clean]
            with self.assertRaises(expected) as caught:
                with s3.project() as (compose, env):
                    compose("up", "--wait")
            up, down, *checks = (c.args[0] for c in run.call_args_list)
            self.assertEqual(up[:-2], down[:-4])
            self.assertRegex(up[3], r"^s3-[0-9a-f]{32}$")
            self.assertEqual(down[-4:], ["down", "--volumes", "--rmi", "local"])
            self.assertEqual([c[1] for c in checks], ["container", "network", "volume"])
            self.assertIn("--all", checks[0])
            for cmd in checks:
                self.assertIn("label=com.docker.compose.project=" + up[3], cmd)
            visible = str(caught.exception) + str(output.call_args_list) + str(up)
            for hidden in ("private", env["PLAYGROUND_TOKEN"], env["PLAYGROUND_S3_WRITER_SECRET"]):
                self.assertNotIn(hidden, visible)

    @patch("builtins.print")
    @patch("s3.subprocess.run")
    def test_interrupt_during_teardown_waits_for_resource_checks(self, run, output):
        def interrupt_on_down(args, **kwargs):
            if "down" in args:
                signal.raise_signal(signal.SIGINT)
            return subprocess.CompletedProcess(args, 0, "", "")

        run.side_effect = interrupt_on_down
        with self.assertRaises(KeyboardInterrupt):
            with s3.project():
                pass
        self.assertEqual([c.args[0][1] for c in run.call_args_list], ["compose", "container", "network", "volume"])

    @patch("s3.subprocess.run")
    def test_probe_requires_success_and_redacts_diagnostics(self, run):
        raw = "probe_test.go:55: Authorization: private /key?X-Amz-Signature=private"
        for failure in (subprocess.CompletedProcess([], 1, raw, raw), subprocess.CompletedProcess([], 0, "", ""),
                        subprocess.TimeoutExpired([], 1, stderr=raw)):
            run.side_effect = [failure]
            with self.assertRaises(RuntimeError) as caught:
                s3.check_profile("probe", {"A_PREFIX": "private"})
            self.assertNotIn("private", str(caught.exception))
        run.side_effect = [subprocess.CompletedProcess([], 0, "--- PASS: TestProfile (0.00s)", "")]
        s3.check_profile("probe", {"A_PREFIX": "private"})
        self.assertEqual(run.call_args.kwargs["env"], {"A_PREFIX": "private"})

    @patch("s3.subprocess.run", side_effect=KeyboardInterrupt)
    def test_restores_signal_handler(self, run):
        original = signal.getsignal(signal.SIGTERM)
        with self.assertRaises(KeyboardInterrupt):
            s3.main()
        self.assertEqual(signal.getsignal(signal.SIGTERM), original)
