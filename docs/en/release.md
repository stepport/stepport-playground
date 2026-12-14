<a id="overview"></a>
# Verify a Playground image

The Playground follows SemVer independently of StepPort Go. Use stable
`vMAJOR.MINOR.PATCH` names. While the major version is zero, describe any
incompatible HTTP or configuration changes before upgrading. Check the
[payment flow](index.md#payment), error responses, mock mappings, environment
variables and [notifications](index.md#notifications) against the consumer's
pinned revision. Record both commits in the release notes.

<a id="build"></a>
## Test a committed build

Use Git, Python 3.12 and Docker Compose v2 from the repository root.
Here `v0.1.0` is an example. No registry account or Git tag is needed.
For offline checks, cache the pinned Go base and WireMock images, the local Go
modules and the BuildKit Go module cache for this revision. Run the
checks once online to populate both caches. These checks run without PostgreSQL.

```sh
go test -race ./...
python3 -B scripts/build_image.py v0.1.0 --revision "$(git rev-parse HEAD)"
```

The [builder](../../scripts/build_image.py) uses only committed files. It checks
the OCI source, revision and version labels and verifies that Compose runs
that exact image. The [smoke test](../../scripts/smoke.py) covers decisions,
replays, refunds, failures and notification delivery. It removes its own stack.
Use `python3 scripts/smoke.py` to test local edits before committing.

<a id="publish"></a>
## Publish after approval

PR checks have read-only access. The manual [Playground image workflow](../../.github/workflows/image.yml)
runs on the protected `main` branch of the official repository. Leave
`publish` unchecked for a build-only run.

After explicit maintainer approval, confirm the checks passed on the intended
commit. The stable Git tag must point to that same commit on `main`. Select
that version and enable `publish` only for the approved run. A separate job
with package write permission loads the verified image by ID and pushes
only the new version to `ghcr.io/stepport/stepport-playground`. Record the
registry digest from the push log. The local Docker image ID identifies a
different object. Never reuse an existing version.

<a id="rollback"></a>
## Verify or restore a published version

Set `PLAYGROUND_DIGEST` to a recorded registry digest including `sha256:`.
For rollback, use the last known good digest and its matching configuration.

```sh
image="ghcr.io/stepport/stepport-playground@${PLAYGROUND_DIGEST:?Set a registry digest}"
docker pull "$image"
python3 scripts/smoke.py --image "$image"
```

After the smoke test passes, pin that image in the consuming stack, recreate
the service and check [health](index.md#run). The smoke test preserves the
supplied image. Recreating the service discards in-memory payments.
