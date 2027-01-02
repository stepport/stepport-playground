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
and 200 from the Playground. The service validates its settings at startup.

<a id="publication"></a>
## Verify the submitted count

In each project the [HTTP probe](../../s3fixture/reports_test.go) saves
each distinct ID and checks the relative `Location` from the 202 response.
For each `COMPLETED` job, use the reader to fetch
`<prefix>reports/{id}.json` directly. Compare the original ID,
[exact bytes and metadata](s3.md#object) with the
[known payments](s3.md#snapshot) at submission.

1. Submit `POST /reports` before any payments. Expect count **0**.
2. Create payments of 1250 and 9999 BRL centavos. Count both 201 responses,
   including the decline. Send `POST /reports?mode=hold`. Check `PENDING`,
   404 `NoSuchKey` and zero writes before and after the payment of 2000.
3. Start another hold after the third payment. Release only the first
   with an empty PUT to its `Location` before six seconds. Expect 204,
   then count **2** in both HTTP and S3. A separate repeat PUT must return
   409 `REPORT_NOT_PENDING`. The other job must remain pending.
4. Check that an invalid mode returns 400 without creating a job and
   `mode=fail` ends in `FAILED`. Submit a fresh automatic report. Expect
   **3** in its own key and still **2** in the first held report.
5. Let the second hold expire. Expect `FAILED` and a 409 on late release.
   Both failures omit the count and leave their keys absent with zero writes.

Automatic and failing jobs have a 150 ms delay. Poll status by GET only,
starting immediately and waiting 50 ms between reads for up to three
seconds. For expiry, first wait out any time remaining until six seconds
after the second hold's 202 response. The probe stops on cancellation. Each
S3 check takes one reading. Absence describes only that instant.

Each eligible job has one conditional write with a 500 ms deadline.
The worker leaves the job pending while awaiting confirmation. Status
reads remain available. Shutdown cancels in-flight writes. A lost reply
can leave an object even when the job fails. [Check the key](s3.md#outcomes)
before drawing conclusions. Never repeat a write to settle uncertainty.

Run the [virtual clock tests](../../internal/payments/s3_test.go) to
release two holds just before expiry, finish their writes in reverse
order and check shutdown with a held job or a write in flight.

```sh
go test -race -count=1 ./internal/payments -run '^TestS3'
```

<a id="attempts"></a>
## Count writes by key

Only `report-setup` can read `protected/sentinel` outside the run prefix.
Sign its `GetObject` with the optional `X-Fixture-Report-Id` header set
to the original 202 ID. Expect a single `X-Fixture-Report-Attempts`
response header for `<prefix>reports/{id}.json`. The [local fixture](../../s3fixture/store.go)
counts authenticated writer PUTs before checking permissions and
preconditions, including rejected retries. Armed keys and writer attempts
share a limit of 128 distinct report IDs. Additional setup commands for
new keys fail with 503. If a writer exceeds that limit, per-key queries
also fail with 503 to avoid misleading counts. These headers
are local test evidence outside the AWS and Playground APIs.

Expect one attempt for each published key even after repeated GETs, a
conflicting release and deletion. Recheck status after cleanup. The key
must stay absent and the sentinel unchanged. Before the fault tests,
expect `X-Fixture-Writer-Attempts` to total three and
`X-Fixture-Objects` to fall from three to zero. The runner checks both
dependency journals for exactly three customer lookups and three bank
calls per project.

<a id="faults"></a>
## Reconcile failed writes and verify recovery

Use the [fault probe](../../s3fixture/faults_test.go) only with the local
fixture. Its controls require a signed setup request in the same project.
Never send them to AWS. Run `python3 -B scripts/s3.py` twice. In each of
the two concurrent projects, repeat the following for each row.

1. Submit one `POST /reports?mode=hold`. Save the 202 ID. Check
   `NoSuchKey` and zero attempts at the exact report key.
2. As `report-setup`, send one empty `PutObject` to the existing
   `protected/sentinel` with `If-Match: *`. Sign both
   `X-Fixture-Report-Key: <prefix>reports/{id}.json` and
   `X-Fixture-Report-Fault` with the mode below. Expect 200. This command
   leaves the protected sentinel intact. A previously armed or attempted
   key returns 412, even after deletion. A foreign prefix or secret returns 403.
3. Query [setup evidence](#attempts) with the original ID. Expect
   `X-Fixture-Report-Outcome: armed`, zero attempts and HTTP `PENDING`.
   Confirm absence again, except for the collision copy. Release once
   before six seconds. Expect 204 and [poll by GET](#publication) for up
   to three seconds. All three jobs must return 200 with their original
   ID, `FAILED` and no `count`.

| Mode | Writer response | `X-Fixture-Report-Outcome` | Check with the separate reader |
|---|---|---|---|
| `deny` | 403 before storage | `denied` | Expect 404 `NoSuchKey` at this instant. |
| `collision` | 412 `PreconditionFailed` | `conflict` | Arming copies the project's sentinel to the report key. Compare its bytes, length, type and metadata before release and after failure. |
| `lost-ack` | Connection closed after commit, before response headers | `lost-ack` | Verify the [complete object](s3.md#object) using the original ID and count 3. |

The first authenticated writer PUT consumes the control. An invalid
attempt can leave `unexpected`, which fails the check. Require exactly
one attempt per key, including after recovery. A lost acknowledgement
leaves the worker uncertain. Only the separate read establishes what
is visible. Never infer absence from `FAILED` or replay the write.

After each failure, submit a fresh automatic job. Expect a distinct ID,
`COMPLETED` and count 3 in HTTP and S3. Recheck the failed ID, its original
key and the aggregate object count before cleanup. At this point only the
recovery object and any collision copy or committed report may exist in
the run prefix. Delete those owned keys and confirm absence. Before the
role checks, expect nine writer attempts, zero owned objects and no extra
payments or dependency calls. The [fixture tests](../../s3fixture/write_fault_test.go)
also check concurrent writers and one-shot behavior.

<a id="integrity"></a>
## Detect incorrect reports

Run `python3 -B scripts/s3.py` twice from the repository root. In each
fresh project the verifier derives the [expected bytes](s3.md#object)
from the original submission ID and the [known payments](s3.md#snapshot).
It checks the JSON fields, exact bytes, length, SHA-256, content type and
metadata together in one bounded `GetObject` per comparison. Even a
valid report must fail when checked against a different submission.

The [setup identity](#roles) creates disposable objects under
`<prefix>controls/<case>/reports/<id>.json` with the held report ID.
An unchanged copy with count 2 must pass. Test each change separately.

| Case | Only change | Expected result |
|---|---|---|
| `reordered` | Reorder the JSON fields. | Same values and length, different bytes and digest. |
| `stale-id` | Put another job's ID in the body. | Wrong report despite correct metadata. |
| `wrong-count` | Change 2 to 3 in the body. | Wrong snapshot at the same length. |
| `truncated` | Omit the final `}`. | Shorter body and incomplete JSON. |
| `content-type` | Set `Content-Type` to `text/plain`. | Wrong type despite correct bytes. |
| `missing-metadata` | Omit `report-version`. | Required metadata missing. |
| `changed-metadata` | Set `report-id` to another job's ID. | Wrong metadata despite correct bytes. |

The reader must retrieve every control successfully and the verifier
must reject all seven changed objects. The cleanup identity removes each
control separately. The verifier rechecks the three published reports
before deleting them. Controls temporarily increase the owned object count
without adding writer attempts, customer lookups or bank calls.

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
| `report-setup` | `PutObject` with `If-None-Match: *` and `GetObject` | `protected/sentinel` |
| `report-setup` | [Arm a fault](#faults) with an empty `PutObject` and `If-Match: *` | `protected/sentinel` |
| `report-setup` | Only `PutObject` with `If-None-Match: *` | `<prefix>controls/<case>/reports/<id>.json` |

Control names match `[a-z-]+` and IDs match `[A-Za-z0-9_-]{1,64}`.
Setup cannot directly write to the service's report keys or read the controls.
The writer cannot create controls.

In both projects the writer creates `<prefix>reports/probe.json`. A second
write to that key must return 412. The reader checks the original bytes,
length, content type and metadata. The client expects 403 for bucket
listing, unauthorized operations and use of the other project's prefix
or reader secret.

After cleanup deletes the probe, the reader verifies a 404 `NoSuchKey`.
A 404 `NoSuchBucket` indicates the wrong bucket. A 403 gives no evidence
of absence. The setup identity reads the protected sentinel before and
after the checks to confirm it survived unchanged.
Expect exactly 15 authenticated writer PUTs per project, including
rejections. Nine come from report jobs and six from permission checks.
The final sentinel read must also show zero objects under the run prefix.

<a id="compatibility"></a>
## Verify the revision for StepPort Go

[CI](../../.github/workflows/playground.yml) runs the ordinary HTTP and
notification checks separately from the local S3 job. Run the command
at the [top of this guide](#overview) twice. Each run requires all
controls to pass in both projects and prints the elapsed time from
probe compilation through cleanup. From a clean checkout with full
history and GNU `sha256sum`, also run these checks.

```sh
git rev-parse HEAD
head -n 1 s3fixture/Dockerfile
sha256sum s3fixture/Dockerfile s3fixture/go.mod s3fixture/go.sum s3fixture/main.go s3fixture/store.go | sha256sum
git diff --exit-code 4b892b40162337d4649e880e1848f143f444e2dc -- contracts/payments.json contracts/examples.json
go test -race -shuffle=on -count=5 -run '^TestS3(Configuration|DisabledReport)$' ./cmd/playground
go test -race -shuffle=on -count=5 -run '^TestS3Report(WriteBoundary|SkipsUnsuccessfulJobs)$' ./internal/payments
python3 -B scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
python3 -B scripts/redis_reports.py
python3 -B scripts/rabbitmq.py
python3 -B scripts/check_docs.py --base origin/main
python3 -B scripts/build_image.py v0.1.0 --revision "$(git rev-parse HEAD)"
```

The diff checks the HTTP contract and examples against the last commit
before the S3 cycle. With S3 disabled, a held report must complete after
release and repeated polls must show the same count. A loopback server
standing in for ambient AWS endpoints must receive zero requests. The
[virtual clock tests](../../internal/payments/s3_test.go) check that
both shutdown and handler cleanup cancel a pending PUT before its deadline.
The build checks the service independently without publishing an image.

After the merge, record the full `main` SHA in
[issue #82](https://github.com/stepport/stepport-playground/issues/82)
with the successful [service](https://github.com/stepport/stepport-playground/actions/workflows/playground.yml)
and [documentation](https://github.com/stepport/stepport-playground/actions/workflows/docs.yml)
run URLs. Include both durations and the S3 job summary with tool versions,
the pinned builder digest and the SHA-256 of the fixture build inputs.
The local service image has its own ID. [Pin the merged SHA](index.md#isolation)
only after verifying both runs for that commit. These results cover
[local simulation](#limits) only. Record any AWS observations separately.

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
