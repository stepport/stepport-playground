package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const sentinelPath = "/playground-reports/protected/sentinel"

func armRequest(t *testing.T, path, mode string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), "PUT", sentinelPath, http.NoBody)
	req.Header.Set("If-Match", "*")
	req.Header.Set("X-Fixture-Report-Key", strings.TrimPrefix(path, "/playground-reports/"))
	req.Header.Set("X-Fixture-Report-Fault", mode)
	signAs(t, req, "setup", "", "us-east-1", time.Now())
	return req
}

func TestFixtureOneShotFaults(t *testing.T) {
	for _, tc := range []struct{ mode, outcome string }{
		{"deny", "denied"}, {"collision", "conflict"}, {"lost-ack", "lost-ack"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			s := testStore()
			const path = testPath + "Job.json"
			call := func(method, path, body string, headers http.Header) *http.Request {
				return signedRequest(t, method, path, body, headers, "us-east-1", time.Now())
			}
			check := func(attempts, outcome string) {
				t.Helper()
				h := http.Header{"X-Fixture-Report-Id": {"Job"}}
				got := checkStore(t, s, call("GET", sentinelPath, "", h), 200, "")
				if got.Header().Get("X-Fixture-Report-Attempts") != attempts ||
					got.Header().Get("X-Fixture-Report-Outcome") != outcome ||
					got.Body.String() != "before" || got.Header().Get("X-Amz-Meta-Id") != "sentinel" {
					t.Fatal("incorrect setup evidence or changed sentinel")
				}
			}
			assertObject := func(body, id string) {
				t.Helper()
				got := checkStore(t, s, call("GET", path, "", nil), 200, "")
				if got.Body.String() != body || got.Header().Get("X-Amz-Meta-Id") != id ||
					got.Header().Get("X-Fixture-Report-Outcome") != "" {
					t.Fatal("wrong object or exposed fault evidence")
				}
			}
			checkStore(t, s, armRequest(t, path, tc.mode), 412, "PreconditionFailed")
			checkStore(t, s, call("PUT", sentinelPath, "before", http.Header{"X-Amz-Meta-Id": {"sentinel"}}), 200, "")
			checkStore(t, s, armRequest(t, path, tc.mode), 200, "")
			checkStore(t, s, armRequest(t, path, "deny"), 412, "PreconditionFailed")
			checkStore(t, s, call("PUT", testPath+"job.json", "neighbor", nil), 200, "")
			check("0", "armed")
			put := call("PUT", path, "complete", http.Header{"X-Amz-Meta-Id": {"report"}})
			switch tc.mode {
			case "deny":
				checkStore(t, s, put, 403, "AccessDenied")
				checkStore(t, s, call("GET", path, "", nil), 404, "NoSuchKey")
			case "collision":
				assertObject("before", "sentinel")
				checkStore(t, s, put, 412, "PreconditionFailed")
				assertObject("before", "sentinel")
			case "lost-ack":
				func() {
					// A zero recorder means no status or body was sent before abort.
					w := &httptest.ResponseRecorder{}
					defer func() {
						if recover() != http.ErrAbortHandler || w.Code != 0 {
							t.Error("expected an interrupted response")
						}
					}()
					s.ServeHTTP(w, put)
				}()
				assertObject("complete", "report")
			}
			check("1", tc.outcome)
			checkStore(t, s, call("DELETE", path, "", nil), 204, "")
			checkStore(t, s, armRequest(t, path, "deny"), 412, "PreconditionFailed")
			// Only this fixture test attempts a second write at the same key.
			checkStore(t, s, call("PUT", path, "healthy", nil), 200, "")
			assertObject("healthy", "")
			check("2", tc.outcome)
		})
	}
}

