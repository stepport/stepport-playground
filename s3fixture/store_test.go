package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const testPath = "/playground-reports/runs/0123456789abcdef0123456789abcdef/reports/"

func fixtureSettings() map[string]string {
	settings := map[string]string{"PLAYGROUND_S3_PREFIX": "runs/0123456789abcdef0123456789abcdef/"}
	for i, role := range []string{"WRITER", "READER", "SETUP", "CLEANUP"} {
		settings["PLAYGROUND_S3_"+role+"_SECRET"] = strings.Repeat(strconv.Itoa(i+1), 64)
	}
	return settings
}

func TestStoreSettings(t *testing.T) {
	env := fixtureSettings()
	load := func() *store { return newStore(func(key string) string { return env[key] }) }
	if load() == nil {
		t.Fatal("valid settings rejected")
	}
	for key, value := range env {
		for _, invalid := range []string{"", value[:len(value)-1], value + "/", "G" + value[1:]} {
			env[key] = invalid
			if load() != nil {
				t.Fatalf("invalid %s accepted", key)
			}
		}
		env[key] = value
	}
	env["PLAYGROUND_S3_SETUP_SECRET"] = env["PLAYGROUND_S3_CLEANUP_SECRET"]
	if load() != nil {
		t.Fatal("shared credentials accepted")
	}
}

func testStore() *store {
	env := fixtureSettings()
	return newStore(func(key string) string { return env[key] })
}

func signedRequest(t *testing.T, method, path, body string, headers http.Header, region string, when time.Time) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if method == "PUT" {
		req.Header.Set("If-None-Match", "*")
	}
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	role := map[string]string{"GET": "reader", "PUT": "writer", "DELETE": "cleanup"}[method]
	if path == "/playground-reports/protected/sentinel" {
		role = "setup"
	}
	signAs(t, req, role, body, region, when)
	return req
}

func signAs(t *testing.T, req *http.Request, role, body, region string, when time.Time) {
	t.Helper()
	secret := fixtureSettings()["PLAYGROUND_S3_"+strings.ToUpper(role)+"_SECRET"]
	creds := aws.Credentials{AccessKeyID: "report-" + role, SecretAccessKey: secret}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	req.Header.Set("X-Amz-Content-Sha256", digest)
	if err := v4.NewSigner().SignHTTP(req.Context(), creds, req, digest, "s3", region, when,
		func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }); err != nil {
		t.Fatal("could not sign synthetic request")
	}
}

func checkStore(t *testing.T, s *store, req *http.Request, status int, code string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("expected HTTP %d, got %d", status, w.Code)
	}
	if code != "" {
		// Errors must not reflect headers, object names, credentials or payloads.
		want := "<Error><Code>" + code + "</Code><Message>Fixture request rejected</Message></Error>"
		if w.Body.String() != want || len(w.Header()) != 1 || w.Header().Get("Content-Type") != "application/xml" {
			t.Fatalf("expected redacted %s response", code)
		}
	}
	return w
}

func TestStoreAuthentication(t *testing.T) {
	s := testStore()
	checkStore(t, s, httptest.NewRequest("GET", "/health", nil), 204, "")
	checkStore(t, s, httptest.NewRequest("GET", "/health?extra", nil), 403, "AccessDenied")
	now := time.Now().UTC()
	put := func(region string, when time.Time) *http.Request {
		return signedRequest(t, "PUT", testPath+"private", "private", http.Header{"X-Amz-Meta-Id": {"private"}}, region, when)
	}
	for _, req := range []*http.Request{
		put("us-west-2", now), put("us-east-1", now.Add(-6*time.Minute)), put("us-east-1", now.Add(6*time.Minute)),
	} {
		checkStore(t, s, req, 403, "AccessDenied")
	}
	for _, tamper := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Authorization") },
		func(r *http.Request) { r.Header.Add("Authorization", r.Header.Get("Authorization")) },
		func(r *http.Request) { r.Header.Set("Authorization", r.Header.Get("Authorization")+"0") },
		func(r *http.Request) { r.Header.Set("X-Amz-Date", "invalid") },
		func(r *http.Request) { r.Header.Set("X-Amz-Meta-Id", "changed") },
		func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD") },
		func(r *http.Request) { r.Body = http.NoBody },
		func(r *http.Request) { r.URL.Path += "changed" },
	} {
		req := put("us-east-1", now)
		tamper(req)
		checkStore(t, s, req, 403, "AccessDenied")
	}
	checkStore(t, s, put("us-east-1", now), 200, "")
}

