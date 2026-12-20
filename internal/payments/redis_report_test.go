package payments

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func reportHandler(t *testing.T) *Handler {
	t.Helper()
	api, err := New(Config{
		Token: "test", CustomerURL: "http://customer", BankURL: "http://bank",
		ReportRedisAddr: "redis:6379", ReportRedisRunID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		ReportRedisWriterPassword: strings.Repeat("ab", 16), ReportRedisTTLSeconds: "120",
	})
	if err != nil {
		t.Fatal(err)
	}
	if api.reports.write == nil || api.writeReplay != nil || api.insertCreation != nil {
		t.Fatal("only report writes should be enabled")
	}
	return api
}

func reportRequest(t *testing.T, api *Handler, method, path string, status int) report {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, method, path, nil)
	req.Header.Set("Authorization", "Bearer test")
	req.Header.Set(correlation, "test-trace")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s returned %d, want %d", method, w.Code, status)
	}
	var result report
	if status == 200 || status == 202 {
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" {
			t.Fatal("missing report")
		}
	}
	return result
}

func TestRedisReportWriteBoundary(t *testing.T) {
	for _, outcome := range []string{"confirmed", "rejected", "late confirmation", "shutdown"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := reportHandler(t)
				defer api.Close()
				var writes []report
				ack := make(chan struct{})
				api.reports.write = func(ctx context.Context, result report) error {
					writes = append(writes, result)
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != 500*time.Millisecond {
						t.Error("unexpected report write budget")
					}
					select {
					case <-ctx.Done():
						if outcome == "shutdown" && ctx.Err() != context.Canceled {
							t.Error("shutdown did not cancel the writer")
						}
						// Even a successful return after cancellation is uncertain.
						return nil
					case <-ack:
						if outcome == "rejected" {
							return errors.New("rejected")
						}
						return nil
					}
				}
				api.payments.record(payment{ID: "one"})
				api.payments.record(payment{ID: "two"})
				pending := reportRequest(t, api, "POST", "/reports?mode=hold", 202)
				path := "/reports/" + pending.ID
				api.payments.record(payment{ID: "three"})
				synctest.Wait()
				if len(writes) != 0 || pending.Status != "PENDING" || pending.Count != nil {
					t.Fatal("published before release")
				}
				reportRequest(t, api, "PUT", path, 204)
				synctest.Wait()
				if len(writes) != 1 || writes[0].ID != pending.ID || writes[0].Status != "COMPLETED" ||
					writes[0].Count == nil || *writes[0].Count != 2 {
					t.Fatal("expected one write of the submission snapshot")
				}
				if reportRequest(t, api, "GET", path, 200) != pending {
					t.Fatal("published before confirmation")
				}
				reportRequest(t, api, "PUT", path, 409)
				switch outcome {
				case "shutdown":
					api.Close()
					reportRequest(t, api, "GET", path, 404)
				case "late confirmation":
					time.Sleep(500 * time.Millisecond)
				default:
					close(ack)
				}
				synctest.Wait()
				if outcome != "shutdown" {
					for range 2 {
						result := reportRequest(t, api, "GET", path, 200)
						if outcome == "confirmed" {
							if result.Status != "COMPLETED" || result.Count == nil || *result.Count != 2 {
								t.Fatal("missing confirmed count")
							}
						} else if result.Status != "FAILED" || result.Count != nil {
							t.Fatal("unconfirmed write published a result")
						}
						reportRequest(t, api, "PUT", path, 409)
					}
				}
				synctest.Wait()
				if len(writes) != 1 {
					t.Fatal("unexpected repeat write")
				}
			})
		})
	}
}

func TestRedisReportSkipsUnsuccessfulJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := reportHandler(t)
		defer api.Close()
		api.reports.write = func(context.Context, report) error {
			t.Error("unexpected write")
			return nil
		}
		failed := reportRequest(t, api, "POST", "/reports?mode=fail", 202)
		expired := reportRequest(t, api, "POST", "/reports?mode=hold", 202)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		for _, job := range []report{failed, expired} {
			path := "/reports/" + job.ID
			if result := reportRequest(t, api, "GET", path, 200); result.Status != "FAILED" || result.Count != nil {
				t.Fatal("expected a failed job without a count")
			}
			reportRequest(t, api, "PUT", path, 409)
		}
		reportRequest(t, api, "POST", "/reports?mode=hold", 202)
		reportRequest(t, api, "POST", "/reports", 202)
		api.Close()
	})
}
