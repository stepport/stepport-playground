"""Build and smoke-test the checked-out Playground commit without publishing it."""

import argparse
from contextlib import ExitStack
import io
import json
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile
import uuid

import smoke

ROOT = Path(__file__).resolve().parents[1]
SOURCE = "https://github.com/stepport/stepport-playground"
IMAGE = "ghcr.io/stepport/stepport-playground"


def version(value):
    number = r"(?:0|[1-9][0-9]*)"
    if len(value) > 128 or not re.fullmatch(rf"v{number}\.{number}\.{number}", value):
        raise argparse.ArgumentTypeError("expected a stable vMAJOR.MINOR.PATCH version, e.g. v0.1.0")
    return value


def export(image_id, archive):
    # Save by ID so loading cannot replace an existing local tag.
    with ExitStack() as cleanup:
        with archive.open("xb") as stream:
            cleanup.callback(archive.unlink)
            subprocess.run(["docker", "image", "save", image_id], stdout=stream, check=True)
        sidecar = Path(str(archive) + ".id")
        with sidecar.open("x", encoding="ascii") as stream:
            cleanup.callback(sidecar.unlink)
            stream.write(image_id + "\n")
        cleanup.pop_all()


def build(release, expected_revision=None, archive=None):
    revision = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    if expected_revision is not None and expected_revision != revision:
        raise ValueError("expected revision must match the full HEAD commit")
    labels = {
        "org.opencontainers.image.source": SOURCE,
        "org.opencontainers.image.version": release,
        "org.opencontainers.image.revision": revision,
    }
    # Leave any local release tags and uncommitted files alone.
    tag = f"stepport-playground-{uuid.uuid4().hex}:{release}"
    with tempfile.TemporaryDirectory() as directory:
        snapshot = subprocess.check_output(["git", "archive", revision], cwd=ROOT)
        with tarfile.open(fileobj=io.BytesIO(snapshot)) as files:
            files.extractall(directory, filter="data")
        command = ["docker", "build", "--tag", tag]
        for name, value in labels.items():
            command.extend(["--label", f"{name}={value}"])
        subprocess.run([*command, "."], cwd=directory, check=True)
        try:
            info, = json.loads(subprocess.check_output(["docker", "image", "inspect", tag]))
            image_id = info["Id"]
            if not re.fullmatch(r"sha256:[0-9a-f]{64}", image_id):
                raise ValueError("invalid Docker image ID")
            if not labels.items() <= info["Config"]["Labels"].items():
                raise ValueError("image labels differ from the requested source, version or revision")
            smoke.run(directory=directory, image=tag, expected_id=image_id)
            if archive:
                export(image_id, archive)
            print(f"Verified {IMAGE}:{release} locally at {revision} (image ID {image_id}).")
        finally:
            subprocess.run(["docker", "image", "rm", tag], check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("version", type=version)
    parser.add_argument("--revision", help="require the exact Git commit checked out at HEAD")
    parser.add_argument("--archive", type=Path, help="save the tested image and its .id file")
    args = parser.parse_args()
    build(args.version, args.revision, args.archive)
