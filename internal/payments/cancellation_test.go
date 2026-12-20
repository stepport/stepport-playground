package payments_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stepport/stepport-playground/internal/payments"
)

// Cancel only after the bank has received the entire request. It might already
// have charged the customer, so a replay must never start another attempt.
func TestBankCancellationReplay(t *testing.T) {
	var lookups, charges atomic.Int32
	ready := make(chan struct{})
	stopped := make(chan error, 1)
	customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		checkCall(t, r, "GET", "/customers/"+customerID)
		lookups.Add(1)
		fmt.Fprintf(w, `{"id":%q}`, customerID)
	})
	bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		checkCall(t, r, "POST", "/authorizations")
		if charges.Add(1) != 1 {
			t.Error("unexpected second bank attempt")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(len(payload)+1)))
		if err != nil || string(body) != payload || r.Header.Get("Idempotency-Key") != "" {
			t.Error("expected the complete authorization without a forwarded key")
		}
		close(ready)
		select {
		case <-r.Context().Done():
			stopped <- r.Context().Err()
		case <-time.After(4 * time.Second):
			t.Error("bank did not receive cancellation")
		}
	})
	notification := upstream(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected notification after a cancelled bank call")
	})
	api, err := payments.New(payments.Config{
		CustomerURL: customer, BankURL: bank, NotificationURL: notification,
		Token: "test-token", BankTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	server := httptest.NewServer(api)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	create := func(ctx context.Context, trace string) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/payments", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = keyed("pending", payload).Header
		req.Header.Set("X-Correlation-ID", trace)
		return req
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := create(ctx, traceID)
	go func() {
		select {
		case <-ready:
			cancel()
		case <-ctx.Done():
		}
	}()
	resp, err := client.Do(first)
	if resp != nil {
		resp.Body.Close()
		t.Fatal("expected caller cancellation before the payment response")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("payment request failed without cancellation: %v", err)
	}
	select {
	case err := <-stopped:
		if err != context.Canceled {
			t.Fatalf("unexpected bank context result: %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("bank remained active after caller cancellation")
	}

	resp, err = client.Do(create(t.Context(), "replay"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var failure struct{ Code string }
	if resp.StatusCode != 502 || resp.Header.Get("X-Correlation-ID") != "replay" ||
		json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&failure) != nil || failure.Code != "INVALID_BANK_RESPONSE" {
		t.Fatal("expected the retained cancellation result on replay")
	}
	if lookups.Load() != 1 || charges.Load() != 1 || len(listIDs(t, api, "")) != 0 {
		t.Error("expected one lookup, one bank call and no payment")
	}
}
