package payments_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func keyed(key, body string) *http.Request {
	r := request("POST", "/payments", body)
	r.Header.Set("Idempotency-Key", key)
	return r
}

func TestIdempotency(t *testing.T) {
	api, calls := decisionAPI(t)
	const key = "caller-key"
	for _, invalid := range []string{"", "  ", "duplicate"} {
		r := keyed(invalid, payload)
		if invalid == "duplicate" {
			r.Header.Add("Idempotency-Key", key)
		}
		if got := response(t, api, r, 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("unexpected key error %v", got)
		}
	}
	first := httptest.NewRecorder()
	api.ServeHTTP(first, keyed(key, payload))
	path := first.Header().Get("Location")
	if first.Code != 201 || !strings.HasPrefix(path, "/payments/") {
		t.Fatalf("unexpected creation: %d %q", first.Code, path)
	}
	response(t, api, request("PATCH", path, `{"description":"changed"}`), 200)
	replay := func() {
		t.Helper()
		r := keyed(key, `{ "currency":"BRL", "amount":1250, "customerId":"`+customerID+`" }`)
		r.Header.Set("X-Correlation-ID", "new-trace")
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != 201 || w.Body.String() != first.Body.String() || w.Header().Get("Location") != path || w.Header().Get("X-Correlation-ID") != "new-trace" {
			t.Fatalf("expected the original creation and current correlation ID, got %d %s", w.Code, w.Body)
		}
	}
	replay()
	api.ServeHTTP(httptest.NewRecorder(), request("DELETE", path, ""))
	replay()
	if ids := listIDs(t, api, ""); len(ids) != 0 {
		t.Error("replay restored a deleted payment")
	}
	for _, changed := range []string{strings.Replace(payload, "1250", "9999", 1), strings.Replace(payload, customerID, traceID, 1)} {
		if got := response(t, api, keyed(key, changed), 409); got["code"] != "IDEMPOTENCY_CONFLICT" {
			t.Errorf("unexpected conflict %v", got)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("expected one lookup and one authorization, got %d calls", calls.Load())
	}
	other, otherCalls := decisionAPI(t)
	fresh := response(t, other, keyed(key, payload), 201)
	if otherCalls.Load() != 2 || "/payments/"+fresh["id"].(string) == path {
		t.Error("key leaked across handlers")
	}
}

func TestConcurrentIdempotency(t *testing.T) {
	var lookups, charges atomic.Int32
	customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		fmt.Fprintf(w, `{"id":%q}`, customerID)
	})
	started, release := make(chan struct{}), make(chan struct{})
	bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if charges.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, `{"decision":"AUTHORIZED"}`)
	})
	api := newAPI(t, customer, bank)
	const n = 16
	var replies [n]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			w := httptest.NewRecorder()
			api.ServeHTTP(w, keyed("same", payload))
			replies[i] = w
		})
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("bank was never called")
	}
	// A pending charge must not block unrelated keys or cancelled waiters.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	api.ServeHTTP(httptest.NewRecorder(), keyed("same", payload).WithContext(ctx))
	unrelated := httptest.NewRecorder()
	api.ServeHTTP(unrelated, keyed("other", payload))
	close(release)
	wg.Wait()
	for _, w := range replies {
		if w.Code != 201 || w.Body.String() != replies[0].Body.String() {
			t.Errorf("concurrent response %d %s", w.Code, w.Body)
		}
	}
	if unrelated.Code != 201 || unrelated.Body.String() == replies[0].Body.String() || lookups.Load() != 2 || charges.Load() != 2 || len(listIDs(t, api, "")) != 2 {
		t.Errorf("expected one creation per key, got %d lookups and %d charges", lookups.Load(), charges.Load())
	}
}

func TestIdempotencyFailureBoundary(t *testing.T) {
	var lookups, charges atomic.Int32
	customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if lookups.Add(1) <= 2 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprintf(w, `{"id":%q}`, customerID)
	})
	bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		charges.Add(1)
		fmt.Fprint(w, "invalid-secret")
	})
	api := newAPI(t, customer, bank)
	if got := response(t, api, keyed("retry", payload), 503); got["code"] != "CUSTOMER_UNAVAILABLE" {
		t.Errorf("expected exhausted customer retry, got %v", got)
	}
	for range 2 {
		if got := response(t, api, keyed("retry", payload), 502); got["code"] != "INVALID_BANK_RESPONSE" {
			t.Errorf("expected cached bank failure, got %v", got)
		}
	}
	if lookups.Load() != 3 || charges.Load() != 1 || len(listIDs(t, api, "")) != 0 {
		t.Error("only failures before the bank call should allow another attempt")
	}
}
