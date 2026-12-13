"""Check release inputs, image identity and cleanup without Docker or a registry."""

import argparse
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import build_image
import smoke

REVISION = "a" * 40
IMAGE_ID = "sha256:" + "b" * 64


class BuildTest(unittest.TestCase):
    def test_stable_version(self):
        for value in ("v0.1.0", "v0.0.0", "v10.22.3"):
            self.assertEqual(build_image.version(value), value)
        for value in ("", "0.1.0", "v01.0.0", "v0.1.00", "v0.1.0-rc.1", "v0.1.0+build",
                      "v1.2", "v1.2.3\n", "v1.2.٣", "v1.2." + "1" * 124):
            with self.subTest(value=value), self.assertRaises(argparse.ArgumentTypeError):
                build_image.version(value)

    def test_wrong_commit_stops_before_build(self):
        with patch("subprocess.check_output", return_value=REVISION), patch("subprocess.run") as run:
            with self.assertRaisesRegex(ValueError, "HEAD"):
                build_image.build("v0.1.0", REVISION[:7])
            run.assert_not_called()

    def test_check_labels_and_smoke_before_export(self):
        for failure in ("labels", "smoke", None):
            labels = {"org.opencontainers.image.source": "https://github.com/stepport/stepport-playground",
                      "org.opencontainers.image.version": "v0.1.0",
                      "org.opencontainers.image.revision": REVISION if failure != "labels" else "wrong"}
            info = json.dumps([{"Id": IMAGE_ID, "Config": {"Labels": labels}}])
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as directory, \
                    patch("subprocess.check_output", side_effect=[REVISION, bytes(10240), info]) as read, \
                    patch("subprocess.run") as run, patch("smoke.run") as verify, patch("builtins.print"):
                archive = Path(directory) / "image.tar"
                if failure == "smoke":
                    verify.side_effect = ValueError("smoke failed")
                if failure:
                    with self.assertRaisesRegex(ValueError, failure):
                        build_image.build("v0.1.0", REVISION, archive)
                    self.assertFalse(archive.exists())
                    self.assertEqual(verify.call_count, int(failure == "smoke"))
                else:
                    build_image.build("v0.1.0", REVISION, archive)
                    self.assertEqual(verify.call_args.kwargs["expected_id"], IMAGE_ID)
                    self.assertEqual(run.call_args_list[1].args[0], ["docker", "image", "save", IMAGE_ID])
                    self.assertEqual(archive.with_suffix(".tar.id").read_text(), IMAGE_ID + "\n")
                self.assertEqual(read.call_args_list[1].args[0], ["git", "archive", REVISION])
                tag = run.call_args_list[0].args[0][3]
                self.assertTrue(tag.endswith(":v0.1.0"))
                self.assertEqual(run.call_args.args[0], ["docker", "image", "rm", tag])

    def test_export_keeps_existing_files_and_removes_partial_output(self):
        with tempfile.TemporaryDirectory() as directory, patch("subprocess.run") as save:
            archive = Path(directory) / "image.tar"
            save.side_effect = subprocess.CalledProcessError(1, ["docker", "image", "save"])
            with self.assertRaises(subprocess.CalledProcessError):
                build_image.export(IMAGE_ID, archive)
            self.assertFalse(archive.exists())
            archive.write_bytes(b"original")
            with self.assertRaises(FileExistsError):
                build_image.export(IMAGE_ID, archive)
            self.assertEqual(archive.read_bytes(), b"original")

    def test_existing_image_requires_same_running_id_without_build_pull_or_removal(self):
        reference = build_image.IMAGE + "@sha256:" + "c" * 64
        for running in (IMAGE_ID, "different"):
            with self.subTest(running=running), patch("subprocess.run") as run, \
                    patch("subprocess.check_output", side_effect=[IMAGE_ID, running]) as inspect, \
                    patch("smoke.verify") as verify:
                run.return_value.stdout = "address"
                if running != IMAGE_ID:
                    with self.assertRaisesRegex(ValueError, "different"):
                        smoke.run(image=reference)
                    verify.assert_not_called()
                else:
                    smoke.run(image=reference)
                    verify.assert_called_once()
                self.assertEqual(inspect.call_args_list[0].args[0][-1], reference)
                up = run.call_args_list[0]
                self.assertIn("--no-build", up.args[0])
                self.assertEqual(json.loads(up.kwargs["input"])["services"]["playground"],
                                 {"image": reference, "pull_policy": "never"})
                self.assertEqual(run.call_args.args[0][-2:], ["down", "--volumes"])
