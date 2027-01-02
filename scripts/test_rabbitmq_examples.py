"""Check the message examples without a broker or a StepPort dependency."""

import json
from pathlib import Path
import unittest
from uuid import UUID


EXAMPLES = Path(__file__).resolve().parents[1] / "contracts" / "rabbitmq-examples.json"


class RabbitMQExamples(unittest.TestCase):
    def setUp(self):
        self.data = json.loads(EXAMPLES.read_text(encoding="utf-8"))
        self.assertEqual(self.data["status"], "implemented")
        self.assertEqual(self.data["version"], 1)
        self.assertEqual(self.data["protocol"], "AMQP 0-9-1")

    def test_envelopes(self):
        creation = self.data["creation"]
        request = creation["requestBody"]
        payment = creation["responseBody"]
        self.assertEqual(creation["requestHeaders"], {"X-Correlation-ID": "auth-01"})
        self.assertEqual(UUID(payment["id"]).version, 4)
        self.assertEqual((request["amount"], request["currency"]), (1250, "BRL"))
        self.assertEqual(payment, {"id": payment["id"], "amount": request["amount"],
                                   "currency": request["currency"], "status": "AUTHORIZED"})
        seen = set()
        for name, route, trace, version in (
            ("authorization", "payment.authorized.v1", creation["requestHeaders"]["X-Correlation-ID"], 1),
            ("refund", "payment.refund.v1", "refund-01", 1),
            ("unsupported", "payment.refund.v1", "refund-02", 2),
        ):
            with self.subTest(message=name):
                message = self.data[name]
                message_id = message["properties"]["messageId"]
                self.assertEqual(UUID(message_id).version, 4)
                self.assertNotIn(message_id, seen)
                self.assertNotEqual(message_id, payment["id"])
                seen.add(message_id)
                body = {"paymentId": payment["id"]}
                if name == "authorization":
                    body.update(amount=request["amount"], currency=request["currency"],
                                status=payment["status"])
                    self.assertIs(type(message["body"]["amount"]), int)
                self.assertIs(type(message["headers"]["schemaVersion"]["value"]), int)
                self.assertEqual(message, {
                    "exchange": "payment.events" if name == "authorization" else "payment.commands",
                    "routingKey": route,
                    "properties": {"messageId": message_id, "correlationId": trace,
                                   "type": route, "contentType": "application/json"},
                    "headers": {"schemaVersion": {"type": "int32", "value": version}},
                    "body": body,
                })

    def test_redelivery_records_one_transition_and_two_attempts(self):
        refund = self.data["refund"]
        record = self.data["redelivery"]
        self.assertIs(type(record["effects"]), int)
        for entry in record["attempts"]:
            self.assertIs(type(entry["sequence"]), int)
            self.assertIs(type(entry["redelivered"]), bool)
        self.assertEqual(record, {
            "commandId": refund["properties"]["messageId"], "effects": 1,
            "attempts": [
                {"sequence": 1, "redelivered": False, "result": "APPLIED", **refund["body"]},
                {"sequence": 2, "redelivered": True, "result": "DUPLICATE", **refund["body"]},
            ],
        })

    def test_rejection_preserves_command_identity(self):
        original = self.data["unsupported"]
        self.assertIs(type(self.data["rejected"]["headers"]["x-death"][0]["count"]), int)
        death = {"queue": "payment.refunds", "reason": "rejected", "count": 1,
                 "exchange": original["exchange"], "routing-keys": [original["routingKey"]]}
        self.assertEqual(self.data["rejected"], {
            **original,
            "exchange": "payment.dead",
            "routingKey": "payment.refund.rejected.v1",
            "headers": {**original["headers"], "x-death": [death]},
        })
