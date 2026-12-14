"""Check failure cleanup without Docker or a running database."""

import subprocess
import unittest
from unittest.mock import patch

import postgresql


class PostgreSQLTest(unittest.TestCase):
    def test_teardown_after_partial_start_or_failed_read(self):
        for failure in ("up", "exec"):
            with self.subTest(failure=failure), patch("subprocess.run") as run, \
                    patch("postgresql.verify", side_effect=lambda urls, token, query: query("SELECT 1")):
                def execute(command, **options):
                    if failure in command:
                        raise subprocess.TimeoutExpired(command, options["timeout"])
                    return subprocess.CompletedProcess(command, 0, "127.0.0.1:8080")

                run.side_effect = execute
                with self.assertRaises(subprocess.TimeoutExpired):
                    postgresql.run()
                start = run.call_args_list[0].args[0]
                project = start[start.index("-p") + 1]
                self.assertRegex(project, r"^payments-[a-f0-9]{32}$")
                for call in run.call_args_list:
                    command = call.args[0]
                    self.assertEqual(command[command.index("-p") + 1], project)
                    self.assertGreater(call.kwargs["timeout"], 0)
                self.assertEqual(run.call_args.args[0][-4:], ["down", "--volumes", "--rmi", "local"])
                if failure == "exec":
                    read = run.call_args_list[-2]
                    self.assertIn("payment_reader", read.args[0])
                    self.assertNotIn("SELECT 1", " ".join(read.args[0]))
                    self.assertEqual(read.kwargs["stderr"], subprocess.PIPE)
