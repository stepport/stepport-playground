package payments_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stepport/stepport-playground/internal/payments"
)

func transportAPI(t *testing.T) http.Handler {
	t.Helper()
	forbidden := upstream(t, func(http.ResponseWriter, *http.Request) {
		t.Error("test route contacted a payment dependency")
	})
	api, err := payments.New(payments.Config{
		CustomerURL: forbidden, BankURL: forbidden, NotificationURL: forbidden, Token: "test-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	return api
}

func TestTransportRoutes(t *testing.T) {
	api := transportAPI(t)
	for _, route := range []struct{ method, path string }{
		{"GET", "/test/cookies"}, {"GET", "/test/redirect"}, {"POST", "/test/xml"}, {"GET", "/test/receipt/fixed"},
		{"POST", "/test/progress/check"}, {"GET", "/test/progress/check"}, {"PUT", "/test/progress/check"},
		{"GET", "/test/exports/check?format=ndjson"}, {"PUT", "/test/exports/check"},
		{"GET", "/test/binary/receipt"}, {"GET", "/test/binary/corrupt"}, {"POST", "/payments/test/attachments"},
	} {
		r := request(route.method, route.path, "")
		r.Header.Del("Authorization")
		response(t, api, r, 401)
		r = request(route.method, route.path, "")
		r.Header.Del("X-Correlation-ID")
		if got := response(t, api, r, 400); got["code"] != "MISSING_CORRELATION_ID" {
			t.Errorf("%s did not require correlation", route.path)
		}
	}

	r := request("GET", "/test/cookies", "")
	r.Header.Set("Cookie", "other=private; locale=pt-BR")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 || cookies[0].Name != "locale" || cookies[0].Value != "pt-BR" {
		t.Fatal("expected only the locale cookie")
	}
	if !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Error("expected Secure, HttpOnly and SameSite=Lax on the locale cookie")
	}
	for _, cookie := range []string{"", "locale=", "locale=en; locale=pt-BR"} {
		r := request("GET", "/test/cookies", "")
		r.Header.Set("Cookie", cookie)
		if got := response(t, api, r, 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("missing or ambiguous locale: %v", got)
		}
	}

	w = httptest.NewRecorder()
	api.ServeHTTP(w, request("GET", "/test/redirect?target=/other", ""))
	if w.Code != 302 || w.Header().Get("Location") != "/health" || w.Header().Get("X-Correlation-ID") != traceID {
		t.Error("expected a fixed redirect to /health and a correlation ID")
	}
}

func TestReceiptProfiles(t *testing.T) {
	api := transportAPI(t)
	for _, profile := range []string{"unknown", "fixed?delay=0", "streamed?bytes=9999999"} {
		r := request("GET", "/test/receipt/"+profile, "")
		if got := response(t, api, r, 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("expected invalid profile for %q", profile)
		}
	}
	server := httptest.NewServer(api)
	defer server.Close()
	for _, tc := range []struct {
		profile, body, length string
	}{
		{"fixed", "PAID", "4"},
		{"utf8", "caf\xc3\xa9", "5"},
		{"empty", "", "0"},
		{"slow-headers", "PAID", "4"},
		{"slow-body", "PAID", "4"},
		{"streamed", "PAID", ""},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			start := time.Now()
			resp := fetchReceipt(t, server, tc.profile)
			defer resp.Body.Close()
			headers := time.Now()
			if resp.StatusCode != 200 || resp.Header.Get("X-Correlation-ID") != traceID ||
				resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
				resp.Header.Get("Content-Length") != tc.length {
				t.Fatal("unexpected receipt status or headers")
			}
			first, err := io.ReadAll(io.LimitReader(resp.Body, 1))
			if err != nil {
				t.Fatal(err)
			}
			receivedFirst := time.Now()
			rest, err := io.ReadAll(io.LimitReader(resp.Body, 6))
			if err != nil || string(first)+string(rest) != tc.body {
				t.Fatal("unexpected receipt bytes")
			}
			// Allow half the 400 ms pause for scheduling on loopback.
			pause, delayed := map[string]time.Duration{
				"slow-headers": headers.Sub(start),
				"slow-body":    receivedFirst.Sub(headers),
				"streamed":     time.Since(receivedFirst),
			}[tc.profile]
			if delayed && pause < 200*time.Millisecond {
				t.Errorf("observed only %v of the receipt pause", pause)
			}
		})
	}
}