func TestFixtureRejectsUnsafeFaults(t *testing.T) {
	s := testStore()
	const path = testPath + "Job.json"
	send := func(req *http.Request) { checkStore(t, s, req, 403, "AccessDenied") }
	checkStore(t, s, signedRequest(t, "PUT", sentinelPath, "guard", nil, "us-east-1", time.Now()), 200, "")
	for _, role := range []string{"writer", "reader", "cleanup"} {
		arm := armRequest(t, path, "deny")
		read := signedRequest(t, "GET", sentinelPath, "", http.Header{"X-Fixture-Report-Id": {"Job"}}, "us-east-1", time.Now())
		for _, req := range []*http.Request{arm, read} {
			req.Header.Del("Authorization")
			signAs(t, req, role, "", "us-east-1", time.Now())
			send(req)
		}
	}
	for _, key := range []string{path + "/more", testPath + "../Job.json", testPath + ".json", testPath + "%2F.json",
		testPath + strings.Repeat("a", 65) + ".json", strings.Replace(path, "runs", "other", 1), sentinelPath} {
		send(armRequest(t, key, "deny"))
	}
	send(armRequest(t, path, "private"))
	for _, header := range []string{"If-Match", "X-Fixture-Report-Fault", "X-Fixture-Report-Key"} {
		req := armRequest(t, path, "deny")
		req.Header.Set(header, "private")
		send(req)
		for _, count := range []int{0, 2} {
			req := armRequest(t, path, "deny")
			value := req.Header.Get(header)
			req.Header.Del("Authorization")
			req.Header.Del(header)
			for range count {
				req.Header.Add(header, value)
			}
			signAs(t, req, "setup", "", "us-east-1", time.Now())
			send(req)
		}
	}
	h := armRequest(t, path, "deny").Header
	for _, name := range []string{"Authorization", "X-Amz-Content-Sha256", "X-Amz-Date"} {
		h.Del(name)
	}
	send(signedRequest(t, "GET", sentinelPath, "", h, "us-east-1", time.Now()))
	send(signedRequest(t, "PUT", sentinelPath, "private", h, "us-east-1", time.Now()))
	checkStore(t, s, armRequest(t, path, "deny"), 200, "")
	// A malformed first authenticated attempt consumes the trigger.
	send(signedRequest(t, "PUT", path, "", http.Header{"If-None-Match": {"*"}}, "us-east-1", time.Now()))
	checkStore(t, s, signedRequest(t, "PUT", path, "healthy", nil, "us-east-1", time.Now()), 200, "")
	for i := 1; i < maxObjects; i++ {
		checkStore(t, s, armRequest(t, testPath+strconv.Itoa(i)+".json", "deny"), 200, "")
	}
	checkStore(t, s, armRequest(t, testPath+"overflow.json", "deny"), 503, "SlowDown")
}

func TestFixtureOneDenialUnderContention(t *testing.T) {
	s := testStore()
	const path = testPath + "Job.json"
	checkStore(t, s, signedRequest(t, "PUT", sentinelPath, "guard", nil, "us-east-1", time.Now()), 200, "")
	checkStore(t, s, armRequest(t, path, "deny"), 200, "")
	var wg sync.WaitGroup
	start := make(chan struct{})
	var codes [8]int
	for i := range codes {
		req := signedRequest(t, "PUT", path, "data", nil, "us-east-1", time.Now())
		wg.Go(func() {
			<-start
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			codes[i] = w.Code
		})
	}
	close(start)
	wg.Wait()
	counts := map[int]int{}
	for _, code := range codes {
		counts[code]++
	}
	if counts[403] != 1 || counts[200] != 1 || counts[412] != 6 {
		t.Fatal("expected one denial, one commit and six conflicts")
	}
	get := signedRequest(t, "GET", sentinelPath, "", http.Header{"X-Fixture-Report-Id": {"Job"}}, "us-east-1", time.Now())
	if checkStore(t, s, get, 200, "").Header().Get("X-Fixture-Report-Attempts") != "8" {
		t.Fatal("missed competing writes")
	}
}
