"""Validate the runner's isolation and cleanup without starting Docker."""

import io
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import Mock, patch

import rabbitmq
from test_smoke import event, journal


class RabbitMQFixtureTest(unittest.TestCase):
    def test_role_secrets_and_run_ids_are_fresh(self):
        values = set()
        for state in ("on", "off"):
            env = rabbitmq.environment(state)
            run_id = env["PLAYGROUND_RABBITMQ_RUN_ID"]
            self.assertRegex(run_id, r"^[0-9a-f]{32}$")
            self.assertNotIn(run_id, values)
            values.add(run_id)
            for name in ("PLAYGROUND_TOKEN", "PLAYGROUND_RABBITMQ_TEST_TOKEN"):
                self.assertRegex(env[name], r"^[0-9a-f]{64}$")
                self.assertNotIn(env[name], values)
                values.add(env[name])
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

    def test_broker_deadline_requires_one_running_container(self):
        for state in ("", "exited unhealthy", "running healthy\nrunning healthy"):
            with self.assertRaisesRegex(RuntimeError, "one running broker"):
                rabbitmq.wait_for_broker(Mock(return_value=state), 1)
        for state in ("running starting", "running unhealthy"):
            with self.assertRaises(TimeoutError):
                rabbitmq.wait_for_broker(Mock(return_value=state), 0)
        rabbitmq.wait_for_broker(Mock(return_value="running healthy"), 1)

    @patch("rabbitmq.checked_open")
    def test_start_requires_two_clean_journals(self, checked_open):
        compose = Mock(side_effect=["", "running healthy", *(["127.0.0.1:12345"] * 3)])
        checked_open.side_effect = [io.BytesIO(json.dumps(journal()).encode()),
                                    io.BytesIO(json.dumps(journal({"id": "stale"})).encode())]
        with self.assertRaisesRegex(ValueError, "bank received 1 calls, expected 0"):
            rabbitmq.start(compose, rabbitmq.environment("on"), "A_")
        requests = [call.args[1] for call in checked_open.call_args_list]
        self.assertEqual([(r.get_method(), r.selector) for r in requests],
                         [("GET", "/__admin/requests")] * 2)

    @patch("rabbitmq.checked_open")
    def test_readiness_probe_is_separate_from_payment_calls(self, checked_open):
        checked_open.side_effect = [io.BytesIO(), io.BytesIO()]
        rabbitmq.check_customer_route("http://customer")
        create, probe = (call.args[1] for call in checked_open.call_args_list)
        self.assertEqual((create.get_method(), create.selector), ("POST", "/__admin/mappings"))
        self.assertEqual(json.loads(create.data), {"request": {"method": "GET", "url": "/rabbitmq-ready"},
                                                  "response": {"status": 204}})
        self.assertEqual((probe.get_method(), probe.selector), ("GET", "/rabbitmq-ready"))
        self.assertEqual(probe.get_header("X-correlation-id"), "fixture-ready")

    def test_stop_requires_a_clean_exit_and_drained_queues(self):
        env = rabbitmq.environment("on")
        queues = [{"name": name, "consumers": 0, "messages": 0}
                  for name in ("payment.refunds", "payment.refunds.dead")]
        rabbitmq.stop_worker(Mock(side_effect=["", "exited 0", json.dumps(queues)]), env)
        with self.assertRaisesRegex(RuntimeError, "exit cleanly"):
            rabbitmq.stop_worker(Mock(side_effect=["", "exited 137"]), env)
        for row in queues:
            for field in ("messages", "consumers"):
                row[field] = 1
                with self.assertRaisesRegex(RuntimeError, "drained refund"):
                    rabbitmq.stop_worker(Mock(side_effect=["", "exited 0", json.dumps(queues)]), env)
                row[field] = 0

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
            "x-queue-type": "classic",
            "x-dead-letter-exchange": contract["rejected"]["exchange"],
            "x-dead-letter-routing-key": contract["rejected"]["routingKey"],
        })

class PaymentEvidenceTest(unittest.TestCase):
    def setUp(self):
        self.env = rabbitmq.environment("on")
        self.report = {}
        self.logs = ""
        self.payments = []
        probe = event("ready", "GET", "/rabbitmq-ready", 204)
        probe["request"]["headers"]["X-Correlation-ID"] = "fixture-ready"
        self.history = {"customer": [probe], "bank": []}
        for name in ("original", "independent", "race", "decline", "lost", "shutdown"):
            trace = "right" if name == "race" else name
            self.report[name] = {"id": name, "trace": trace}
            body = {"customerId": rabbitmq.CUSTOMER, "currency": "BRL",
                    "amount": 9999 if name == "decline" else 1250}
            lookup = event(name, "GET", "/customers/" + rabbitmq.CUSTOMER, 200)
            charge = event(name, "POST", "/authorizations", 200, body)
            for service, request in (("customer", lookup), ("bank", charge)):
                request["request"]["headers"]["X-Correlation-ID"] = trace
                self.history[service].append(request)
            if name not in ("lost", "shutdown"):
                status = "DECLINED" if name == "decline" else "REFUNDED"
                self.payments.append({"id": name, "status": status})
                if status == "REFUNDED":
                    self.logs += f"rabbitmq authorization payment_id={name} outcome=confirmed\n"

    def verify(self):
        urls = {name: "http://" + name for name in ("customer", "bank", "playground")}
        replies = [journal(*reversed(events)) for events in self.history.values()] + [self.payments]
        with patch("rabbitmq.checked_open", side_effect=[io.BytesIO(json.dumps(r).encode()) for r in replies]):
            rabbitmq.verify_publication(Mock(return_value=self.logs), self.env, urls, "confirmed", self.report)

    def test_compare_winning_trace_with_both_journals(self):
        self.verify()
        for service, index in (("customer", 3), ("bank", 2)):
            headers = self.history[service][index]["request"]["headers"]
            headers["X-Correlation-ID"] = "left"
            with self.assertRaisesRegex(ValueError, f"{service} call {index + 1}: unexpected correlation"):
                self.verify()
            headers["X-Correlation-ID"] = "right"

    def test_extra_calls_and_publication_fail_independently(self):
        for service, events in self.history.items():
            events.append(dict(events[0], id="replay"))
            with self.assertRaisesRegex(ValueError, service + f" received {len(events)} calls"):
                self.verify()
            events.pop()
        self.logs += self.logs.splitlines()[0]
        with self.assertRaisesRegex(ValueError, "one confirmed attempt"):
            self.verify()

    def test_unapplied_refund_and_private_command_data(self):
        self.payments[0]["status"] = "AUTHORIZED"
        with self.assertRaisesRegex(ValueError, "recorded decisions"):
            self.verify()
        self.payments[0]["status"] = "REFUNDED"
        for private in (self.env["PLAYGROUND_RABBITMQ_TEST_TOKEN"], "private-broken-body", "private-refund-trace"):
            logs = self.logs
            self.logs += private
            with self.assertRaisesRegex(ValueError, "Private fixture") as caught:
                self.verify()
            self.assertNotIn(private, str(caught.exception))
            self.logs = logs

    def test_recorded_id_and_secret_leak(self):
        self.payments[1]["id"] = "original"
        with self.assertRaisesRegex(ValueError, "recorded decisions"):
            self.verify()
        self.payments[1]["id"] = "independent"
        self.logs += self.env["PLAYGROUND_TOKEN"]
        with self.assertRaisesRegex(ValueError, "Private fixture") as caught:
            self.verify()
        self.assertNotIn(self.env["PLAYGROUND_TOKEN"], str(caught.exception))
