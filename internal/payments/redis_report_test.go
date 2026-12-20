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

// A GET returning the right report could still have started another job.
func checkReportJobs(t *testing.T, api *Handler, total, active int) {
	t.Helper()
	api.reports.mu.Lock()
	defer api.reports.mu.Unlock()
	if len(api.reports.jobs) != total || api.reports.active != active {
		t.Fatalf("expected %d jobs with %d active, got %d with %d active",
			total, active, len(api.reports.jobs), api.reports.active)
	}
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
				// Release on the last tick of the hold window. Polls must
				// neither start a worker nor change the original count.
				time.Sleep(6*time.Second - time.Nanosecond)
				if reportRequest(t, api, "GET", path, 200) != pending {
					t.Fatal("report changed while held")
				}
				synctest.Wait()
				checkReportJobs(t, api, 1, 1)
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
				checkReportJobs(t, api, 1, 1)
				switch outcome {
				case "shutdown":
					held := reportRequest(t, api, "POST", "/reports?mode=hold", 202)
					auto := reportRequest(t, api, "POST", "/reports", 202)
					synctest.Wait()
					checkReportJobs(t, api, 3, 3)
					started := time.Now()
					api.StopReports()
					if time.Since(started) != 0 {
						t.Fatal("shutdown waited for a timer or writer deadline")
					}
					checkReportJobs(t, api, 0, 0)
					for _, job := range []report{pending, held, auto} {
						reportRequest(t, api, "GET", "/reports/"+job.ID, 404)
					}
					reportRequest(t, api, "POST", "/reports", 503)
				case "late confirmation":
					time.Sleep(500 * time.Millisecond)
				default:
					close(ack)
				}
				synctest.Wait()
				if outcome != "shutdown" {
					for range 2 {
						result := reportRequest(t, api, "GET", path, 200)
						if result.ID != pending.ID {
							t.Fatal("poll returned a different job")
						}
						if outcome == "confirmed" {
							if result.Status != "COMPLETED" || result.Count == nil || *result.Count != 2 {
								t.Fatal("missing confirmed count")
							}
						} else if result.Status != "FAILED" || result.Count != nil {
							t.Fatal("unconfirmed write published a result")
						}
						reportRequest(t, api, "PUT", path, 409)
					}
					checkReportJobs(t, api, 1, 0)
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
		time.Sleep(6*time.Second - time.Nanosecond)
		synctest.Wait()
		checkReportJobs(t, api, 2, 1)
		if reportRequest(t, api, "GET", "/reports/"+expired.ID, 200) != expired {
			t.Fatal("hold ended early")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		for _, job := range []report{failed, expired} {
			path := "/reports/" + job.ID
			if result := reportRequest(t, api, "GET", path, 200); result.ID != job.ID || result.Status != "FAILED" || result.Count != nil {
				t.Fatal("expected a failed job without a count")
			}
			reportRequest(t, api, "PUT", path, 409)
		}
		checkReportJobs(t, api, 2, 0)
	})
}
