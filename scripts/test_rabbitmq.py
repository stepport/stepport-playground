"""Validate the runner's isolation and cleanup without starting Docker."""

import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

import rabbitmq


class RabbitMQFixtureTest(unittest.TestCase):
    def test_role_secrets_and_run_ids_are_fresh(self):
        values = set()
        for state in ("on", "off"):
            env = rabbitmq.environment(state)
            run_id = env["PLAYGROUND_RABBITMQ_RUN_ID"]
            self.assertRegex(run_id, r"^[0-9a-f]{32}$")
            self.assertNotIn(run_id, values)
            values.add(run_id)
            for role in rabbitmq.ROLES:
                password = env[f"PLAYGROUND_RABBITMQ_{role}_PASSWORD"]
                self.assertRegex(password, r"^[0-9a-f]{64}$")
                self.assertNotIn(password, values)
                values.add(password)

    @patch("rabbitmq.subprocess.run")
    def test_partial_failure_always_removes_only_its_project(self, run):
        for failure in (subprocess.TimeoutExpired(["docker"], 1, stderr="private"),
                        subprocess.CompletedProcess(["docker"], 1, "", "private")):
            run.reset_mock()
            run.side_effect = [failure, subprocess.CompletedProcess(["docker"], 0, "", "")]
            with self.assertRaises(RuntimeError) as caught:
                with rabbitmq.project() as (compose, env):
                    compose("up", "--wait")
            self.assertNotIn("private", str(caught.exception))
            up, down = (c.args[0] for c in run.call_args_list)
            self.assertEqual(up[:-2], down[:-4])
            self.assertRegex(up[3], r"^rabbit-[0-9a-f]{32}$")
            self.assertEqual(down[-4:], ["down", "--volumes", "--rmi", "local"])
            self.assertNotIn(env["PLAYGROUND_TOKEN"], " ".join(up))

    def test_bindings_follow_versioned_examples(self):
        root = Path(__file__).resolve().parents[1]
        contract = json.loads((root / "contracts/rabbitmq-examples.json").read_text(encoding="utf-8"))
        fixture = json.loads((root / "rabbitmq/definitions.json").read_text(encoding="utf-8"))
        for event, queue in (("authorization", "payment.reference"),
                             ("refund", "payment.refunds"), ("rejected", "payment.refunds.dead")):
            message = contract[event]
            bindings = [(b["source"], b["routing_key"]) for b in fixture["bindings"] if b["destination"] == queue]
            self.assertEqual(bindings, [(message["exchange"], message["routingKey"])])
        refunds = next(q for q in fixture["queues"] if q["name"] == "payment.refunds")
        self.assertEqual(refunds["arguments"], {
            "x-dead-letter-exchange": contract["rejected"]["exchange"],
            "x-dead-letter-routing-key": contract["rejected"]["routingKey"],
        })
