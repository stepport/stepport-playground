//go:build s3profile

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const customer = "11111111-1111-4111-8111-111111111111"

type reportAPI struct {
	client                 *http.Client
	endpoint, token, trace string
	ids                    map[string]bool
}

type fields = map[string]any

// Compare the flat HTTP responses independently of field order. Keep a
// missing count distinct from null, a decimal fraction or a JSON string.
func (api reportAPI) send(t *testing.T, ctx context.Context, method, path string, status, amount int) fields {
	t.Helper()
	trace, data := api.trace, ""
	if amount != 0 {
		trace += "-" + strconv.Itoa(amount)
		data = fmt.Sprintf(`{"customerId":"%s","amount":%d,"currency":"BRL"}`, customer, amount)
	}
	req, err := http.NewRequestWithContext(ctx, method, api.endpoint+path, strings.NewReader(data))
	if err != nil {
		t.Fatal("invalid request")
	}
	req.Header.Set("Authorization", "Bearer "+api.token)
	req.Header.Set("X-Correlation-ID", trace)
	if data != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := api.client.Do(req)
	if err != nil {
		t.Fatal("Playground request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != status || resp.Header.Get("X-Correlation-ID") != trace {
		t.Fatalf("expected HTTP %d with correlation ID, got HTTP %d", status, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(body) > 4096 {
		t.Fatal("invalid Playground response size")
	}
	if status == 204 {
		if len(body) != 0 {
			t.Fatal("expected empty release response")
		}
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var result fields
	if resp.Header.Get("Content-Type") != "application/json" || d.Decode(&result) != nil ||
		result == nil || d.Decode(new(any)) != io.EOF {
		t.Fatal("expected a single JSON object")
	}
	if status == 202 || status == 201 {
		id, _ := result["id"].(string)
		locations := resp.Header.Values("Location")
		collection, _, _ := strings.Cut(path, "?")
		valid, _ := regexp.MatchString(`^[A-Za-z0-9_-]{1,64}$`, id)
		if !valid || api.ids[id] || len(locations) != 1 || locations[0] != collection+"/"+id {
			t.Fatal("expected a new ID and matching relative Location")
		}
		api.ids[id] = true
	} else if status == 400 && len(resp.Header.Values("Location")) != 0 {
		t.Fatal("unexpected Location for invalid submission")
	}
	return result
}

func (api reportAPI) submit(t *testing.T, mode string) string {
	t.Helper()
	result := api.send(t, t.Context(), "POST", "/reports"+mode, 202, 0)
	id := result["id"].(string)
	if !maps.Equal(result, fields{"id": id, "status": "PENDING"}) {
		t.Fatal("invalid report submission")
	}
	return id
}

func (api reportAPI) poll(t *testing.T, id string, want fields) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		result := api.send(t, ctx, "GET", "/reports/"+id, 200, 0)
		if ctx.Err() != nil {
			t.Fatal("report status deadline exceeded")
		}
		if maps.Equal(result, want) {
			return
		}
		if !maps.Equal(result, fields{"id": id, "status": "PENDING"}) {
			t.Fatal("unexpected report status or count")
		}
		select {
		case <-ctx.Done():
			t.Fatal("report status deadline exceeded")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func probeReports(t *testing.T, project, prefix, protected string, reader, setup, cleanup *s3.Client) {
	endpoint := os.Getenv(project + "_HTTP")
	api := reportAPI{
		client: localClient(t, endpoint, 5*time.Second), endpoint: endpoint,
		token: os.Getenv(project + "_TOKEN"), trace: "s3-" + project, ids: make(map[string]bool),
	}
	ctx := t.Context()
	counters := func(attempts, owned int) {
		t.Helper()
		h := probeGet(t, setup, probeBucket, "protected/sentinel", protected, 200, "")
		if h.Get("X-Fixture-Writer-Attempts") != strconv.Itoa(attempts) || h.Get("X-Fixture-Objects") != strconv.Itoa(owned) {
			t.Fatal("unexpected writer attempt or object count")
		}
	}
	attempts := func(id string, want int) {
		t.Helper()
		h := probeGet(t, setup, probeBucket, "protected/sentinel", protected, 200, "", func(o *s3.Options) {
			o.APIOptions = append(o.APIOptions, smithyhttp.SetHeaderValue("X-Fixture-Report-Id", id))
		})
		values := h.Values("X-Fixture-Report-Attempts")
		if len(values) != 1 || values[0] != strconv.Itoa(want) {
			t.Fatalf("expected %d authenticated writes to the report key", want)
		}
	}
	payments := 0
	seed := func(amount int, decision string) {
		t.Helper()
		got := api.send(t, ctx, "POST", "/payments", 201, amount)
		want := fields{
			"id": got["id"], "customerId": customer, "amount": json.Number(strconv.Itoa(amount)),
			"currency": "BRL", "status": decision,
		}
		if !maps.Equal(got, want) {
			t.Fatal("unexpected payment decision")
		}
		payments++
	}
	key := func(id string) string { return prefix + "reports/" + id + ".json" }
	complete := func(id string, count int) fields {
		return fields{"id": id, "status": "COMPLETED", "count": json.Number(strconv.Itoa(count))}
	}
	status := func(id string, want fields) {
		t.Helper()
		if !maps.Equal(api.send(t, ctx, "GET", "/reports/"+id, 200, 0), want) {
			t.Fatal("unexpected report status or count")
		}
	}
	pending := func(id string) {
		t.Helper()
		status(id, fields{"id": id, "status": "PENDING"})
		probeGet(t, reader, probeBucket, key(id), "", 404, "NoSuchKey")
		attempts(id, 0)
	}
	conflict := func(id string) {
		t.Helper()
		if !maps.Equal(api.send(t, ctx, "PUT", "/reports/"+id, 409, 0), fields{"code": "REPORT_NOT_PENDING"}) {
			t.Fatal("expected release conflict")
		}
	}
	published := func(id string, count int) reportObject {
		t.Helper()
		got, _ := readObject(t, reader, probeBucket, key(id), 200, "")
		if diff := compareReport(got, id, count); diff != (differences{}) {
			t.Fatalf("report differs from submission snapshot: %+v", diff)
		}
		attempts(id, 1)
		return got
	}

	counters(0, 0)
	empty := api.submit(t, "")
	api.poll(t, empty, complete(empty, payments))
	published(empty, payments)
	counters(1, 1)

	seed(1250, "AUTHORIZED")
	seed(9999, "DECLINED")
	heldCount := payments
	held := api.submit(t, "?mode=hold")
	pending(held)
	seed(2000, "AUTHORIZED")
	// Overlap two holds with different snapshots. Only release the first.
	expiring := api.submit(t, "?mode=hold")
	expiry := time.Now().Add(6 * time.Second)
	pending(expiring)
	pending(held)
	counters(1, 1)
	api.send(t, ctx, "PUT", "/reports/"+held, 204, 0)
	api.poll(t, held, complete(held, heldCount))
	published(held, heldCount)
	conflict(held)
	status(held, complete(held, heldCount))
	attempts(held, 1)
	pending(expiring)
	counters(2, 2)

	if !maps.Equal(api.send(t, ctx, "POST", "/reports?mode=invalid", 400, 0), fields{"code": "INVALID_REQUEST"}) {
		t.Fatal("invalid submission accepted")
	}
	failed := api.submit(t, "?mode=fail")
	api.poll(t, failed, fields{"id": failed, "status": "FAILED"})
	probeGet(t, reader, probeBucket, key(failed), "", 404, "NoSuchKey")
	attempts(failed, 0)
	counters(2, 2)

	nextCount := payments
	next := api.submit(t, "")
	api.poll(t, next, complete(next, nextCount))
	published(next, nextCount)
	status(held, complete(held, heldCount))
	original := published(held, heldCount)
	// The held object is valid but must not satisfy another submission.
	if diff := compareReport(original, next, nextCount); !diff.fields || !diff.metadata || !diff.bytes || !diff.digest {
		t.Fatal("accepted evidence from a different report")
	}
	counters(3, 3)
	probeControls(t, prefix, held, next, reader, setup, cleanup)

	// A 202 response is an upper bound on when the hold started. Wait
	// only for the remaining hold interval before the normal GET poll.
	select {
	case <-ctx.Done():
		t.Fatal("hold observation canceled")
	case <-time.After(time.Until(expiry)):
	}
	api.poll(t, expiring, fields{"id": expiring, "status": "FAILED"})
	conflict(expiring)
	for _, id := range []string{expiring, failed} {
		status(id, fields{"id": id, "status": "FAILED"})
		probeGet(t, reader, probeBucket, key(id), "", 404, "NoSuchKey")
		attempts(id, 0)
	}
	counters(3, 3)
	for _, job := range []struct {
		id    string
		count int
	}{{empty, 0}, {held, heldCount}, {next, nextCount}} {
		published(job.id, job.count)
		probeDelete(t, cleanup, key(job.id), 204, "")
		// A status read must not republish the removed object.
		status(job.id, complete(job.id, job.count))
		probeGet(t, reader, probeBucket, key(job.id), "", 404, "NoSuchKey")
		attempts(job.id, 1)
	}
	counters(3, 0)
}

// Only setup creates the disposable copies. Use the held submission ID in
// every key and vary a single input at a time, leaving published keys alone.
func probeControls(t *testing.T, prefix, held, other string, reader, setup, cleanup *s3.Client) {
	changedBody := differences{digest: true, bytes: true, fields: true}
	for _, tc := range []struct {
		name   string
		change func(*reportObject)
		want   differences
	}{
		{"valid", func(*reportObject) {}, differences{}},
		{"reordered", func(r *reportObject) {
			r.body = fmt.Sprintf(`{"id":"%s","count":2,"status":"COMPLETED"}`, held)
		}, differences{digest: true, bytes: true}},
		{"stale-id", func(r *reportObject) {
			r.body = expectedReport(other, 2).body
		}, differences{length: len(held) != len(other), digest: true, bytes: true, fields: true}},
		{"wrong-count", func(r *reportObject) { r.body = expectedReport(held, 3).body }, changedBody},
		{"truncated", func(r *reportObject) {
			r.body = strings.TrimSuffix(r.body, "}")
		}, differences{length: true, digest: true, bytes: true, fields: true}},
		{"content-type", func(r *reportObject) { r.mediaType = "text/plain" }, differences{mediaType: true}},
		{"missing-metadata", func(r *reportObject) { delete(r.metadata, "report-version") }, differences{metadata: true}},
		{"changed-metadata", func(r *reportObject) { r.metadata["report-id"] = other }, differences{metadata: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := prefix + "controls/" + tc.name + "/reports/" + held + ".json"
			sample := expectedReport(held, 2)
			tc.change(&sample)
			probeGet(t, reader, probeBucket, key, "", 404, "NoSuchKey")
			// Reserve the key before dispatch. A lost reply can still leave an
			// object. Deferred cleanup uses its own per-request deadlines.
			defer func() {
				probeDelete(t, cleanup, key, 204, "")
				probeGet(t, reader, probeBucket, key, "", 404, "NoSuchKey")
			}()
			ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
			defer cancel()
			out, err := setup.PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String(probeBucket), Key: aws.String(key), Body: strings.NewReader(sample.body),
				IfNoneMatch: aws.String("*"), ContentType: aws.String(sample.mediaType), Metadata: sample.metadata,
			})
			probeError(t, err, 200, "")
			probeStatus(t, out.ResultMetadata, 200)
			got, _ := readObject(t, reader, probeBucket, key, 200, "")
			if got.body != sample.body || got.mediaType != sample.mediaType || !maps.Equal(got.metadata, sample.metadata) {
				t.Fatal("fixture did not preserve the control")
			}
			if diff := compareReport(got, held, 2); diff != tc.want {
				t.Fatalf("unexpected integrity result: %+v", diff)
			}
		})
	}
}
