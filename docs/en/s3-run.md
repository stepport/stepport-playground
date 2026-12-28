<a id="overview"></a>
# Check S3 access locally

Use the latest Go 1.26 patch, a C compiler for the race detector, Python
3.12 and Docker Compose v2 with `--wait` on a POSIX host.
Use a trusted local Docker daemon and synthetic data. The build may
download public images and Go modules. The checks require no AWS account
or AWS credentials and make no calls to AWS.

From the repository root, start in a shell with `PLAYGROUND_S3_*`,
`AWS_ENDPOINT_URL` and `AWS_ENDPOINT_URL_S3` unset.

```sh
python3 -B scripts/s3.py
```

The [runner](../../scripts/s3.py) checks that the fixture
rejects duplicate secrets and [removes the partial project](#cleanup)
after a simulated startup failure.
It then adds the [S3 overlay](../../compose.s3.yaml) to the
[base stack](../../compose.yaml) in two disposable projects with random
loopback ports. Each gets its own in-memory bucket, prefix and credentials.
The projects run side by side. CI runs the command twice with fresh
projects. The default stack stays unchanged.

Before the [test client](../../s3fixture/probe_test.go) makes signed S3
requests, the runner requires `GET /health` to return 204 from the fixture
and 200 from the Playground. The Playground validates its settings at
startup. [Report publication](s3.md#overview) is still proposed, so
creating an HTTP report does not write an object.

<a id="configuration"></a>
## Check startup settings

Let the runner generate the settings. Any `PLAYGROUND_S3_` variable in
the service environment, even an empty one, opts in. The service requires
all five settings below and rejects unknown names under that prefix
before accepting requests.

| Service setting | Required value |
|---|---|
| `PLAYGROUND_S3_ENDPOINT` | `http://s3:9000` inside the project |
| `PLAYGROUND_S3_REGION` | `us-east-1` |
| `PLAYGROUND_S3_BUCKET` | `playground-reports` |
| `PLAYGROUND_S3_PREFIX` | `runs/`, 32 random lowercase hex characters, then `/` |
| `PLAYGROUND_S3_WRITER_SECRET` | 64 random lowercase hex characters, distinct from `PLAYGROUND_TOKEN` |

Keep Redis, PostgreSQL and RabbitMQ profiles separate. Mixed profiles,
partial settings, ambiguous paths and endpoint overrides such as
`AWS_ENDPOINT_URL` or `AWS_ENDPOINT_URL_S3` prevent startup. The client
uses the project's loopback port and explicit test credentials. S3 calls
bypass ambient AWS settings, metadata services and proxies. Each call has
a 500 ms deadline, with redirects and automatic retries disabled.

<a id="roles"></a>
## Verify the four identities

The fixture receives the same prefix and writer secret plus
`PLAYGROUND_S3_READER_SECRET`, `PLAYGROUND_S3_SETUP_SECRET` and
`PLAYGROUND_S3_CLEANUP_SECRET`. Use four distinct random secrets of the
same format. Only the writer secret reaches the application.

| Synthetic access ID | Allowed operations | Key scope |
|---|---|---|
| `report-writer` | `PutObject` with `If-None-Match: *` | Under `<prefix>reports/` |
| `report-reader` | `GetObject` | Under `<prefix>` |
| `report-cleanup` | `DeleteObject` | Under `<prefix>` |
| `report-setup` | `PutObject` with `If-None-Match: *` and `GetObject` | Only `protected/sentinel` |

In both projects the writer creates `<prefix>reports/probe.json`. A second
write to that key must return 412. The reader checks the original bytes,
length, content type and metadata. The client expects 403 for bucket
listing, unauthorized operations and use of the other project's prefix
or reader secret.

After cleanup deletes the probe, the reader verifies a 404 `NoSuchKey`.
A 404 `NoSuchBucket` indicates the wrong bucket. A 403 gives no evidence
of absence. The setup identity reads the protected sentinel before and
after the checks to confirm it survived unchanged.

<a id="limits"></a>
## Understand the simulation

[Pin the tested Playground commit](index.md#isolation) to reproduce the
[fixture](../../s3fixture). Its [Dockerfile](../../s3fixture/Dockerfile)
uses the same Go image digest as the service build. The fixture's separate
[Go module](../../s3fixture/go.mod) and [checksums](../../s3fixture/go.sum)
pin the AWS SDK for Go v2 S3 client (`service/s3` v1.119.4) and SigV4
signer for the local checks.

Use path-style requests (`/bucket/key`) signed with SigV4 headers and a
SHA-256 payload digest. Keep clocks within five minutes. The probe sets
SDK checksum calculation and validation to `WhenRequired`. The fixture
accepts only the operations above, with an optional matching `x-id`.
Use unambiguous report keys. The fixture rejects empty, `.` and `..`
segments and noncanonical path escapes such as an encoded slash.
Each project holds up to 128 objects, each with up to 64 KiB of data
and 2 KiB of user metadata.

The simulation has no bucket listing, IAM policy evaluation, TLS,
versioning, multipart upload or persistent storage. AWS can return 403
for a missing key without `s3:ListBucket`. Verify [permissions](s3.md#outcomes)
separately before drawing conclusions about a real bucket.

Docker administrators can see container settings. Keep shell tracing off.
Never share environment dumps, `docker inspect` output, rendered Compose
configuration, secrets, tokens, signed headers, query strings or object
bodies. Use only disposable credentials over local HTTP.

<a id="cleanup"></a>
## Remove only your projects

The runner forces a readiness timeout and sends itself SIGTERM during
partial startup. After success, failure, timeout or interruption it runs
`docker compose down --volumes --rmi local` for each project and
[checks for leftover containers, networks and volumes](../../scripts/compose_checks.py)
by project label.

SIGKILL or a Docker outage can interrupt cleanup. Once Docker is back,
match `docker compose ls --all` against the exact project names printed
by your interrupted run. Confirm the checkout and that the run has stopped
before removing each project. Never prune a shared Docker host.

From the same repository root, run this Bash example with OpenSSL once
per verified project. Fresh values let Compose parse the overlay without
recovering secrets or starting containers.

```bash
(
  set -eu
  set +x
  read -r -p 'Verified project name > ' project
  [[ "$project" =~ ^s3-[0-9a-f]{32}$ ]] || exit 1
  export PLAYGROUND_S3_PREFIX="runs/$(openssl rand -hex 16)/"
  for role in WRITER READER SETUP CLEANUP; do
    export "PLAYGROUND_S3_${role}_SECRET=$(openssl rand -hex 32)"
  done
  docker compose --env-file /dev/null -p "$project" \
    -f compose.yaml -f compose.s3.yaml down --volumes --rmi local
)
```

To return to the [default stack](index.md#run), use only `compose.yaml`.