func TestStoreRequestLimits(t *testing.T) {
	s := testStore()
	send := func(method, suffix, body string, headers http.Header, status int, code string) {
		t.Helper()
		req := signedRequest(t, method, testPath+suffix, body, headers, "us-east-1", time.Now())
		checkStore(t, s, req, status, code)
	}
	for _, path := range []string{"", "../file", "./file", "a//b", "a%2Fb", "a?acl", "a?x-id=GetObject", "a?x-id=PutObject&x-id=PutObject"} {
		send("PUT", path, "", nil, 403, "AccessDenied")
	}
	send("GET", "a", "body", nil, 403, "AccessDenied")
	send("PUT", "a", "", http.Header{"If-None-Match": {"*"}}, 403, "AccessDenied")
	send("PUT", "a", "", http.Header{"X-Amz-Copy-Source": {"source"}}, 403, "AccessDenied")
	send("PUT", "a", "", http.Header{"X-Amz-Meta-Id": {"1", "2"}}, 400, "InvalidArgument")
	send("PUT", "a", strings.Repeat("a", maxBody+1), nil, 413, "EntityTooLarge")
	headers := http.Header{"X-Amz-Meta-Id": {strings.Repeat("a", maxMetadata-2)}}
	headers.Set("X-Amz-Meta-B", "")
	send("PUT", "a", "", headers, 400, "InvalidArgument")
	headers.Del("X-Amz-Meta-B")
	send("PUT", "a?x-id=PutObject", strings.Repeat("a", maxBody), headers, 200, "")
	for i := 1; i < maxObjects; i++ {
		send("PUT", strconv.Itoa(i), "", nil, 200, "")
	}
	send("PUT", "a", "", nil, 412, "PreconditionFailed")
	send("PUT", "extra", "", nil, 503, "SlowDown")
	send("DELETE", "a", "", nil, 204, "")
	send("PUT", "extra", "", nil, 200, "")
}

func TestFixtureEvidenceIsLimitedToSetup(t *testing.T) {
	s := testStore()
	const sentinel = "/playground-reports/protected/sentinel"
	const report = testPath + "report.json"
	send := func(method, path string, status int) http.Header {
		t.Helper()
		req := signedRequest(t, method, path, "", nil, "us-east-1", time.Now())
		return checkStore(t, s, req, status, "").Header()
	}
	check := func(h http.Header, attempts, objects string) {
		t.Helper()
		if h.Get("X-Fixture-Writer-Attempts") != attempts || h.Get("X-Fixture-Objects") != objects ||
			h.Get("X-Fixture-Report-Attempts") != "" {
			t.Fatal("unexpected or exposed fixture counters")
		}
	}
	send("PUT", sentinel, 200)
	check(send("GET", sentinel, 200), "0", "0")
	check(send("PUT", report, 200), "", "")
	check(send("PUT", report, 412), "", "")
	check(send("PUT", "/playground-reports/foreign", 403), "", "")
	check(send("GET", report, 200), "", "")
	check(send("GET", sentinel, 200), "3", "1")
	check(send("DELETE", report, 204), "", "")
	check(send("GET", sentinel, 200), "3", "0")
}

func TestFixtureReportAttempts(t *testing.T) {
	s := testStore()
	const sentinel = "/playground-reports/protected/sentinel"
	const report = testPath + "R_2-1.json"
	send := func(method, path string, h http.Header, status int, code string) http.Header {
		t.Helper()
		req := signedRequest(t, method, path, "", h, "us-east-1", time.Now())
		return checkStore(t, s, req, status, code).Header()
	}
	selectID := func(ids ...string) http.Header {
		return http.Header{"X-Fixture-Report-Id": ids}
	}
	attempts := func(id string, want int) {
		t.Helper()
		h := send("GET", sentinel, selectID(id), 200, "")
		if h.Get("X-Fixture-Report-Attempts") != strconv.Itoa(want) {
			t.Fatal("unexpected report attempt count")
		}
	}
	send("PUT", sentinel, nil, 200, "")
	attempts("R_2-1", 0)
	send("PUT", report, nil, 200, "")
	send("PUT", testPath+"another.json", nil, 200, "")
	send("PUT", report, nil, 412, "PreconditionFailed")
	send("PUT", report, http.Header{"If-None-Match": {"*"}}, 403, "AccessDenied")
	send("PUT", strings.Replace(report, "playground-reports", "other", 1), nil, 404, "NoSuchBucket")
	send("PUT", strings.Replace(report, "runs", "other", 1), nil, 403, "AccessDenied")
	tampered := signedRequest(t, "PUT", report, "", nil, "us-east-1", time.Now())
	tampered.Header.Del("Authorization")
	checkStore(t, s, tampered, 403, "AccessDenied")
	attempts("R_2-1", 3)
	attempts("another", 1)
	attempts("r_2-1", 0)
	send("DELETE", report, nil, 204, "")
	attempts("R_2-1", 3)

	for _, h := range []http.Header{selectID(""), selectID("x", "x"), selectID("../x"), selectID(strings.Repeat("a", 65))} {
		send("GET", sentinel, h, 403, "AccessDenied")
	}
	send("GET", testPath+"another.json", selectID("another"), 403, "AccessDenied")
	send("PUT", sentinel, selectID("another"), 403, "AccessDenied")
	unsigned := signedRequest(t, "GET", sentinel, "", nil, "us-east-1", time.Now())
	unsigned.Header.Set("X-Fixture-Report-Id", "another")
	checkStore(t, s, unsigned, 403, "AccessDenied")

	// Deletion must not make room for misleading, partial evidence.
	for i := 2; i < maxObjects; i++ {
		path := testPath + strconv.Itoa(i) + ".json"
		send("PUT", path, nil, 200, "")
		send("DELETE", path, nil, 204, "")
	}
	attempts("R_2-1", 3)
	send("PUT", testPath+"overflow.json", nil, 200, "")
	send("GET", sentinel, selectID("overflow"), 503, "SlowDown")
	send("GET", sentinel, nil, 200, "")
}

