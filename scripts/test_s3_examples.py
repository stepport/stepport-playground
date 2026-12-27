"""Derive the proposed report objects offline from known payments and submission IDs."""

import hashlib
import json
from pathlib import Path
import unittest


EXAMPLES = Path(__file__).resolve().parents[1] / "contracts" / "s3-examples.json"


class S3Examples(unittest.TestCase):
    def setUp(self):
        self.data = json.loads(EXAMPLES.read_text(encoding="utf-8"))
        self.reports = self.data["reports"]

    def test_isolated_keys(self):
        self.assertEqual(self.data["version"], 1)
        self.assertEqual(self.data["status"], "proposed")
        self.assertEqual(self.data["bucket"], "example-report-bucket")
        self.assertEqual(self.data["region"], "us-east-1")
        self.assertEqual(self.data["prefix"], "runs/demo-01/")
        self.assertEqual([r["name"] for r in self.reports], ["empty", "held", "next"])
        self.assertEqual(len({r["reportId"] for r in self.reports}), 3)
        for report in self.reports:
            with self.subTest(report=report["name"]):
                job = report["reportId"]
                self.assertRegex(job, r"^[A-Za-z0-9_-]+\Z")
                self.assertEqual(report["location"], f"/reports/{job}")
                self.assertEqual(report["key"], f"runs/demo-01/reports/{job}.json")

    def test_submission_snapshots(self):
        before = self.data["payments"]["beforeHold"]
        during = self.data["payments"]["duringHold"]
        self.assertEqual(before, [
            {"amount": 1250, "currency": "BRL", "status": "AUTHORIZED"},
            {"amount": 9999, "currency": "BRL", "status": "DECLINED"},
        ])
        self.assertEqual(during, [{"amount": 2000, "currency": "BRL", "status": "AUTHORIZED"}])

        # Both decisions count. The late creation is visible only to the next job.
        counts = {"empty": 0, "held": len(before), "next": len(before + during)}
        for report in self.reports:
            with self.subTest(report=report["name"]):
                job = report["reportId"]
                count = counts[report["name"]]
                expected = {"id": job, "status": "COMPLETED", "count": count}
                body = json.dumps(expected, separators=(",", ":")).encode("utf-8")
                self.assertIs(type(report["count"]), int)
                self.assertEqual(report["count"], count)
                self.assertEqual(report["contentType"], "application/json")
                self.assertEqual(report["metadata"], {"report-version": "1", "report-id": job})
                self.assertEqual(report["body"].encode("utf-8"), body)
                self.assertIs(type(report["size"]), int)
                self.assertEqual(report["size"], len(body))
                self.assertEqual(report["sha256"], hashlib.sha256(body).hexdigest())
