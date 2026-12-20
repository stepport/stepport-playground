<a id="overview"></a>
# Live payment progress and files

Start the [local stack](index.md#run) and use the shell variables from
[payment creation](index.md#payment). Every route below requires a bearer
token and `X-Correlation-ID`. Use a fresh `scope` of 1–64 ASCII letters,
digits, underscores or hyphens per example. Progress and exports have
separate scopes. Only releasing payment progress contacts dependencies.

<a id="progress"></a>
## Watch a payment and resume

1. POST the ordinary payment JSON to `/test/progress/{scope}` without an
   idempotency key. A 201 returns `{"status":"PENDING"}` and a Location.
   No payment has been created yet.
2. GET that Location, capture the ID of the first complete `PENDING`
   event and disconnect. Reconnect with that ID in `Last-Event-ID`.
3. After the heartbeat, send one empty PUT to the same URL. This releases
   authorisation using the PUT correlation ID and the usual
   [payment contract](index.md#contract). The PUT returns the payment
   or its creation error. Repeating it returns 409 even after failure.
4. Read `PROCESSING` and the decision exactly once, in order. Reconnect
   with the observed terminal ID and expect 204.

Run from the repository root. The example uses 1,250 cents and expects
`AUTHORIZED`. The disposable smoke uses 9,999 cents for `DECLINED` and
checks that the bank received a single call. It rejects missing or
foreign IDs, gaps, duplicates and incomplete events.

```sh
scope=$(python3 -c 'import uuid; print(uuid.uuid4())')
url="$base/test/progress/$scope"
curl -fsS "$url" -H "$auth" -H "$trace" -H 'Content-Type: application/json' -d "$request"
AUTH="$auth" TRACE="$trace" python3 -B - "$url" "$scope" <<'PY'
import os, sys
from urllib.request import Request
from scripts.smoke import checked_open, progress_event, progress_heartbeat, smoke_opener

url, scope = sys.argv[1:]
headers = dict(os.environ[key].split(": ", 1) for key in ("AUTH", "TRACE"))
client = smoke_opener()
with checked_open(client, Request(url, headers=headers), 200, "Read progress", timeout=3) as events:
    progress_heartbeat(events)
    first = progress_event(events, scope, 1, "PENDING")
    print("PENDING", first)

resume = Request(url, headers={**headers, "Last-Event-ID": first})
with checked_open(client, resume, 200, "Resume progress", timeout=3) as events:
    progress_heartbeat(events)
    release = Request(url, headers=headers, method="PUT")
    with checked_open(client, release, 201, "Release payment"):
        print("Released")
    print("PROCESSING", progress_event(events, scope, 2, "PROCESSING"))
    last = progress_event(events, scope, 3, "AUTHORIZED")
    print("AUTHORIZED", last)

done = Request(url, headers={**headers, "Last-Event-ID": last})
with checked_open(client, done, 204, "Resume terminal progress", timeout=3) as response:
    print(response.status)
PY
```

The 200 `text/event-stream` response starts with a heartbeat comment and
contains up to three `payment` events, each under 256 bytes. IDs append
`-1`, `-2` and `-3` to the scope. Join the two data lines with LF to parse
JSON. `label` is `café` throughout. The server splits the first `é` across
writes. After `PENDING`, it waits for the decision, then writes `PROCESSING`
and the terminal `AUTHORIZED`, `DECLINED` or `FAILED` together. Ignore the
unterminated `data: incomplete` at EOF. Network reads may combine writes.

Absent or empty `Last-Event-ID` starts from event one. A known ID skips
through that event. The terminal ID returns 204. Unknown, future, foreign
or repeated IDs return 409. Reusing an active scope on POST returns 409.
Each instance holds up to 128 preparations for two minutes from preparation
or release. Expired scopes return 404, as do unknown scopes. The next POST
reclaims expired entries. Restarting clears all history.

<a id="exports"></a>
## Export records before completion

GET `/test/exports/{scope}?format=ndjson` or use `format=csv`. This fixed
synthetic ledger is independent of the payment store. An optional single
`status` filter accepts `AUTHORIZED`, `DECLINED` or `REFUNDED`. The last
produces an empty NDJSON body or a CSV header alone. CSV uses
`text/csv; charset=utf-8`, LF and doubled quotes.

```csv
id,status,label
pay-1,AUTHORIZED,café
pay-2,DECLINED,"a,b"
pay-3,AUTHORIZED,"say ""hi"""
```

NDJSON uses `application/x-ndjson` and one object per line with these keys.
The first line ends in CRLF and later lines in LF. Both formats flush the
first row, splitting the first `é` if present, and send remaining rows
together. Read through EOF before checking the `X-Record-Count` trailer.
It excludes the CSV header. Use `&malformed=true` with NDJSON to truncate
the last object and omit the count.

Add `&gate=true` to pause between the first row and remaining rows, if any.
Release with an empty PUT to `/test/exports/{scope}` without query parameters
(204). A second active gate for that scope returns 409. A missing or already
released gate returns 404. Cancelled transfers release their gates. An
expired wait ends without a count. Progress and exports share 128 active
subscription slots and a six-second timeout. Full capacity returns 503.
Shutdown cancels subscriptions and clears the gates.

<a id="binary"></a>
## Check the binary receipt

GET `/test/binary/receipt` returns 200 with `application/octet-stream` and
`Content-Disposition: attachment; filename="receipt.bin"`. Byte offset
`i` contains `i % 256` across 2,097,152 bytes generated in 32 KiB blocks.
`X-Receipt-SHA256` always identifies the full decoded receipt, including
on partial responses. Its value is
`91d3beb88a9b2f778a6c44a1c53b63d3c79931845a9aef84b3fb414610bd1938`.

Use `Accept-Encoding: gzip` for compression. Omitting the header or using
`identity` or `gzip;q=0` selects identity with Content-Length. Other values
return 406. Some clients request and decode gzip automatically. Bound both
encoded and decoded reads. `/test/binary/corrupt` forces gzip with a missing
footer. Check the decoder through EOF even if the digest matches.

A single byte range forces identity. Closed, open-ended and suffix ranges
return 206 with Content-Range. Ends are inclusive and clipped to the last
byte. Invalid, multiple, unsatisfiable or corrupt-profile ranges return
416 and `Content-Range: bytes */2097152`. Closing a transfer stops the
generator on cancellation or a write failure. No files are retained.

<a id="attachments"></a>
## Inspect an upload

POST `multipart/form-data` to `/payments/{id}/attachments` for an existing
payment. Use at least one UTF-8 `note` without a filename (optional
`text/plain`) and one `file` with a nonempty filename and media type
`application/octet-stream` or `text/plain`. Empty files and repeated names
are valid. A 200 returns an ordered `parts` array with only `name`, `type`,
`size` in bytes and lowercase `sha256` of each raw part. A note defaults
to `text/plain`. Filenames are never opened, stored or reflected.

```sh
curl -fsS "$base/test/binary/receipt" -H "$auth" -H "$trace" -H 'Range: bytes=0-15' | od -An -tx1
printf '\000\377' | curl -fsS "$base/payments/$id/attachments" -H "$auth" -H "$trace" \
  -F note=demo -F 'file=@-;filename=demo.bin;type=application/octet-stream'
```

Limits are 12 parts, 64 KiB per part and 256 KiB total including the MIME
envelope. The server also counts unknown-length uploads. Overflow returns
413. Invalid or missing fields, broken boundaries and part transfer
encodings return 400. A different outer media type returns 415. Unknown
payments return 404. The handler buffers at most one bounded part at a time.
It never writes temporary files, changes payments or calls dependencies,
including after a disconnect.

Run the [Compose smoke test](../../scripts/smoke.py) and
[loopback tests](../../internal/payments) to verify delivery and isolation.
Record the tested full merge SHA when [pinning](index.md#isolation).