func TestControlPermissions(t *testing.T) {
	s := testStore()
	root := "/playground-reports/" + s.prefix
	control := root + "controls/stale-id/reports/a_2-J.json"
	send := func(role, method, path, body string, conditional bool, status int, code string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		if conditional {
			req.Header.Set("If-None-Match", "*")
		}
		signAs(t, req, role, body, "us-east-1", time.Now())
		return checkStore(t, s, req, status, code)
	}

	for _, path := range []string{
		root + "reports/id.json", root + "controls/a/id.json", root + "controls//reports/id.json",
		root + "controls/A/reports/id.json", root + "controls/a1/reports/id.json",
		root + "controls/a/other/reports/id.json", root + "controls/a/reports/.json",
		root + "controls/a/reports/i.d.json", root + "controls/a/reports/id.json/extra",
		root + "controls/a/reports/" + strings.Repeat("z", 65) + ".json",
		"/playground-reports/runs/" + strings.Repeat("0", 32) + "/controls/a/reports/id.json",
	} {
		send("setup", "PUT", path, "", true, 403, "AccessDenied")
	}
	send("setup", "PUT", control, "", false, 403, "AccessDenied")
	for _, id := range []string{"a", strings.Repeat("z", 64)} {
		path := root + "controls/a/reports/" + id + ".json"
		send("setup", "PUT", path, "", true, 200, "")
		send("cleanup", "DELETE", path, "", false, 204, "")
	}
	send("setup", "PUT", control, "first", true, 200, "")
	send("setup", "PUT", control, "second", true, 412, "PreconditionFailed")
	send("setup", "GET", control, "", false, 403, "AccessDenied")
	send("setup", "DELETE", control, "", false, 403, "AccessDenied")
	const sentinel = "/playground-reports/protected/sentinel"
	send("setup", "PUT", sentinel, "", true, 200, "")
	h := send("setup", "GET", sentinel, "", false, 200, "").Header()
	if h.Get("X-Fixture-Writer-Attempts") != "0" || h.Get("X-Fixture-Objects") != "1" {
		t.Fatal("setup controls must only affect the owned object count")
	}
	for _, role := range []string{"reader", "writer", "cleanup"} {
		send(role, "PUT", control, "", true, 403, "AccessDenied")
	}
	if send("reader", "GET", control, "", false, 200, "").Body.String() != "first" {
		t.Fatal("original control was replaced")
	}
	send("cleanup", "DELETE", control, "", false, 204, "")
	send("reader", "GET", control, "", false, 404, "NoSuchKey")
}

func TestConditionalWritesHaveOneWinner(t *testing.T) {
	s := testStore()
	const path = testPath + "contested"
	var results [8]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		id := strconv.Itoa(i)
		req := signedRequest(t, "PUT", path, id, http.Header{"X-Amz-Meta-Id": {id}}, "us-east-1", time.Now())
		results[i] = httptest.NewRecorder()
		wg.Go(func() {
			<-start
			s.ServeHTTP(results[i], req)
		})
	}
	close(start)
	wg.Wait()
	winner := ""
	for i, w := range results {
		if w.Code == 200 && winner == "" {
			winner = strconv.Itoa(i)
		} else if w.Code != 412 {
			t.Fatal("expected all competing writes to fail the precondition")
		}
	}
	get := signedRequest(t, "GET", path, "", nil, "us-east-1", time.Now())
	w := checkStore(t, s, get, 200, "")
	if winner == "" || w.Body.String() != winner || w.Header().Get("X-Amz-Meta-Id") != winner {
		t.Fatal("expected exactly one committed object with matching metadata")
	}
}
