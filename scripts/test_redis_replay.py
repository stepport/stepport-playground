"""Check the Redis runner's isolation and error paths without Docker."""

import subprocess
import unittest
from unittest.mock import Mock, patch
import uuid

import redis_replay


class RedisReplayTest(unittest.TestCase):
    def test_teardown_after_partial_start_read_timeout_or_interruption(self):
        for step, error in [("up", subprocess.TimeoutExpired), ("exec", subprocess.TimeoutExpired),
                            ("exec", KeyboardInterrupt)]:
            with self.subTest(step=step, error=error), patch("subprocess.run") as run, \
                    patch("redis_replay.verify", side_effect=lambda *args: args[-1]("GET private-key")):
                def execute(command, **options):
                    if step in command:
                        raise error(command, options["timeout"])
                    return subprocess.CompletedProcess(command, 0, "127.0.0.1:8080")

                run.side_effect = execute
                with self.assertRaises(error):
                    redis_replay.run()
                start = run.call_args_list[0]
                project = start.args[0][start.args[0].index("-p") + 1]
                self.assertRegex(project, r"^payments-[a-f0-9]{32}$")
                env = start.kwargs["env"]
                self.assertEqual(uuid.UUID(env["PLAYGROUND_REDIS_RUN_ID"]).version, 4)
                for call in run.call_args_list:
                    command = call.args[0]
                    self.assertEqual(command[command.index("-p") + 1], project)
                    self.assertGreater(call.kwargs["timeout"], 0)
                    if "exec" in command:
                        self.assertEqual(call.kwargs["stderr"], subprocess.PIPE)
                        self.assertEqual(call.kwargs["input"], "GET private-key\n")
                        self.assertNotIn("private-key", " ".join(command))
                        self.assertNotIn(env["PLAYGROUND_REDIS_READER_PASSWORD"], " ".join(command))
                self.assertEqual(run.call_args.args[0][-4:], ["down", "--volumes", "--rmi", "local"])

    def test_single_transaction_and_partial_results(self):
        prefix = ["OK", "QUEUED", "QUEUED", "QUEUED"]
        query = Mock(return_value=prefix + ["", "-2", "100", "123999"])
        self.assertEqual(redis_replay.observe(query, "target"), ("", -2, 100123))
        query.assert_called_once_with("MULTI\nGET target\nPEXPIRETIME target\nTIME\nEXEC")
        for reply in [prefix + ["value"], prefix + ["value", "sensitive-error", "100", "0"]]:
            with self.subTest(reply=reply), self.assertRaises(ValueError) as raised:
                redis_replay.observe(Mock(return_value=reply), "private-key")
            self.assertNotIn("sensitive-error", str(raised.exception))
            self.assertNotIn("private-key", str(raised.exception))
