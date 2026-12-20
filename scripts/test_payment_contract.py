"""Check the service's response examples using its local OpenAPI profile."""

import json
from pathlib import Path
import unittest


ROOT = Path(__file__).resolve().parents[1] / "contracts"


class PaymentContract(unittest.TestCase):
    def test_response_examples(self):
        contract = json.loads((ROOT / "payments.json").read_text())
        examples = json.loads((ROOT / "examples.json").read_text())
        self.assertEqual(contract["openapi"], "3.1.0")
        payment = contract["paths"]["/payments/{id}"]
        operations = {payment[key]["operationId"]: payment[key]["responses"] for key in ("get", "patch")}
        self.assertEqual(set(operations), {"getPayment", "updatePayment"})
        self.assertEqual({True, False}, {item["valid"] for item in examples})
        for example in examples:
            with self.subTest(body=example["body"]):
                responses = operations[example["operationId"]]
                schema = responses[str(example["status"])]["content"][example["mediaType"]]["schema"]
                if "$ref" in schema:
                    self.assertTrue(schema["$ref"].startswith("#/components/schemas/"))
                    schema = contract["components"]["schemas"][schema["$ref"].split("/")[-1]]
                data = example["body"]
                self.assertEqual(schema["type"], "object")
                self.assertFalse(schema["additionalProperties"])
                valid = set(schema["required"]) <= data.keys() <= schema["properties"].keys()
                for key in data.keys() & schema["properties"].keys():
                    expected = schema["properties"][key]
                    valid &= type(data[key]) is {"string": str, "integer": int}[expected["type"]]
                    if "enum" in expected:
                        valid &= data[key] in expected["enum"]
                self.assertEqual(valid, example["valid"])
