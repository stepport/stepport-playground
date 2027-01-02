<a id="overview"></a>
# Check payment metadata and progress

Use a fresh [local stack](index.md#run) and the shell variables from
[creation](index.md#payment). All reads and writes require a bearer token
and a correlation ID. Only OPTIONS returns public route metadata. These
examples never charge a payment or send a notification.

<a id="validators"></a>
## Revalidate and update a payment

GET and HEAD on `/payments/{id}` include a strong ETag for the selected
representation, `Cache-Control: private, no-cache` and `Vary: Accept`.
The tag is the quoted hexadecimal SHA-256 of the exact JSON bytes, including
the final newline. HEAD returns the same metadata and no body. With
`If-None-Match`, a weak or strong match returns 304 with the validator,
cache policy and Vary header and no body.

PATCH compares `If-Match` to the current **full JSON** tag while holding
the write lock. Two different edits racing with one valid tag produce a
200 with the winning representation and a 412 `PRECONDITION_FAILED`.
The losing write leaves the winner intact. The 200 includes the new ETag
and cache policy. Omitting the precondition preserves unconditional edits.
A repeated edit with unchanged bytes keeps the same tag.

```sh
url="$base/payments/$id"
etag=$(curl -fsSI "$url" -H "$auth" -H "$trace" | tr -d '\r' | awk 'tolower($1)=="etag:" { print $2 }')
curl -i "$url" -H "$auth" -H "$trace" -H "If-None-Match: $etag"
curl -i -X PATCH "$url" -H "$auth" -H "$trace" -H "If-Match: $etag" \
  -H 'Content-Type: application/json' -d '{"description":"Winner"}'
curl -i -X PATCH "$url" -H "$auth" -H "$trace" -H "If-Match: $etag" \
  -H 'Content-Type: application/json' -d '{"description":"Stale"}'
```

Both conditions accept a comma-separated list of quoted tags or a single
`*` for any existing payment. A weak tag never satisfies If-Match.
Malformed conditions return 400 `INVALID_REQUEST` on existing records.
Deletion leaves no representation, so later requests return 404.
A successful refund changes the status and both tags. An idempotent
creation replay returns the original body and Location, independent of
current validators. Fetch the current record before editing.

<a id="metadata"></a>
## Select a representation and check access

- The default is `application/json`. Request
  `application/vnd.stepport.summary+json` for just `id` and `status`.
  Editing a description leaves the summary tag unchanged.
- Accept supports both media types, `application/*`, `*/*` and quality
  weights from 0 to 1 with up to three fractional digits. A specific
  match takes precedence over a wildcard. Equal scores favour full JSON.
  Unsupported entries are ignored. No acceptable type returns 406
  `NOT_ACCEPTABLE`. POST /payments and PATCH require one JSON Content-Type, or
  return 415 `UNSUPPORTED_MEDIA_TYPE`.
- OPTIONS on the same path returns 204 with Allow for GET, HEAD, PATCH,
  DELETE and OPTIONS, independent of whether the payment exists. A CORS
  preflight allows GET from `https://client.example` with Authorization
  and X-Correlation-ID. Other origins, methods or requested headers return
  403 `CORS_FORBIDDEN`. GET and HEAD use the same fixed allowed origin.
  The [cookie fixture](index.md#transport) remains separate.

The local [OpenAPI 3.1 profile](../../contracts/payments.json) describes
selected GET and PATCH responses. Use the [synthetic examples](../../contracts/examples.json)
to check valid data, a missing property, a wrong type and unknown states.

<a id="pages"></a>
## Read bounded pages

GET `/payments` still returns a sorted array unless you supply `limit`
from 1 through 50. With a limit, read `items` in ascending UUID order and
pass the opaque `nextCursor` as `cursor` on the next request. An empty
string marks the end, including an empty first page.

```sh
curl -fsS "$base/payments?limit=1&status=AUTHORIZED&status=DECLINED" -H "$auth" -H "$trace"
```

Keep the same limit, customerId and set of status filters. Reordering or
repeating statuses is allowed. A malformed, altered or out-of-scope token
returns 400 `INVALID_CURSOR`. Missing or invalid limits, duplicate cursor
parameters and bad filters return 400 `INVALID_REQUEST`. Cursors are
scoped to one handler and never stored. Each page reflects current state.
Subsequent pages only include IDs after the last returned ID, even if that
boundary record was removed. New or changed items before it are skipped.

<a id="reports"></a>
## Poll a report without submitting again

An empty POST to `/reports` returns 202 with a relative Location
`/reports/{id}`, an ID and `status` of `PENDING`. Read this URL with
GET only. Poll at a bounded interval with a deadline. The service sends
no Retry-After. GET returns 200 for known jobs and never advances work.
Stopping a poll leaves the job running. Unknown IDs return 404
`REPORT_NOT_FOUND`.

- `mode=complete` (default) waits 150 ms before publishing the count
  at submission. `mode=fail` returns `FAILED` without writing a result.
- `mode=hold` waits for a single empty PUT to the status URL. A 204
  acknowledges release. The worker then publishes the number of payments
  present at submission, even if more arrived before release. A second release or an
  automatic job returns 409 `REPORT_NOT_PENDING`. Without release the job
  fails after six seconds.

With the [Redis cache](persistence.md#reports) or the separate
[S3 profile](s3-run.md#publication), the job stays pending during the
write. Only a confirmed write permits `COMPLETED`. Both `PENDING` and
`FAILED` omit the count. See the [Redis timing checks](persistence.md#report-timing)
and [S3 outcomes](s3.md#outcomes) for cancellation and shutdown.

Run the smoke client from the repository root. It submits once and accepts
only one relative `Location` matching the ID in the 202 body. On the same
service it confirms `PENDING` with GET, releases once with PUT (204) and
polls that same URL with GET for up to two seconds. A different job, a
redirect or a late result fails the check. The printed count depends on
your payments. The disposable smoke test expects three.

```sh
AUTH="$auth" TRACE="$trace" python3 -B - "$base" <<'PY'
import os, sys
from scripts.smoke import check_report, smoke_opener

headers = dict(os.environ[key].split(": ", 1) for key in ("AUTH", "TRACE"))
count = check_report(smoke_opener(), sys.argv[1], headers)
print("COMPLETED", count)
PY
```

One handler allows 32 pending jobs and 128 total records. Excess submissions
return 503 `REPORT_LIMIT`. Terminal records expire after two minutes and
the next submission reclaims them. Closing the handler cancels pending
jobs, waits for all workers and discards records. Stop the local stack with
`docker compose down` to discard all test state.
