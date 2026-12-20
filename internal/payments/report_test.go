package payments_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stepport/stepport-playground/internal/payments"
)

func submit(t *testing.T, api http.Handler, mode string) string {
	t.Helper()
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("POST", "/reports?mode="+mode, ""))
	var result struct{ ID, Status string }
	loc := w.Header().Get("Location")
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Status != "PENDING" || result.ID == "" ||
		loc != "/reports/"+result.ID || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected submission response")
	}
	return loc
}

func TestReportPollDisconnect(t *testing.T) {
	api, calls := decisionAPI(t)
	defer api.(*payments.Handler).Close()
	response(t, api, request("POST", "/payments", payload), 201)
	path := submit(t, api, "hold")
	response(t, api, request("POST", "/payments", payload), 201)
	other, _ := decisionAPI(t)
	response(t, other, request("GET", path, ""), 404)
	// Disconnect one actual poller before its response. The job must
	// remain independent of both the submitting and polling requests.
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r)
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("poller did not disconnect")
		}
		close(stopped)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header = request("GET", path, "").Header
	done := make(chan error, 1)
	go func() {
		res, err := server.Client().Do(r)
		if res != nil {
			res.Body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("no poll")
	}
	if err := <-done; err == nil {
		t.Error("cancelled poll succeeded")
	}
	<-stopped
	for range 3 {
		if response(t, api, request("GET", path, ""), 200)["status"] != "PENDING" {
			t.Fatal("poll triggered work")
		}
	}
	response(t, api, request("PUT", path, payload), 400)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("PUT", path, ""))
	if w.Code != 204 {
		t.Fatal("expected one release")
	}
	response(t, api, request("PUT", path, ""), 409)
	for deadline := time.Now().Add(time.Second); ; {
		result := response(t, api, request("GET", path, ""), 200)
		if result["status"] == "COMPLETED" {
			if result["count"] != json.Number("1") {
				t.Fatal("expected the submission snapshot")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("report did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if calls.Load() != 4 {
		t.Fatal("report made dependency calls")
	}
}

func TestReportLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, err := payments.New(payments.Config{Token: "test-token", CustomerURL: "http://example.test", BankURL: "http://example.test"})
		if err != nil {
			t.Fatal(err)
		}
		defer api.Close()
		for _, path := range []string{"/reports?mode=unknown", "/reports?mode=hold&mode=fail", "/reports?unknown=true", "/reports?mode=complete&x=y"} {
			response(t, api, request("POST", path, ""), 400)
		}
		response(t, api, request("POST", "/reports", payload), 400)
		response(t, api, request("PUT", "/reports/unknown", ""), 404)
		for _, method := range []string{"POST", "GET", "PUT"} {
			path := "/reports"
			if method != "POST" {
				path += "/unknown"
			}
			r := request(method, path, "")
			r.Header.Del("Authorization")
			response(t, api, r, 401)
		}
		var first string
		for i := range 4 {
			complete := submit(t, api, "complete")
			fail := submit(t, api, "fail")
			hold := submit(t, api, "hold")
			if i == 0 {
				first = hold
			}
			for range 29 {
				submit(t, api, "hold")
			}
			response(t, api, request("POST", "/reports", ""), 503)
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
			if response(t, api, request("GET", complete, ""), 200)["status"] != "COMPLETED" ||
				response(t, api, request("GET", fail, ""), 200)["status"] != "FAILED" ||
				response(t, api, request("GET", hold, ""), 200)["status"] != "PENDING" {
				t.Fatal("automatic transitions failed")
			}
			time.Sleep(6 * time.Second)
			synctest.Wait()
			if response(t, api, request("GET", hold, ""), 200)["status"] != "FAILED" {
				t.Fatal("missing deadline")
			}
			response(t, api, request("PUT", hold, ""), 409)
		}
		response(t, api, request("POST", "/reports", ""), 503)
		time.Sleep(2 * time.Minute)
		response(t, api, request("GET", first, ""), 404)
		hold := submit(t, api, "hold")
		started := time.Now()
		api.Close()
		if time.Since(started) != 0 {
			t.Fatal("shutdown waited for deadline")
		}
		if !strings.HasPrefix(hold, "/reports/") {
			t.Fatal("invalid job path")
		}
		response(t, api, request("GET", hold, ""), 404)
		response(t, api, request("POST", "/reports", ""), 503)
	})
}
