"""Exercise signed S3 requests against two disposable Playground projects."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import secrets
import signal
import subprocess
from tempfile import TemporaryDirectory
import time
from urllib.request import Request

from compose_checks import check_removed
from smoke import CUSTOMER, Call, check_history, checked_open, smoke_opener, unique_fields


ROLES = ("WRITER", "READER", "SETUP", "CLEANUP")
CONTROLS = ("valid", "reordered", "stale-id", "wrong-count", "truncated",
            "content-type", "missing-metadata", "changed-metadata", "deny", "collision", "lost-ack")


def environment():
    if any(k.startswith("PLAYGROUND_S3_") or k in ("AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3")
           for k in os.environ):
        raise ValueError("Remove S3 profile settings and AWS endpoint overrides before running")
    clean = {k: v for k, v in os.environ.items()
             if not k.startswith(("COMPOSE_", "PLAYGROUND_", "AWS_", "S3_"))}
    env = dict(clean, PLAYGROUND_PORT="0", CUSTOMER_PORT="0", BANK_PORT="0",
               PLAYGROUND_TOKEN=secrets.token_hex(32), BANK_TIMEOUT="2s",
               COMPOSE_DISABLE_ENV_FILE="1",
               PLAYGROUND_S3_PREFIX=f"runs/{secrets.token_hex(16)}/")
    for role in ROLES:
        env[f"PLAYGROUND_S3_{role}_SECRET"] = secrets.token_hex(32)
    return env


@contextmanager
def project():
    env = environment()
    project_id = "s3-" + secrets.token_hex(16)
    print(f"Starting disposable project {project_id}", flush=True)

    def compose(*args, timeout=30, stdin=None, failure=None, overrides=None):
        command = ["docker", "compose", "-p", project_id, "-f", "compose.yaml", "-f", "compose.s3.yaml"]
        if stdin:
            command.extend(["-f", "-"])
        # Neither rendered configuration nor errors are safe to print.
        try:
            result = subprocess.run([*command, *args], env=env | (overrides or {}), text=True,
                                    capture_output=True, timeout=timeout, input=stdin)
        except subprocess.TimeoutExpired:
            raise TimeoutError(f"Compose {args[0]} exceeded its deadline") from None
        if failure:
            if result.returncode == 0 or failure not in result.stdout + result.stderr:
                raise RuntimeError(f"Missing expected Compose {args[0]} failure")
        elif result.returncode:
            raise RuntimeError(f"Compose {args[0]} failed")
        return result.stdout

    try:
        yield compose, env
    finally:
        # Deliver a cancellation during teardown only after checking removal.
        previous = signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGINT, signal.SIGTERM})
        try:
            compose("down", "--volumes", "--rmi", "local", timeout=90)
            check_removed(project_id, env)
        finally:
            signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def wait_for_fixture(compose, seconds):
    deadline = time.monotonic() + seconds
    while (remaining := deadline - time.monotonic()) > 0:
        state = compose("ps", "--format", "{{.State}} {{.Health}}", "s3", timeout=remaining).strip()
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        if state == "running healthy":
            return
        if state not in ("running starting", "running unhealthy"):
            raise RuntimeError("Expected one running S3 fixture")
        time.sleep(min(remaining, 0.2))
    raise TimeoutError("S3 fixture did not become ready")


def cancel_run(signum, frame):
    raise KeyboardInterrupt


def startup_controls():
    interrupted = False
    try:
        with project() as (compose, env):
            compose("build", "s3", timeout=300)
            compose("run", "--rm", "--no-deps", "-T", "s3",
                    overrides={"PLAYGROUND_S3_WRITER_SECRET": env["PLAYGROUND_S3_READER_SECRET"]},
                    failure="Invalid S3 fixture configuration")
            compose("up", "--detach", "s3",
                    stdin='services: {s3: {healthcheck: {test: ["CMD", "/s3fixture", "-invalid"]}}}')
            try:
                wait_for_fixture(compose, 1)
            except TimeoutError:
                interrupted = True
                signal.raise_signal(signal.SIGTERM)
            raise RuntimeError("Expected interruption after failed S3 readiness")
    except KeyboardInterrupt:
        if not interrupted:
            raise
    print("Verified failed startup, readiness timeout, SIGTERM and partial project cleanup.")


def endpoint(compose, service, port):
    address = compose("port", service, port).strip()
    match = re.fullmatch(r"127\.0\.0\.1:([1-9][0-9]{0,4})", address)
    if not match or int(match[1]) > 65535:
        raise ValueError("Expected a single published loopback port")
    return "http://" + address


def check_calls(compose, project, amounts):
    # Check both unfiltered journals, including any calls made by reports.
    expected = {"customer": [], "bank": []}
    for amount in amounts:
        trace = f"s3-{project}-{amount}"
        body = {"customerId": CUSTOMER, "amount": amount, "currency": "BRL"}
        expected["customer"].append(Call("GET", "/customers/" + CUSTOMER, 200, trace))
        expected["bank"].append(Call("POST", "/authorizations", 200, trace, body))
    for name, calls in expected.items():
        request = Request(endpoint(compose, name, "8080") + "/__admin/requests")
        with checked_open(smoke_opener(), request, 200, "Check dependency calls") as response:
            check_history(name, json.load(response, object_pairs_hook=unique_fields), calls)


def start(compose, env, project):
    compose("up", "--build", "--wait", "--wait-timeout", "120", timeout=420)
    wait_for_fixture(compose, 5)
    s3 = endpoint(compose, "s3", "9000")
    playground = endpoint(compose, "playground", "8080")
    for base, status in ((s3, 204), (playground, 200)):
        with checked_open(smoke_opener(), Request(base + "/health"), status, "Check readiness", timeout=0.5):
            pass
    check_calls(compose, project, ())
    label = project + "_"
    settings = {label + "ENDPOINT": s3, label + "PREFIX": env["PLAYGROUND_S3_PREFIX"],
                label + "HTTP": playground, label + "TOKEN": env["PLAYGROUND_TOKEN"]}
    for role in ROLES:
        settings[label + role + "_SECRET"] = env[f"PLAYGROUND_S3_{role}_SECRET"]
    return settings


def check_profile(probe, settings):
    try:
        result = subprocess.run([probe, "-test.run=^TestProfile$", "-test.v", "-test.timeout=45s"],
                                env=settings, text=True, capture_output=True, timeout=50)
    except subprocess.TimeoutExpired:
        raise RuntimeError("S3 probe exceeded its deadline") from None
    expected = ["TestProfile"]
    for project in ("A", "B"):
        expected.append("TestProfile/" + project)
        expected.extend(f"TestProfile/{project}/{case}" for case in CONTROLS)
    passed = re.findall(r"^[ \t]*--- PASS: (\S+) ", result.stdout, re.MULTILINE)
    incomplete = re.search(r"^[ \t]*--- (?:FAIL|SKIP):", result.stdout, re.MULTILINE)
    if result.returncode or incomplete or result.stdout.splitlines()[-1:] != ["PASS"] or sorted(passed) != sorted(expected):
        # Retain source locations only. Never forward SDK or test diagnostics.
        lines = re.findall(r"(?:probe|reports|integrity|faults)_test\.go:[0-9]+(?=:)", result.stdout)
        raise RuntimeError("S3 profile check failed at " + ", ".join(lines))


def main():
    started = time.monotonic()
    previous = signal.signal(signal.SIGTERM, cancel_run)
    try:
        with TemporaryDirectory() as tmp:
            probe = Path(tmp).resolve() / "probe.test"
            subprocess.run(["go", "test", "-mod=readonly", "-race", "-c", "-tags=s3profile",
                            "-o", probe, "."], cwd="s3fixture", check=True, timeout=240)
            startup_controls()
            with project() as first, project() as second:
                settings = start(*first, "A") | start(*second, "B")
                check_profile(probe, settings)
                for label, (compose, _) in (("A", first), ("B", second)):
                    check_calls(compose, label, (1250, 9999, 2000))
        print("Verified signed S3 operations, report counts 0, 2 and 3, overlapping holds, expiry, "
              "writes per key, integrity and seven negative controls, denial, collision, lost acknowledgement, recovery, isolation, "
              f"dependency calls and cleanup in both projects in {time.monotonic() - started:.2f}s.")
    finally:
        signal.signal(signal.SIGTERM, previous)


if __name__ == "__main__":
    main()
