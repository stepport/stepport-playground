package payments

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func localS3() S3Config {
	return S3Config{
		Endpoint: "http://s3:9000", Region: "us-east-1", Bucket: "playground-reports",
		Prefix: "runs/" + strings.Repeat("0a", 16) + "/", WriterSecret: strings.Repeat("ab", 32),
	}
}

func TestS3Profile(t *testing.T) {
	local := localS3()
	run, secret := strings.Repeat("0a", 16), local.WriterSecret
	cfg := Config{CustomerURL: "http://customer", BankURL: "http://bank", Token: "test", S3: &local}
	api, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	if api.reports.write == nil || api.writeReplay != nil || api.insertCreation != nil || api.publish != nil {
		t.Fatal("the S3 profile must enable only the report writer")
	}

	for _, tc := range []struct {
		name    string
		field   *string
		invalid []string
	}{
		{"ENDPOINT", &local.Endpoint, []string{
			"https://s3.amazonaws.com", "http://localhost:9000", "http://s3:9001", "http://s3:9000/",
			"http://invalid-secret@s3:9000", "http://s3:9000?X-Amz-Signature=invalid-secret", "http://s3:9000#fragment",
		}},
		{"REGION", &local.Region, []string{"eu-west-1", "us-east-1 "}},
		{"BUCKET", &local.Bucket, []string{"other", "playground-reports/path", "PLAYGROUND-REPORTS"}},
		{"PREFIX", &local.Prefix, []string{
			"runs/", "runs/*/", "runs/" + run, "/runs/" + run + "/", "runs/" + run[:31] + "/",
			"runs/" + strings.ToUpper(run) + "/", "runs/" + run + "/../", "runs/" + run + "%2F",
		}},
		{"WRITER_SECRET", &local.WriterSecret, []string{secret[:63], secret + "a", strings.ToUpper(secret), "invalid-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := *tc.field
			defer func() { *tc.field = saved }()
			for _, raw := range tc.invalid {
				*tc.field = raw
				handler, err := New(cfg)
				if err == nil {
					handler.Close()
					t.Fatal("expected an invalid configuration")
				}
				if !strings.Contains(err.Error(), "PLAYGROUND_S3_"+tc.name) || strings.Contains(err.Error(), raw) ||
					strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), run) || strings.Contains(err.Error(), "invalid-secret") {
					t.Fatal("expected a redacted configuration error")
				}
			}
		})
	}
}

type s3RoundTrip func(*http.Request) (*http.Response, error)

func (f s3RoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func s3Handler(t *testing.T, transport s3RoundTrip) *Handler {
	t.Helper()
	local := localS3()
	api, err := New(Config{Token: "test", CustomerURL: "http://customer", BankURL: "http://bank", S3: &local})
	if err != nil {
		t.Fatal(err)
	}
	// Exercise signing, serialization, retry policy and response handling
	// through the real SDK, replacing only the network round trip.
	api.reports.write = local.writer(transport)
	return api
}

func TestS3ReportWriteBoundary(t *testing.T) {
	for _, outcome := range []string{"confirmed", "conflict", "timeout", "shutdown"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var id string
				attempts := 0
				ack := make(chan struct{})
				api := s3Handler(t, func(r *http.Request) (*http.Response, error) {
					attempts++
					defer r.Body.Close()
					body, err := io.ReadAll(r.Body)
					want := `{"id":"` + id + `","status":"COMPLETED","count":2}`
					if err != nil || string(body) != want || r.ContentLength != int64(len(want)) ||
						r.URL.Scheme != "http" || r.URL.Host != "s3:9000" || r.Method != http.MethodPut ||
						r.URL.Path != "/playground-reports/"+localS3().Prefix+"reports/"+id+".json" ||
						r.Header.Get("Content-Type") != "application/json" || r.Header.Get("If-None-Match") != "*" ||
						r.Header.Get("X-Amz-Meta-Report-Version") != "1" || r.Header.Get("X-Amz-Meta-Report-Id") != id ||
						!strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=report-writer/") {
						t.Error("expected a signed conditional PUT of the submission snapshot at its exact key")
					}
					if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) != 500*time.Millisecond {
						t.Error("unexpected S3 call budget")
					}
					select {
					case <-r.Context().Done():
						if outcome == "shutdown" && r.Context().Err() != context.Canceled {
							t.Error("shutdown did not cancel S3 request")
						}
					case <-ack:
					}
					status := http.StatusOK
					if outcome == "conflict" {
						status = http.StatusPreconditionFailed
					}
					// A late success cannot confirm a timed-out write.
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				})
				defer api.Close()
				api.payments.record(payment{ID: "one"})
				api.payments.record(payment{ID: "two"})
				pending := reportRequest(t, api, "POST", "/reports?mode=hold", 202)
				id = pending.ID
				path := "/reports/" + id
				api.payments.record(payment{ID: "three"})
				synctest.Wait()
				if attempts != 0 || pending.Status != "PENDING" || pending.Count != nil {
					t.Fatal("published before release")
				}
				reportRequest(t, api, "PUT", path, 204)
				synctest.Wait()
				if attempts != 1 || reportRequest(t, api, "GET", path, 200) != pending {
					t.Fatal("expected one unconfirmed write and a read-only poll")
				}
				reportRequest(t, api, "PUT", path, 409)
				switch outcome {
				case "shutdown":
					start := time.Now()
					api.StopReports()
					if time.Since(start) != 0 {
						t.Fatal("shutdown waited for the S3 deadline")
					}
					checkReportJobs(t, api, 0, 0)
					reportRequest(t, api, "GET", path, 404)
				case "timeout":
					time.Sleep(500 * time.Millisecond)
				default:
					close(ack)
				}
				synctest.Wait()
				if outcome != "shutdown" {
					for range 2 {
						got := reportRequest(t, api, "GET", path, 200)
						if got.ID != id {
							t.Fatal("report ID changed")
						}
						if outcome == "confirmed" {
							if got.Status != "COMPLETED" || got.Count == nil || *got.Count != 2 {
								t.Fatal("missing confirmed snapshot")
							}
						} else if got.Status != "FAILED" || got.Count != nil {
							t.Fatal("unconfirmed write published a result")
						}
					}
					checkReportJobs(t, api, 1, 0)
				}
				if attempts != 1 {
					t.Fatal("repeated a conditional write")
				}
			})
		})
	}
}

func TestS3ReportSkipsUnsuccessfulJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := s3Handler(t, func(*http.Request) (*http.Response, error) {
			t.Error("unexpected S3 request")
			return nil, errors.New("unexpected write")
		})
		defer api.Close()
		reportRequest(t, api, "POST", "/reports?mode=invalid", 400)
		failed := reportRequest(t, api, "POST", "/reports?mode=fail", 202)
		expired := reportRequest(t, api, "POST", "/reports?mode=hold", 202)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		checkReportJobs(t, api, 2, 0)
		for _, job := range []report{failed, expired} {
			result := reportRequest(t, api, "GET", "/reports/"+job.ID, 200)
			if result.ID != job.ID || result.Status != "FAILED" || result.Count != nil {
				t.Fatal("expected a failed job without a count")
			}
		}
	})
}

func TestS3WriterRejectsInvalidSnapshotsBeforeDispatch(t *testing.T) {
	write := localS3().writer(s3RoundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid snapshot reached S3")
		return nil, nil
	}))
	zero, negative := 0, -1
	for _, invalid := range []report{
		{ID: "", Status: "COMPLETED", Count: &zero},
		{ID: "../escape", Status: "COMPLETED", Count: &zero},
		{ID: "a%2Fb", Status: "COMPLETED", Count: &zero},
		{ID: strings.Repeat("x", 1024), Status: "COMPLETED", Count: &zero},
		{ID: "job", Status: "FAILED", Count: &zero},
		{ID: "job", Status: "COMPLETED"},
		{ID: "job", Status: "COMPLETED", Count: &negative},
	} {
		if write(t.Context(), invalid) == nil {
			t.Fatal("invalid S3 report accepted")
		}
	}
}

func TestS3WriterFailsClosed(t *testing.T) {
	transport := s3Transport()
	if transport.Proxy != nil || !transport.DisableKeepAlives {
		t.Fatal("expected a direct, fresh connection")
	}
	if _, err := transport.DialContext(t.Context(), "tcp", "elsewhere:9000"); err == nil {
		t.Fatal("unexpected destination accepted")
	}
	for _, status := range []int{0, 200, 202, 301, 403, 503} {
		attempts := 0
		write := localS3().writer(s3RoundTrip(func(r *http.Request) (*http.Response, error) {
			attempts++
			defer r.Body.Close()
			if status == 0 {
				return nil, errors.New("lost reply with private details")
			}
			if status == 202 {
				return &http.Response{StatusCode: status, Body: http.NoBody}, nil
			}
			// Even HTTP 200 can carry an S3 error in the response body.
			return &http.Response{
				StatusCode: status, Header: http.Header{"Location": {"http://elsewhere/private"}},
				Body: io.NopCloser(strings.NewReader("<Error><Message>private</Message></Error>")),
			}, nil
		}))
		zero := 0
		err := write(t.Context(), report{ID: "private", Status: "COMPLETED", Count: &zero})
		if attempts != 1 || err == nil || err.Error() != "S3 report write unconfirmed" {
			t.Fatalf("expected one attempt and a redacted error for status %d", status)
		}
	}
}
