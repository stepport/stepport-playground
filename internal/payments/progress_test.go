package payments_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stepport/stepport-playground/internal/payments"
)

// Read over a socket with a deadline shorter than the service gate. A
// buffered response can never satisfy the pending or first-record check.
func exchange(t *testing.T, server *httptest.Server, method, path string, body io.Reader, headers map[string]string, status int) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("X-Correlation-ID", traceID)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Transport: server.Client().Transport, Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status || resp.Header.Get("X-Correlation-ID") != traceID {
		resp.Body.Close()
		t.Fatalf("%s %s expected status %d with correlation, got %d", method, path, status, resp.StatusCode)
	}
	return resp
}

func readStream(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if err != nil || len(data) == 2048 {
		t.Fatalf("unexpected stream length or error: %d, %v", len(data), err)
	}
	return string(data)
}

func TestPaymentProgress(t *testing.T) {
	const path = "/test/progress/alpha"
	for _, terminal := range []string{"AUTHORIZED", "DECLINED", "FAILED"} {
		t.Run(terminal, func(t *testing.T) {
			var lookups, charges atomic.Int32
			customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				checkCall(t, r, "GET", "/customers/"+customerID)
				lookups.Add(1)
				fmt.Fprintf(w, `{"id":%q}`, customerID)
			})
			bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				checkCall(t, r, "POST", "/authorizations")
				charges.Add(1)
				if terminal == "FAILED" {
					w.WriteHeader(503)
					return
				}
				fmt.Fprintf(w, `{"decision":%q}`, terminal)
			})
			api := newAPI(t, customer, bank)
			server := httptest.NewServer(api)
			defer server.Close()
			response(t, api, request("GET", path, ""), 404)
			if got := response(t, api, request("POST", path, payload), 201); got["status"] != "PENDING" {
				t.Fatal("expected pending preparation")
			}
			response(t, api, request("POST", path, payload), 409)
			response(t, api, request("PUT", path, payload), 400)
			for _, id := range []string{"other-1", "alpha-2", "alpha-3", "alpha-0"} {
				r := request("GET", path, "")
				r.Header.Set("Last-Event-ID", id)
				response(t, api, r, 409)
			}
			subscribe := func(id string, status int) *http.Response {
				return exchange(t, server, "GET", path, nil, map[string]string{"Last-Event-ID": id}, status)
			}
			const heartbeat = ": heartbeat\n\n"
			const first = heartbeat + "id: alpha-1\nevent: payment\ndata: {\"status\":\"PENDING\",\ndata: \"label\":\"café\"}\n\n"
			const second = "id: alpha-2\nevent: payment\ndata: {\"status\":\"PROCESSING\",\ndata: \"label\":\"café\"}\n\n"
			final := "id: alpha-3\nevent: payment\ndata: {\"status\":\"" + terminal + "\",\ndata: \"label\":\"café\"}\n\ndata: incomplete\n"

			initial := subscribe("", 200)
			if initial.Header.Get("Content-Type") != "text/event-stream" {
				t.Fatal("missing event stream media type")
			}
			firstBytes := make([]byte, len(first))
			_, err := io.ReadFull(initial.Body, firstBytes)
			initial.Body.Close()
			if err != nil || string(firstBytes) != first || lookups.Load() != 0 || charges.Load() != 0 {
				t.Fatal("pending event must precede payment calls")
			}
			resumed := subscribe("alpha-1", 200)
			defer resumed.Body.Close()
			status := 201
			if terminal == "FAILED" {
				status = 502
			}
			created := response(t, api, request("PUT", path, ""), status)
			if status == 201 {
				obj := response(t, api, request("GET", "/payments/"+created["id"].(string), ""), 200)
				if obj["status"] != terminal {
					t.Fatal("stored payment differs from decision")
				}
			}
			if readStream(t, resumed) != heartbeat+second+final ||
				readStream(t, subscribe("alpha-2", 200)) != heartbeat+final ||
				readStream(t, subscribe("alpha-3", 204)) != "" ||
				readStream(t, subscribe("", 200)) != first+second+final {
				t.Fatal("invalid replay or terminal event")
			}
			response(t, api, request("PUT", path, ""), 409)
			if lookups.Load() != 1 || charges.Load() != 1 {
				t.Fatal("expected exactly one authorization")
			}
		})
	}
}

func TestProgressLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, err := payments.New(payments.Config{Token: "test-token", CustomerURL: "http://example.test", BankURL: "http://example.test"})
		if err != nil {
			t.Fatal(err)
		}
		defer api.Close()
		const root = "/test/progress/"
		response(t, api, request("POST", root+"bad.scope", payload), 400)
		response(t, api, request("POST", root+"bad", "{}"), 400)
		key := request("POST", root+"x", payload)
		key.Header.Set("Idempotency-Key", "unused")
		response(t, api, key, 400)
		for i := range 128 {
			response(t, api, request("POST", fmt.Sprintf("%s%d", root, i), payload), 201)
		}
		response(t, api, request("POST", root+"full", payload), 503)
		start := time.Now()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("GET", root+"1", ""))
		if time.Since(start) != 6*time.Second || !strings.Contains(w.Body.String(), "PENDING") || strings.Contains(w.Body.String(), "PROCESSING") {
			t.Fatal("subscription exceeded its deadline or completed without release")
		}
		time.Sleep(2 * time.Minute)
		response(t, api, request("GET", root+"1", ""), 404)
		response(t, api, request("POST", root+"1", payload), 201)
		response(t, api, request("HEAD", root+"1", ""), 405)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			api.ServeHTTP(httptest.NewRecorder(), request("GET", root+"1", "").WithContext(ctx))
		}()
		synctest.Wait()
		start = time.Now()
		cancel()
		<-done
		if time.Since(start) != 0 {
			t.Fatal("subscriber did not stop on cancellation")
		}
		for _, path := range []string{root + "1", "/test/exports/test?format=ndjson&gate=true"} {
			go api.ServeHTTP(httptest.NewRecorder(), request("GET", path, ""))
		}
		synctest.Wait()
		api.Close()
		synctest.Wait()
		if time.Since(start) != 0 {
			t.Fatal("shutdown waited for subscriptions")
		}
		response(t, api, request("GET", root+"1", ""), 404)
	})
}

func TestLiveExport(t *testing.T) {
	api := transportAPI(t)
	const path = "/test/exports/live"
	const target = path + "?format=ndjson&gate=true"
	stopped := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r)
		if r.Method == "GET" {
			stopped <- struct{}{}
		}
	}))
	defer server.Close()
	first := "{\"id\":\"pay-1\",\"status\":\"AUTHORIZED\",\"label\":\"café\"}\r\n"
	for _, early := range []bool{true, false} {
		resp := exchange(t, server, "GET", target, nil, nil, 200)
		defer resp.Body.Close()
		if resp.Header.Get("Content-Type") != "application/x-ndjson" || resp.Trailer.Get("X-Record-Count") != "" {
			t.Fatal("unexpected export headers")
		}
		reader := bufio.NewReaderSize(resp.Body, 16)
		row, err := reader.ReadString('\n')
		if err != nil || row != first {
			t.Fatal("missing complete first record before release")
		}
		if early {
			resp.Body.Close()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("gate survived disconnect")
			}
			response(t, api, request("PUT", path, ""), 404)
			continue
		}
		response(t, api, request("GET", target, ""), 409)
		response(t, api, request("PUT", path+"-other", ""), 404)
		response(t, api, request("PUT", path, payload), 400)
		readStream(t, exchange(t, server, "PUT", path, nil, nil, 204))

		// Consume one byte at a time, including characters split across reads.
		var tail strings.Builder
		for {
			b, err := reader.ReadByte()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
			tail.WriteByte(b)
		}
		want := `{"id":"pay-2","status":"DECLINED","label":"a,b"}
{"id":"pay-3","status":"AUTHORIZED","label":"say \"hi\""}
`
		if tail.String() != want || resp.Trailer.Get("X-Record-Count") != "3" {
			t.Fatal("unexpected export bytes or trailer")
		}
	}
}

func TestExportFormats(t *testing.T) {
	api := transportAPI(t)
	server := httptest.NewServer(api)
	defer server.Close()
	const path = "/test/exports/filtered?"
	const header = "id,status,label\n"
	const csv = header + "pay-1,AUTHORIZED,café\npay-2,DECLINED,\"a,b\"\npay-3,AUTHORIZED,\"say \"\"hi\"\"\"\n"
	for _, tc := range []struct{ q, media, body, count string }{
		{"format=csv", "text/csv; charset=utf-8", csv, "3"},
		{"format=csv&status=REFUNDED", "text/csv; charset=utf-8", header, "0"},
		{"format=ndjson&status=REFUNDED", "application/x-ndjson", "", "0"},
		{"format=ndjson&status=DECLINED", "application/x-ndjson", `{"id":"pay-2","status":"DECLINED","label":"a,b"}` + "\r\n", "1"},
		{"format=ndjson&status=DECLINED&malformed=true", "application/x-ndjson", `{"id":"pay-2","status":"DECLINED","label":"a,b"`, ""},
	} {
		resp := exchange(t, server, "GET", path+tc.q, nil, nil, 200)
		if resp.Header.Get("Content-Type") != tc.media || readStream(t, resp) != tc.body || resp.Trailer.Get("X-Record-Count") != tc.count {
			t.Errorf("unexpected response to %s", tc.q)
		}
	}
	for _, q := range []string{"", "format=csv&status=UNKNOWN", "format=csv&gate=unknown", "format=csv&malformed=true", "format=csv&format=csv", "format=json", "format=ndjson&unknown=true"} {
		response(t, api, request("GET", path+q, ""), 400)
	}
}
