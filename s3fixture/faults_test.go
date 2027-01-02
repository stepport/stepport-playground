//go:build s3profile

package main

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type reportMonitor struct {
	setup     *s3.Client
	protected string
}

func (m reportMonitor) counters(t *testing.T, attempts, owned int) {
	t.Helper()
	h := probeGet(t, m.setup, probeBucket, "protected/sentinel", m.protected, 200, "")
	if !slices.Equal(h.Values("X-Fixture-Writer-Attempts"), []string{strconv.Itoa(attempts)}) ||
		!slices.Equal(h.Values("X-Fixture-Objects"), []string{strconv.Itoa(owned)}) {
		t.Fatal("unexpected writer attempt or object count")
	}
}

func (m reportMonitor) evidence(t *testing.T, id string, want int, outcome string) {
	t.Helper()
	h := probeGet(t, m.setup, probeBucket, "protected/sentinel", m.protected, 200, "", func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, smithyhttp.SetHeaderValue("X-Fixture-Report-Id", id))
	})
	values := h.Values("X-Fixture-Report-Attempts")
	if len(values) != 1 || values[0] != strconv.Itoa(want) {
		t.Fatalf("expected %d authenticated writes to the report key", want)
	}
	got := h.Values("X-Fixture-Report-Outcome")
	if outcome == "" && len(got) != 0 || outcome != "" && (len(got) != 1 || got[0] != outcome) {
		t.Fatal("unexpected fault evidence")
	}
}

func (m reportMonitor) arm(t *testing.T, key, mode string, status int, code string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	out, err := m.setup.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(probeBucket), Key: aws.String("protected/sentinel"),
		Body: strings.NewReader(""), IfMatch: aws.String("*"),
	}, func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions,
			smithyhttp.SetHeaderValue("X-Fixture-Report-Key", key),
			smithyhttp.SetHeaderValue("X-Fixture-Report-Fault", mode))
	})
	probeError(t, err, status, code)
	if err == nil {
		probeStatus(t, out.ResultMetadata, status)
	}
}

func probeFaults(t *testing.T, api reportAPI, monitor reportMonitor, prefix string, reader, cleanup *s3.Client, payments int) {
	key := func(id string) string { return prefix + "reports/" + id + ".json" }
	for i, tc := range []struct {
		mode, outcome string
		objects       int
	}{
		{"deny", "denied", 0},
		{"collision", "conflict", 1},
		{"lost-ack", "lost-ack", 1},
	} {
		if !t.Run(tc.mode, func(t *testing.T) {
			ctx := t.Context()
			base := 3 + 2*i
			monitor.counters(t, base, 0)
			id := api.submit(t, "?mode=hold")
			path := "/reports/" + id
			probeGet(t, reader, probeBucket, key(id), "", 404, "NoSuchKey")
			monitor.evidence(t, id, 0, "")
			monitor.arm(t, key(id), tc.mode, 200, "")
			monitor.evidence(t, id, 0, "armed")
			if tc.mode == "collision" {
				probeGet(t, reader, probeBucket, key(id), monitor.protected, 200, "")
				monitor.counters(t, base, 1)
			} else {
				probeGet(t, reader, probeBucket, key(id), "", 404, "NoSuchKey")
				monitor.counters(t, base, 0)
			}
			if !maps.Equal(api.send(t, ctx, "GET", path, 200, 0), fields{"id": id, "status": "PENDING"}) {
				t.Fatal("arming changed the pending report")
			}
			api.send(t, ctx, "PUT", path, 204, 0)
			failed := fields{"id": id, "status": "FAILED"}
			api.poll(t, id, failed)
			complete := func(job string) {
				t.Helper()
				got, _ := readObject(t, reader, probeBucket, key(job), 200, "")
				if diff := compareReport(got, job, payments); diff != (differences{}) {
					t.Fatalf("incomplete or incorrect report: %+v", diff)
				}
			}
			reconcile := func() {
				t.Helper()
				if !maps.Equal(api.send(t, ctx, "GET", path, 200, 0), failed) {
					t.Fatal("failed report changed")
				}
				monitor.evidence(t, id, 1, tc.outcome)
				switch tc.mode {
				case "deny":
					probeGet(t, reader, probeBucket, key(id), "", 404, "NoSuchKey")
				case "collision":
					probeGet(t, reader, probeBucket, key(id), monitor.protected, 200, "")
				case "lost-ack":
					complete(id)
				}
			}
			reconcile()
			monitor.counters(t, base+1, tc.objects)

			// Submit a new job instead of replaying an uncertain write.
			next := api.submit(t, "")
			api.poll(t, next, fields{"id": next, "status": "COMPLETED", "count": json.Number(strconv.Itoa(payments))})
			complete(next)
			monitor.evidence(t, next, 1, "")
			reconcile()
			monitor.counters(t, base+2, tc.objects+1)
			for _, job := range []string{id, next} {
				if job != id || tc.objects == 1 {
					probeDelete(t, cleanup, key(job), 204, "")
				}
				probeGet(t, reader, probeBucket, key(job), "", 404, "NoSuchKey")
			}
			monitor.evidence(t, id, 1, tc.outcome)
			monitor.counters(t, base+2, 0)
		}) {
			return
		}
	}
}
