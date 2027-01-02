"""Verify teardown of an isolated Compose project."""

import subprocess


def check_removed(project_id, env):
    # Include stopped containers and named volumes. Never query by a loose
    # prefix or prune other projects on a shared developer machine.
    for resource in ("container", "network", "volume"):
        args = ["docker", resource, "ls", "--quiet", "--filter",
                "label=com.docker.compose.project=" + project_id]
        if resource == "container":
            args.append("--all")
        try:
            result = subprocess.run(args, env=env, capture_output=True, timeout=15)
        except subprocess.TimeoutExpired:
            raise RuntimeError("Project cleanup verification timed out") from None
        if result.returncode or result.stdout.strip():
            raise RuntimeError(f"Could not verify {resource} removal")