func receiptRequest(t *testing.T, server *httptest.Server, profile string) *http.Request {
	t.Helper()
	req, err := http.NewRequest("GET", server.URL+"/test/receipt/"+profile, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("X-Correlation-ID", traceID)
	return req
}

func fetchReceipt(t *testing.T, server *httptest.Server, profile string) *http.Response {
	t.Helper()
	req := receiptRequest(t, server, profile)
	client := server.Client()
	client.Timeout = 3 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestReceiptDisconnect(t *testing.T) {
	api := transportAPI(t)
	finished := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r)
		finished <- r.Context().Err()
	}))
	defer server.Close()
	resp := fetchReceipt(t, server, "slow-body")
	resp.Body.Close()
	select {
	case err := <-finished:
		if err != context.Canceled {
			t.Fatal("expected client disconnect while waiting for the first body byte")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("receipt handler did not exit")
	}
}

func TestReceiptTimingAndCancellation(t *testing.T) {
	api := transportAPI(t)
	const short = 400 * time.Millisecond
	const long = 2 * time.Second
	for _, tc := range []struct {
		profile, prefix string
		delay           time.Duration
		flush           bool
	}{
		{"slow-headers", "", short, false}, {"slow-body", "", short, true}, {"streamed", "PA", short, true},
		{"stall-headers", "", long, false}, {"stall-body", "", long, true}, {"stall-prefix", "PA", long, true},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := "/test/receipt/" + tc.profile
				start := time.Now()
				complete := httptest.NewRecorder()
				api.ServeHTTP(complete, request("GET", path, ""))
				if elapsed := time.Since(start); elapsed != tc.delay || complete.Body.String() != "PAID" {
					t.Fatalf("expected a complete receipt in %v, got %v", tc.delay, elapsed)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := request("GET", path, "").WithContext(ctx)
				w := httptest.NewRecorder()
				start = time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					api.ServeHTTP(w, r)
				}()
				time.Sleep(tc.delay - time.Millisecond)
				synctest.Wait()
				if w.Flushed != tc.flush || w.Body.String() != tc.prefix {
					t.Error("unexpected flush or prefix before the pause ended")
				}
				cancel()
				<-done
				if time.Since(start) != tc.delay-time.Millisecond || w.Body.String() != tc.prefix {
					t.Error("cancellation did not stop the pending receipt")
				}
			})
		})
	}
}

func TestXMLTransport(t *testing.T) {
	api := transportAPI(t)
	const receipt = "<?xml version=\"1.0\"?>\n<receipt><reference>A &amp; B</reference></receipt>\n"
	full := receipt + strings.Repeat(" ", (64<<10)-len(receipt))
	r := request("POST", "/test/xml", full)
	r.Header.Set("Content-Type", "application/xml; charset=utf-8")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/xml" || w.Body.String() != full {
		t.Error("the XML response must preserve all original bytes")
	}
	if got := response(t, api, request("POST", "/test/xml", receipt), 415); got["code"] != "UNSUPPORTED_MEDIA_TYPE" {
		t.Errorf("unexpected media type error: %v", got)
	}
	for _, body := range []string{"", "  ", "<a>", "<a></b>", "<a/><b/>", "<!DOCTYPE a><a/>", "<a/>extra", full + " "} {
		r := request("POST", "/test/xml", body)
		r.Header.Set("Content-Type", "application/xml")
		if got := response(t, api, r, 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("unexpected XML error: %v", got)
		}
	}
}
